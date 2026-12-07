# order 服务（:8082）

秒杀状态机与订单域。设计依据 `docs/GO-REWRITE-DESIGN.md` §8、§9、§10。

| 包 | 职责 |
|---|---|
| `internal/order`（`server.go`、`config.go`） | 环境变量配置；`New(Deps, ...Option)` 装配路由与后台任务 |
| `internal/order/seckill` | 秒杀入口、Lua 脚本、建单消费者、超时清扫器、`Restore`、`ResultHook` |
| `internal/order/orders` | 订单存储原语、普通券下单/取消/查询、管理员发券、订单过期器（`Expirer`）、HTTP 处理器 |
| `internal/order/reservation`、`notification` | 由 order-aux 提供，经 `WithRoutes` / `WithResultHook` 接入 |
| `cmd/order` | 只做装配：配置 → 日志 → PG(+迁移 `ord`) → Redis → Kafka → coupon 客户端 → 抢节点号租约 → `app.Run` |

## 配置（环境变量）

公共项（`CK_ENV`、`CK_HTTP_PORT`（默认 8082）、`CK_PG_DSN`、`CK_REDIS_*`、`CK_KAFKA_BROKERS`、`CK_INTERNAL_TOKEN`、
`CK_GATEWAY_SIGN_KEY`、`CK_COUPON_URL`、`CK_WORKER_ID`、`CK_WORKER_ID_TTL` ……）见 `internal/platform/README.md`。
订单 ID 来自 snowflake：`CK_WORKER_ID=-1`（默认）时启动从 Redis 抢节点号租约（后台任务 `worker-id-lease` 续期，丢号则进程退出），
两个副本因此不会产出相同的订单 ID（否则同一毫秒的主键冲突会让合法购买被映射成 `FAILED(REPEAT)`）；Redis 不可用则启动失败。order 私有项：

| 变量 | 默认 | 说明 |
|---|---|---|
| `CK_ORDER_SECKILL_COOLDOWN` | `0s` | 同一用户对同一张券两次秒杀的冷却，0 关闭 |
| `CK_ORDER_ENQUEUE_TIMEOUT` | `500ms` | 发布 Kafka 时同步等待 ack 的上限，超时按失败回滚并返回 503 |
| `CK_ORDER_CONSUME_ENABLED` | `true` | 本实例是否运行建单消费者 |
| `CK_ORDER_CONSUME_CONCURRENCY` | `1` | 同时处理的分区数 |
| `CK_ORDER_CONSUME_MAX_RETRIES` | `5` | 失败重试次数，耗尽进 `seckill_order_create_dlt` |
| `CK_ORDER_SWEEP_ENABLED` | `true` | 本实例是否运行清扫器（多实例靠 `ck:lock:seckill-sweeper` 互斥） |
| `CK_ORDER_SWEEP_INTERVAL` | `30s` | 清扫间隔 |
| `CK_ORDER_SWEEP_STALE` | `120s` | 在途超过多久算超时（必须远大于一次建单的最长耗时） |
| `CK_ORDER_SWEEP_BATCH` | `100` | 每轮最多处理的请求数 |
| `CK_ORDER_EXPIRE_ENABLED` | `true` | 本实例是否运行订单过期器（行级 `SKIP LOCKED`，多实例可以都开，不需要分布式锁） |
| `CK_ORDER_EXPIRE_INTERVAL` | `1m` | 过期器轮询间隔（≥1s） |
| `CK_ORDER_EXPIRE_BATCH` | `500` | 过期器每个批次最多处理的订单数（1–5000）；一轮循环批次直到遇到短批 |
| `CK_ORDER_MAX_ACTIVE_COUPONS` | `15` | 用户同时持有的券总数上限，0 关闭（Java 版口径） |
| `CK_ORDER_MAX_ACTIVE_SECKILL` | `5` | 用户同时持有的秒杀券数上限，0 关闭 |
| `CK_ORDER_MAX_PAGE_SIZE` | `100` | 列表页大小上限（超出被截断） |
| `CK_ORDER_ADMIN_MAX_OFFSET` | `10000` | 管理端列表最大偏移，超出返回 400 |

## 接口

公开（均经网关签名身份，写接口用 JSON 体，也兼容同名查询参数）：

| 方法与路径 | 说明 |
|---|---|
| `POST /api/v1/order/seckill` `{couponId}` | 受理 **202** `{requestId,status:"QUEUED"}`；拒绝：409（10002 售罄/10010 重复/10006 未开始/10007 已结束/10014 停用/10005 未预热）、429（10001 冷却）、503（50003） |
| `GET /api/v1/order/seckill/result?requestId=` | `{status,orderId?,reason?}`；非属主与不存在都是 404/10011 |
| `POST /api/v1/order/create` `{couponId}` | 常驻券；秒杀券 400/10012 |
| `POST /api/v1/order/cancel` `{orderId}` | `true`=已处于取消态（幂等），`false`=已使用/已过期；别人的订单 404/10011 |
| `GET /api/v1/order/check/{couponId}` | 是否持有未取消订单 |
| `GET /api/v1/order/user/me?page=&size=` | `{items,total,page,size}`，创建时间倒序（兼容 `pageNum/pageSize`） |
| `GET /api/v1/order/user/{userId}` | 管理员 |
| `GET /api/v1/order/admin` | 管理员；`page size startTime endTime userId couponId status orderId` |
| `GET /api/v1/user/coupon/count` | `{count,userId,totalCount,seckillCount,normalCount,expiredCount}` |

内部：`POST /internal/v1/orders/grant`（`X-Internal-Token`，`internalapi.GrantRequest`）：按 `(user_id, request_id)` 幂等，
`source='admin'`，不触碰库存；重放返回 `alreadyGranted=true`；用户已持有该券 409/10010。

订单 JSON 字段：`id userId couponId`（字符串）`couponName couponType faceValue minSpend status source requestId getTime expireTime useTime? cancelTime? createdAt updatedAt`。

## 秒杀状态机

```
POST /seckill
  校验券(meta 缓存→回源 GetCoupon；启用/秒杀类型/时间窗，窗口任一端为 null 即该端不限)
  enter.lua ─ 1 成功 | 0 售罄 | -2 冷却 | -3 重复 | -4 未预热
  发布 seckill_order_create(key=userId，等 ack ≤ 500ms) ── 失败 ─▶ rollback.lua(ENQUEUE_FAILED) ─▶ 503
  202 QUEUED
        │
        ▼   请求哈希 ck:sk:req:{rid}
   QUEUED ──消费者 advance.lua──▶ PROCESSING ──▶ SUCCESS   (订单+通知同一事务)
      │                               │      └──▶ FAILED(OUT_OF_STOCK | REPEAT | LIMIT_EXCEEDED | COUPON_* | SYSTEM_ERROR)
      └──── sweeper：超时无订单 ──▶ release + rollback.lua ──▶ FAILED(TIMEOUT)；有订单 ──▶ SUCCESS
```

消费者每一步都幂等（`Handle`）：advance(PROCESSING) → 已有订单则直接收尾 → 持有上限 → 读券快照 → `stock/deduct`（幂等）
→ 事务插入订单与通知（`ON CONFLICT (user_id, request_id) DO NOTHING`）→ advance(SUCCESS) → 通知 `ResultHook`。

## 订单状态生命周期（`ord.orders.status`）

```
1 已创建 ──订单过期器（expire_time < now）──▶ 3 已过期      （终态；不归还库存）
   │
   └──用户取消 POST /order/cancel ───────────▶ 4 已取消      （终态；归还库存，可再抢）

2 已使用：预留状态，目前不可达——系统里还没有核销流程，没有任何代码会把订单置为 2。
```

- 1 是唯一的出口源，「置 3」与「置 4」都以 `WHERE status = 1` 做 CAS：同一张订单只会终结在其一；取消一张已过期的订单返回 `false`，不触发任何归还。
- **订单过期器**（`orders.Expirer`，`CK_ORDER_EXPIRE_*`）由 `order.Server.Workers()` 与消费者、清扫器一起交给 `app.Run`。
  每轮循环批次：`WITH due AS MATERIALIZED (SELECT ... WHERE status = 1 AND expire_time < now ORDER BY expire_time LIMIT batch FOR UPDATE SKIP LOCKED) UPDATE ... SET status = 3`，
  直到遇到短批。候选查询不带 `user_id`（扫全部 16 个分区），靠迁移 `0002_order_expiry_index.sql` 的部分索引 `(expire_time) WHERE status = 1` 只看待过期的行。
  多副本互不阻塞（被锁的行下一轮再处理）；出错只记日志，下一轮重试；ctx 取消时退出。
- 持有上限（`CK_ORDER_MAX_ACTIVE_*`、`/api/v1/user/coupon/count` 的 `totalCount`）只数状态 1、2：过期之后名额自动让出，`expiredCount` 数状态 3。
  注意「同一用户同一张券只能有一张未取消订单」的部分唯一索引是 `status <> 4`，所以已过期的订单仍然阻止同一用户再领**同一张**券（只释放上限，不释放该券）。

## 不变式（`seckill/simulation_test.go` 与相关测试逐条验证）

1. 每个 requestId 至多一次有效库存扣减、至多一个订单。
2. 守恒：`Redis 计数 + 在途请求数 + 成功订单数 = 初始库存`，计数永不为负。
3. 重复投递、消费者崩溃、coupon 响应丢失、并发的重复处理都不破坏 1、2。
4. transient 错误（`internalapi.IsTransient`、ctx 取消）只重试、**绝不补偿**；重试耗尽进死信，由 sweeper 收尾。
5. 终态不可改：所有状态变更经 Lua CAS。`rollback.lua` 用请求哈希里的 `rolledBack` 字段保证库存**最多回补一次**，
   取消订单与失败终态共用它；回补前库存键必须存在（INCR-if-exists）。占位标记只在值仍等于本 requestId 时才删（任何模式），
   旧请求抹不掉同一用户后来的新标记。`rolledBack` 只活请求哈希的 TTL（24h），所以 TTL 之外的重放不再幂等，
   `orders.Service.Cancel` 对取消已超过 12h（`SeckillRequestTTL/2`）的秒杀订单不再重放归还。
6. 迟到的订单（sweeper/入队失败已判 FAILED 之后才落库）在置 SUCCESS 时被 CAS 拒绝，订单被取消、库存被归还，不会超卖。
7. 取消只做 `status 1→4`，并发取消只有一个赢；归还可重复执行（自愈，限取消后 12h 内，见 5）；只有 `source='seckill'` 的订单才回补
   Redis 计数与占位，管理员发券/常驻券订单只归还 DB 桶（其重放不受 12h 限制：coupon 账本永久幂等）。
8. 分区表的唯一冲突报告分区索引名：代码从不按约束名匹配。预期内的重复用 `ON CONFLICT` 吸收，其余唯一冲突先按请求号回查
   （同一请求的并发重放 PostgreSQL 可能先撞上部分唯一索引），查不到才是「用户已持有该券」。

## Redis 约定补充

- `ck:sk:req:{rid}` 哈希在 keys 契约的字段之外多一个 `rolledBack`（回补幂等标记）。
- `ck:cpn:meta:{id}` 的内容是 `internalapi.CouponInfo` 的 JSON；coupon 变更时只需 `DEL`，order 回源后自己回填（TTL 5 分钟）。
- 脚本：`seckill/lua/{enter,rollback,advance}.lua`，`go:embed` 内嵌，经 `redisx.Scripts` 注册。

## 与其他模块的接缝（`order.New`）

```go
srv, _ := order.New(deps,
    order.WithResultHook(reservationModule),                 // seckill.ResultHook：异步终态后回写预约、发通知（尽力而为）
    order.WithRoutes(func(r gin.IRouter) { /* r 是根路径上已套好网关身份的分组，用完整路径注册（reservation.RoutePrefix 等） */ }),
)
srv.Seckill().Enter(ctx, userID, couponID)                   // 预约到点代抢复用同一个入口
app.Run(ctx, app.Options{Handler: srv.Handler(), Workers: srv.Workers(), ...})
```

## 测试

`CK_TEST_PG_DSN=postgres://postgres@127.0.0.1:54329/postgres?sslmode=disable go test -count=1 ./internal/order/...`
需要真实 PostgreSQL（`dbxtest`）；Redis 用 miniredis，Kafka 用 `testkit.FakeBroker`，coupon 用进程内假服务 `orders/orderstest.FakeCoupon`
（真实的 `internalapi` 客户端经 HTTP 调用它，带幂等账本与故障注入）。数据竞争检测需要 cgo，CI 里加 `-race`。
