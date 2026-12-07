# CouponKill 架构

> 后端全部是 Go（五个服务 + 一个共享平台层）；前端是 React；Operator 是独立的 Go 模块。
> 本文描述**已实现**的架构与它的不变式：改动行为前先改本文，并让对应的测试保持为真。

## 1. 关键决策

| # | 决策 | 说明 |
|---|------|------|
| D1 | 全部后端改为 Go；前端保持 React/TS | 前端按新的错误语义与少量接口变化同步修改 |
| D2 | 自由重新设计（不要求与旧 Java 实现的接口、表结构、消息格式兼容） | 旧 Java 实现已移除；公开 API 路径与字段尽量保持，前端同步修改 |
| D3 | 保持 5 个独立服务，端口不变 | gateway:8088 user:8081 coupon:8080 order:8082 connector:8085 |
| D4 | 单个根 Go 模块 `github.com/liuyu6610/couponkill-cloud-native`，Go 1.27.0 | Operator 是独立模块（k8s 依赖很重） |
| D5 | **去掉 Nacos、Sentinel、ShardingSphere** | 配置 = 环境变量（Helm ConfigMap/Secret 注入）；服务发现 = K8s DNS / 环境变量里的 URL；限流熔断在网关内置；分库分表改为 PostgreSQL 原生分区 |
| D6 | 单个 PostgreSQL 16 库 `couponkill`，每个服务一个 schema | `usr` `cpn` `ord` `cnx`；服务只访问自己的 schema，跨服务只走内部 HTTP API |
| D7 | Kafka 用 `franz-go`，HTTP 用 `gin`，PG 用 `pgx/v5`，Redis 用 `go-redis/v9`，JWT 用 `golang-jwt/v5` | 日志 `log/slog`（JSON），指标 `prometheus/client_golang` |
| D8 | 公开 API 路径保持 `/api/v1/...`，字段名 camelCase，**ID 一律以字符串输出** | 错误用**真实 HTTP 状态码** + 统一信封（见 §4） |
| D9 | 不再实现的东西 | mock-token 接口（安全缺口）、支付/推送 SPI（无实现的空壳）、Go 沙箱旁路、`/order/**` 旧路径双挂、Java 内部的 shard/deduct-with-shard-id 等端点 |

## 2. 仓库布局

```
go.mod
cmd/{gateway,user,coupon,order,connector}/main.go      # 只做装配：加载配置 → 构建依赖 → app.Run
cmd/migrate/main.go                                      # 可选：单独跑迁移（服务启动时也会自动迁移自己的 schema）
internal/
  platform/                  # 共享基础设施，不含业务
    apperr/                  # 业务错误码 + 类型（已写好，勿改码值）
    config/                  # 环境变量加载（struct tag）+ 校验；CK_ENV=prod 时拒绝默认密钥
    logx/                    # slog 初始化、ctx 里的 logger / request-id
    httpx/                   # gin 引擎工厂 + 中间件 + 信封 + 健康检查 + HTTP 客户端
    authx/                   # JWT 签发/校验、口令哈希、网关身份签名
    dbx/                     # pgxpool、WithTx、迁移执行器（embed.FS）、错误判定
    redisx/                  # 客户端、Lua 脚本注册、分布式锁
    kafkax/                  # 生产者 / 消费组封装（重试、死信、优雅停止）
    idgen/                   # snowflake
    limiter/                 # 令牌桶、熔断器
    app/                     # 生命周期：Run(...)、优雅关闭、就绪聚合
    testkit/                 # miniredis / 内嵌 PostgreSQL / 假 Kafka / httptest 辅助
  contracts/                 # 跨服务共享的类型：events、internalapi（请求响应 + 客户端）、公共 DTO
  gateway/ user/ coupon/ order/ connector/   # 各服务：server.go（路由）、handler/、service/、repo/、jobs/
  <svc>/migrations/*.sql     # 各服务自己 schema 的迁移（go:embed）
build/Dockerfile             # 多服务共用：--build-arg SERVICE=order
```

分层约定（**接口在使用方定义**，便于用假实现测试）：`handler`（HTTP/消息适配，薄）→ `service`（业务规则，定义自己依赖的 `Repo`/`Cache`/`Client` 接口）→ `repo`（pgx/redis 实现）。业务规则必须能不依赖 PG/Redis/Kafka 直接单测。

## 3. 配置

全部环境变量，前缀 `CK_`。公共：`CK_ENV`(dev|prod)、`CK_HTTP_PORT`、`CK_LOG_LEVEL`、`CK_PG_DSN`、`CK_REDIS_ADDR/PASSWORD/DB`、`CK_KAFKA_BROKERS`、`CK_JWT_SECRET`(≥32 字节)、`CK_JWT_ISSUER`、`CK_JWT_AUDIENCE`、`CK_JWT_TTL`、`CK_INTERNAL_TOKEN`、`CK_GATEWAY_SIGN_KEY`(≥32 字节)、`CK_USER_URL/COUPON_URL/ORDER_URL/CONNECTOR_URL`。`CK_ENV=prod` 时：密钥缺失或等于开发默认值 → 启动失败。开发默认值只用于 `CK_ENV=dev`，并在日志里告警。每个服务自己的开关见各服务章节，命名 `CK_<SVC>_<NAME>`。

**snowflake 节点号（`CK_WORKER_ID` / `CK_WORKER_ID_TTL`）**：主键由应用用 snowflake 生成（10 位节点号 = 1024 个槽）。任意两个**存活**实例的节点号必须不同，否则同一毫秒会产出相同的 ID——订单会表现为主键冲突，被映射成 `FAILED(REPEAT)`，对一个合法购买是误判。
Deployment 的副本没有稳定序号，按主机名哈希推导会碰撞，所以**不再哈希**，而是用 Redis 租约（`redisx.WorkerIDFromConfig`，user / coupon / order / connector 四个会生成 ID 的服务都用它）：

- `CK_WORKER_ID>=0`：显式节点号，不占租约、不访问 Redis，由部署保证唯一（单实例、测试）。
- `CK_WORKER_ID=-1`（默认）：启动时抢租约 `ck:wid:{n}`（值=实例令牌）。从 `hash(主机名)%1024` 起依次 `SET NX PX ttl`，第一个成功的就是本实例的号，扫到末尾回绕；1024 个号都被占用或 Redis 不可用 → **启动失败**，不退回哈希。所有服务共用这一个键空间，所以号是全局唯一的（比“同一服务内唯一”更严格）。
- 续期：租约续期是注册给 `app.Run` 的后台任务 `worker-id-lease`，每 ttl/3 用带令牌校验的 Lua 续期（`CK_WORKER_ID_TTL` 默认 30s、下限 10s，默认值是契约常量 `keys.WorkerIDTTL`）。键被删除、过期或被别的实例接手 → 立即判定丢号；Redis 暂时报错则容忍重试，但距最近一次成功续期满 ttl/2 仍没成功也判定丢号。丢号时任务返回 `redisx.ErrLeaseLost`，`app.Run` 关闭整个进程，由 Kubernetes 重启。**不会尝试重新抢号**：丢号期间别的实例可能已经用同一个号产出过 ID。
- 归还：`OnClose` 里 `Close`（令牌匹配才删，幂等；失败只记 Warn，租约自行过期）。崩溃的实例来不及归还，号最迟 ttl 后被回收。
- 已知边界：丢号判定发生在最后一次成功续期后 ≤ ttl/2，此时租约键至少还有 ttl/2 的寿命，别的实例暂时抢不到这个号；但 `app.Run` 关闭期间（排空在途请求，上限 `ShutdownTimeout`，默认 25s）进程仍会处理请求，若在途请求恰在租约键过期、别的实例又抢到同一个号之后生成 ID，仍有极小的碰撞窗口。抢号到 `app.Run` 开始续期之间也只有一个 ttl 的空窗（超过则第一次续期就发现键已过期、进程退出），所以各服务都在迁移之后才抢号——迁移可能因 advisory lock 排队很久。

## 4. HTTP 约定

- 信封：`{"code":200,"message":"ok","data":...}`；失败 `{"code":10002,"message":"库存不足","data":null}`。分页：`data={"items":[...],"total":N,"page":P,"size":S}`。
- HTTP 状态码随错误码走（见 `apperr`）：校验 400、未登录 401、无权限 403、不存在 404、冲突/售罄/重复 409、限流/冷却 429、系统繁忙/下游不可用 503、其余 500。成功 200；秒杀受理 **202**。
- 每个响应带 `X-Request-Id`（入口生成或沿用），日志与错误体里都能关联。
- 入参校验失败返回 400 + 具体字段信息，不得 panic；所有 handler 经 recover 中间件兜底返回 500 信封。
- 健康：`GET /healthz`（存活，不查依赖）、`GET /readyz`（就绪，检查本服务依赖：PG/Redis/Kafka 按需），`GET /metrics`（Prometheus，仅内网）。

## 5. 鉴权与身份传播

- 登录：`POST /api/v1/user/login`（JSON `{username,password}`）→ 签发 HS256 JWT：`sub`=用户 ID、`roles`、`iss`、`aud`、`jti`、`exp`。服务端会话：`SET ck:sess:{jti} 1 EX ttl`。登出：删该 jti 对应键（**按令牌吊销**，不会因重新登录复活）。口令 bcrypt（cost 10）。
- 角色来自 `usr.users.role`（`user`/`admin`），不再有 admin 用户 ID 白名单环境变量。
- **网关**：剥离客户端带来的 `X-User-Id/X-User-Roles/X-Authenticated/X-Gateway-*`；校验 JWT（算法固定 HS256、必须有 exp、容忍 30s 时钟偏差、校验 iss/aud、查 `ck:sess:{jti}`，Redis 超时 50ms，`CK_GATEWAY_REVOCATION_FAIL_OPEN` 默认 true）；通过后转发 `X-User-Id`、`X-User-Roles`、`X-Gateway-Ts`、`X-Gateway-Sig=HMAC-SHA256(CK_GATEWAY_SIGN_KEY, "{userId}|{roles}|{ts}")`。
- **下游服务**：只信带有效 `X-Gateway-Sig` 且 `|now-ts|≤60s` 的身份头（`httpx.RequireGatewayIdentity` 中间件）。因此绕过网关直连（例如 Istio 误配）也无法伪造身份。
- **服务间内部调用**：路径前缀 `/internal/v1/`，要求 `X-Internal-Token`（常量时间比较）。网关对 `/internal/**` 一律返回 404。
- 管理接口：由服务内中间件检查 `roles` 含 `admin`（网关不重复判断业务权限，只做认证）。

## 6. 网关（gateway）

- 反向代理（`httputil.ReverseProxy`）：路由表（最长前缀优先）：
  - `/api/v1/user/coupon/**` → order（用户券统计由 order 拥有数据）
  - `/api/v1/user/**`、`/api/v1/auth/**` → user
  - `/api/v1/coupon/**` → coupon
  - `/api/v1/order/**` → order（含 `/order/reservations/**`、`/order/notifications/**`）
  - `/api/v1/connector/**` → connector
- 免登录：`POST /api/v1/user/register`、`POST /api/v1/user/login`、`GET /api/v1/connector/health`、`GET /api/v1/connector/bindings/by-coupon/{id}`、`GET /api/v1/connector/price-compare`、`GET /api/v1/coupon/available|list|{id}`（C 端只读，沿用 Java 现状：check 前端实际调用后确定，宁严勿松）、`/healthz` `/readyz` `/metrics`。
- **免登录路径的可选身份**：免登录路径不要求令牌，但若带了 `Authorization: Bearer`，网关用与受保护路径**完全相同**的校验（JWT 算法/exp/iss/aud + 会话 `ck:sess:{jti}`）去验证它；全部通过才写入同样的已签名身份头，否则按匿名继续——令牌缺失、格式不对、不合法、过期、已吊销，以及会话存储出错或超时，都**只降级为匿名，绝不返回 401/5xx**（登出后的旧令牌、过期令牌的浏览器照常能用公开页面）。会话存储故障时**不适用 fail-open**：无法确认会话是否仍有效，就不能把令牌当成身份（否则可能已被吊销的管理员令牌会在 Redis 故障期间看到停用券）；这类降级计入 `ck_gateway_public_identity_dropped_total{reason}`。吊销检查关闭（`CK_GATEWAY_REVOCATION_ENABLED=false`）时与受保护路径一致，只校验 JWT。客户端自带的身份头照旧在入口被剥离。带身份的免登录请求只受 IP 令牌桶约束，不消耗用户令牌桶，匿名请求的限流不变。
  - 这样 coupon 服务的 `optionalIdentity` 才能拿到网关签名的身份：**停用券对管理员可见**——`GET /api/v1/coupon/{id}` 与 `GET /api/v1/coupon/list` 对管理员包含停用券（管理后台据此列出并重新启用），匿名、普通用户与令牌失效者仍是 404 / 不含停用券；`available` 始终只含启用券。
- 限流（内置，替代 Sentinel）：每 IP、每用户令牌桶（可配）；`/api/v1/order/seckill` 单独更严；超限 429。每个上游一个熔断器（连续失败 N 次打开，半开探测）；上游超时可配（默认 3s，秒杀 2s）。
- CORS 白名单（`CK_GATEWAY_CORS_ORIGINS`）、路径规范化（拒绝 `..`、`//`、`;`、反斜杠、编码变体 → 400）、请求体大小上限。
- 可观测：访问日志（含 userId、upstream、耗时、状态）、Prometheus 指标（按路由/状态/上游）。

## 7. 数据模型（PostgreSQL，各 schema 的权威描述；SQL 由迁移文件实现）

通用：主键 `BIGINT`（snowflake，应用生成）；时间 `TIMESTAMPTZ`；金额 `NUMERIC(12,2)`；字符串 `TEXT`；状态用 `SMALLINT` + `CHECK`；外键列手工建索引；迁移幂等可重复执行；每个服务启动时在 advisory lock 下运行自己的迁移，`schema_migrations(version, applied_at)` 记录。

- **usr.users**：`id`、`username UNIQUE NOT NULL`、`password_hash`、`phone`、`role`(`user|admin` CHECK)、`status`、`last_active_at`、`created_at`。全局唯一用户名靠单表 UNIQUE（不再分库）。
- **cpn.coupons**：`id`、`name`、`description`、`type`(1 常规/2 秒杀)、折扣/面额字段（沿用 Java 的字段含义，字段名以前端 `types/api.ts` 为准）、`total_stock`、`status`(0 停用/1 启用)、`per_user_limit`、`seckill_start/seckill_end`、`valid_days`、`created_at/updated_at`。
- **cpn.coupon_stock**：`(coupon_id, bucket) PK`、`remaining INT CHECK (remaining >= 0)`。库存拆成 N 个桶（`CK_COUPON_STOCK_BUCKETS`，默认 8）以分散热点行锁。扣减：从 `hash(userId) % N` 桶起循环，`UPDATE ... SET remaining=remaining-1 WHERE coupon_id=$1 AND bucket=$2 AND remaining>0`，全桶无库存才算售罄（售罄 ≠ 乐观锁冲突，不存在版本号）。
- **cpn.stock_ledger**：`request_id PK`、`coupon_id`、`bucket`、`state`(`deducted|released`)、`created_at/updated_at`。**扣减/归还与桶更新在同一事务**，因此对同一 `request_id` 严格幂等、崩溃安全。
- **ord.orders**：按 `user_id` **HASH 分区（16 个）**；`id`、`user_id`、`coupon_id`、`request_id`、`coupon_name`/折扣字段快照（下单时拷贝，列表不再跨服务查询）、`status`(1 已创建/2 已使用/3 已过期/4 已取消 沿用 Java 语义)、`get_time/expire_time/cancel_time`、`source`(`seckill|normal|reservation|admin`)、`created_at/updated_at`。约束：`UNIQUE(user_id, request_id)`；**部分唯一索引 `UNIQUE(user_id, coupon_id) WHERE status <> 4`**（取消后可再抢；已过期的订单仍占着这一行，同一用户不能再领同一张券）；索引 `(user_id, created_at DESC)`、`(coupon_id)`、`(id)`，以及过期扫描用的部分索引 `(expire_time) WHERE status = 1`（迁移 `0002_order_expiry_index.sql`，建在父表上、每个分区各一份）。
  - **订单状态生命周期**：`1 已创建` →（订单过期器，`expire_time < now`）`3 已过期`；`1 已创建` →（用户取消）`4 已取消`；`2 已使用` 是预留状态，**目前不可达**——系统里还没有核销（使用）流程，没有任何代码会把订单置为 2。1 是唯一的出口源：3、4 都是终态，且「置 3」与「置 4」都以 `WHERE status = 1` 做 CAS，同一张订单只会终结在其中之一。持有上限（`CK_ORDER_MAX_ACTIVE_*`、用户券统计里的 `totalCount`）只数状态 1、2，所以过期的券不再占上限；过期**不归还库存**（券已发出并过了有效期）。
- **ord.reservations**（预约帮抢）、**ord.notifications**（站内通知）：字段沿用 Java 的含义，按 `user_id` 建索引；预约扫描用 `(status, trigger_at)` 部分索引。
- **cnx.platform_sku_bindings / cnx.price_maps**：沿用 Java 的含义与唯一约束；同步任务相关列：`last_sync_at`、`last_sync_status`。

种子数据：仅 `CK_SEED_DEMO=true` 时由 user/coupon 服务写入（演示用户 `demo/demo1234`、管理员 `admin/admin1234`、秒杀券与常驻券），生产禁用；种子口令是测试值，不是秘密。

## 8. Redis 键（统一前缀 `ck:`）

| 键 | 类型 | 说明 |
|---|---|---|
| `ck:stock:{couponId}` | int | 秒杀预扣计数器。**由 coupon 服务预热/同步写入**（创建、启动时、管理员预热、连接器同步），order 服务只通过 Lua 读写。键不存在 = 未预热（返回 `NotPreheated`） |
| `ck:sk:user:{couponId}:{userId}` | string | 用户已占位标记（值=requestId），TTL 24h，防重复秒杀；失败/取消时删除 |
| `ck:sk:cool:{couponId}:{userId}` | string | 冷却（可选，`CK_ORDER_SECKILL_COOLDOWN`，默认关） |
| `ck:sk:req:{requestId}` | hash | `{status,userId,couponId,orderId,reason,updatedAt}`，TTL 24h；`status` ∈ QUEUED/PROCESSING/SUCCESS/FAILED；`/seckill/result` 读它并**校验 userId 属主** |
| `ck:sk:inflight` | zset | member=requestId，score=入队毫秒时间戳；sweeper 扫描超时请求 |
| `ck:cpn:meta:{couponId}` | json | 券元数据缓存（状态、类型、时间窗、限购），TTL 5m，coupon 服务变更时主动删除，order 未命中回源内部 API |
| `ck:sess:{jti}` | string | 登录会话，TTL=令牌剩余寿命 |
| `ck:lock:{name}` | string | 分布式锁（`SET NX PX` + 令牌校验释放 + 续租） |
| `ck:rl:*` | — | 网关限流（若用 Redis 滑窗；默认进程内令牌桶，不依赖 Redis） |

Lua 脚本（`internal/order/seckill/lua/*.lua`，`go:embed`）：
- `enter.lua`：KEYS=stock、userMarker、cooldown、reqHash、inflight；原子完成「已占位? → 冷却? → 键存在? → 库存>0? → DECR → SET 占位标记 → HSET req(QUEUED) → ZADD inflight」，返回 `1` 成功、`0` 售罄、`-2` 冷却、`-3` 重复、`-4` 未预热。
- `rollback.lua`：Kafka 发送失败、终态失败或取消订单时：库存键**存在才** `INCR`、**占位标记仅当其值仍等于本 requestId 时才删**（任何模式；同一用户之后的新一轮秒杀写入的是自己的 requestId，不能被旧请求抹掉）、`HSET req FAILED`（取消模式不改状态）、`ZREM inflight`。幂等靠请求哈希的 `rolledBack` 字段，判定独立于 `status`（哈希过期后第一次取消会重建一个只有 `rolledBack`/`updatedAt` 的哈希）；该字段只活 `SeckillRequestTTL`，所以 TTL 之外的重放不再幂等，由调用方（`orders.Service.Cancel`）避免。

## 9. 秒杀状态机（order 服务，核心）

```
POST /api/v1/order/seckill {couponId}
  1 校验券（meta 缓存：启用、秒杀类型、时间窗）→ NotStarted/ActivityEnded/CouponDisabled
  2 enter.lua → 1 才继续；否则映射错误码（0→OutOfStock, -2→CoolingDown, -3→RepeatSeckill, -4→NotPreheated）
  3 发布 Kafka seckill_order_create {requestId,userId,couponId,enqueuedAtMs}，key=userId，同步等待 ack，超时 500ms
     失败 → rollback.lua，返回 503 SystemBusy
  4 返回 202 {requestId, status:"QUEUED"}
前端轮询 GET /api/v1/order/seckill/result?requestId=... → {status, orderId?, reason?}（非属主 404）

消费者（消费组 seckill-order-create-group，手动提交，失败重试带退避，超限进 seckill_order_create_dlt）
  对每条消息，处理必须幂等（任何一步都可能重放）：
  1 读 ck:sk:req:{rid}：已是 SUCCESS/FAILED → 直接提交位点
  2 置 PROCESSING
  3 coupon 内部 POST /internal/v1/stock/deduct {requestId,couponId,userId}（幂等；已扣则返回原桶）
       409 OutOfStock → 终态 FAILED(OUT_OF_STOCK)，rollback.lua
       超时/5xx → 返回错误让消费者重试（同 requestId 重试是安全的）；耗尽重试进 DLT，**不**补偿（交给 sweeper）
  4 单事务：INSERT ord.orders ... ON CONFLICT (user_id, request_id) DO NOTHING + INSERT ord.notifications
       违反 (user_id, coupon_id) 部分唯一索引 → 终态 FAILED(REPEAT)：stock/release + rollback.lua（保留占位标记）
  5 终态 SUCCESS：HSET req，ZREM inflight，提交位点

sweeper（order 服务内定时任务，持有 ck:lock:seckill-sweeper）
  每 30s 取 inflight 中 score < now-120s 的 requestId（每轮 ≤100）：
    按 (user_id, request_id) 查订单 → 存在 ⇒ 终态 SUCCESS
    不存在 ⇒ stock/release（幂等）+ rollback.lua ⇒ 终态 FAILED(TIMEOUT)

订单过期器（order 服务内定时任务，`CK_ORDER_EXPIRE_ENABLED` 默认开，每 `CK_ORDER_EXPIRE_INTERVAL`=1m 一轮）
  每轮循环批次直到遇到短批：一条语句「CTE 取 status=1 AND expire_time < now 的至多 `CK_ORDER_EXPIRE_BATCH`=500 张
  （ORDER BY expire_time，FOR UPDATE SKIP LOCKED，不带 user_id，扫 16 个分区但走部分索引）→ 置 status=3、updated_at=now」。
  多副本安全靠行级 SKIP LOCKED（各取不相交的批，被锁的行留给下一轮，不阻塞、不死锁），不再叠 Redis 锁：
  语句以 status=1 为条件天然幂等，加锁只会多出「抢不到/过期」的失败模式。过期不归还库存、不碰 Redis。
  出错只记日志、下一轮重试，ctx 取消时在批与批之间退出。

取消订单：单事务置 status=4（仅当前为 1）→ 成功后 stock/release（按订单 request_id，幂等）+ 库存键存在才 INCR + 删本请求的占位标记
  对已取消订单再次取消：窗口内（取消后 SeckillRequestTTL/2 = 12h）重放整套归还，用来补完「取消已提交、归还未完成」的崩溃遗留；
  秒杀订单取消超过该窗口后直接返回 true，不再碰 Redis（rolledBack 随请求哈希 24h 过期，之后重放会把计数多加一次、
  并抹掉同一用户后来的占位标记）。常驻券/管理员订单的归还是 coupon 账本上的永久幂等调用，不受窗口限制。
```

不变式（测试必须覆盖）：每个 requestId 至多扣一次库存、至多生成一个订单；Redis 预扣计数 + 在途请求数 + 已成功订单数守恒；重复投递、消费者崩溃、coupon 响应丢失、Kafka 重放、并发取消与支付都不破坏上述不变式。

补充不变式：
- 回补幂等只在请求哈希存活期间成立（`rolledBack` 随哈希 24h 过期）；因此对已取消订单的重复取消，窗口（`SeckillRequestTTL/2`）之外不再重放归还，窗口之内只用来补完崩溃遗留。占位标记在 `rollback.lua` 里永远只按「值 == 本 requestId」删除。
- 订单只会从 1 走向 3 或 4（互斥的 CAS）；持有上限只数 1、2，过期器让过期券让出名额。
- 已知边界：`advance.lua` 在请求哈希已过期（>24h）时，对迟到的建单命令会重建一个 PROCESSING 哈希，若该请求此前已被回补（例如被 sweeper 判 TIMEOUT）而消息 24h 后才被消费，失败分支会把 Redis 计数再回补一次。触发条件是「Kafka 消息滞留超过哈希 TTL」，运维上应保证消费组不会停摆这么久（滞留期间 sweeper 已把请求收尾并留下 coupon 墓碑，DB 库存不受影响）。

## 10. 各服务职责与 API

**user（8081）**：`POST /api/v1/user/register`、`POST /login`（JSON 体；口令永不进 URL）、`POST /logout`（吊销当前 jti；网关身份头里没有 jti，所以网关必须原样转发 `Authorization`，user 服务据此验签取 jti 并核对 `sub`）、`GET /profile`、`POST /api/v1/user/batch/generate`（admin，压测造用户，JSON 体 `{prefix,start,count,password?}`，整批共用一个 bcrypt 哈希）。登录对未知用户做等价 bcrypt 比较（防枚举/时序），错误统一「用户名或密码错误」。登录刷新 `last_active_at`（每用户每小时至多一次）。`/internal/v1/users/{id}`（可选，内部取展示名）。

**coupon（8080）**：公共：`GET /api/v1/coupon/available`、`/list`、`/{id}`；管理（admin）：`POST /create`、`POST /{id}/seckill-window`、`POST /{id}/status`、`DELETE /{id}`、`POST /admin/grant`（调 order 内部 `POST /internal/v1/orders/grant`）、`POST /preheat-stock`、`POST /preheat-stock/{id}`；内部：`POST /internal/v1/stock/deduct`、`/stock/release`、`/stock/sync {couponId,available,source,mode?}`（连接器同步平台库存并刷新 Redis；**缺省/`min` 只降不升**：生效值 = min(当前剩余, available)，因为平台读数可能是恒定值或过期值，按它「设置」会把已卖出的库存重置回去造成超卖；只有显式 `set`（管理员 force）才可抬高；响应的 `available` 是实际生效值）、`GET /internal/v1/coupons/{id}`。创建秒杀券/改状态/改时间窗后：事务提交后删除 `ck:cpn:meta:*` 并预热 `ck:stock:*`。启动时对启用中的秒杀券预热（取代 `coupon.cache.preload`）。没有分片/补偿/异步扣减等内部端点：库存扣减与归还只有 `stock/deduct`、`stock/release` 两个幂等入口。

**order（8082）**：`POST /api/v1/order/seckill`、`GET /seckill/result`、`POST /create`（常驻券；秒杀券返回 `10012` 要求走 seckill）、`POST /cancel`、`GET /check/{couponId}`、`GET /user/me`、`GET /user/{userId}`（admin）、`GET /admin`（admin 分页，页大小与最大偏移封顶）、`GET /api/v1/user/coupon/count`；预约：`/api/v1/order/reservations`（POST、DELETE /{id}、GET /mine、GET /{id}）；通知：`/api/v1/order/notifications`（GET /mine、/unread-count、POST /{id}/read、/read-all）；内部：`POST /internal/v1/orders/grant`。预约扫描任务用 `FOR UPDATE SKIP LOCKED`，到点代用户走与手动秒杀同一条流水线（入口函数复用），结果回写预约并产生通知。后台任务：建单消费者、超时清扫器、订单过期器（§9；`CK_ORDER_EXPIRE_*`）。

**connector（8085）**：13 个端点（绑定、价格映射、同品比价、探测、同步、健康、平台列表）；平台适配器接口 `PlatformAdapter`（jd/pdd/tb/mock，外部调用统一超时 + 重试 + 熔断，参数用环境变量，缺凭证即禁用该平台）；库存同步任务持 `ck:lock:connector-sync`，逐条续租，批次有时间预算，**最久未同步优先**，失败也刷新 `last_sync_at`，结果经 coupon 内部 `stock/sync` 落地。管理员接口要求 admin 角色。

## 11. 测试策略（TDD，纵向切片：一个测试 → 一段实现）

- 单测通过**公开接口**验证行为，不 mock 内部协作者；只在系统边界（PG、Redis、Kafka、外部平台 HTTP）用替身：Redis → `miniredis`（支持 Lua）；Kafka → `testkit.FakeBroker`；外部 HTTP → `httptest`；PG → `testkit.PG(t)`：优先读 `CK_TEST_PG_DSN`，否则启动内嵌 PostgreSQL（`fergusstrange/embedded-postgres`），都不可用则 `t.Skip` 并给出原因（CI 必须配置 DSN，不得因跳过而绿）。
- 必须有的测试：错误码/HTTP 映射表；JWT 与网关签名（篡改、过期、重放时间窗）；每个 handler 的成功与失败路径；§9 不变式（并发 + 重放 + 崩溃注入）；SQL 约束（部分唯一索引、分区、幂等迁移跑两次）；网关路由/鉴权/限流/熔断；connector 同步预算与轮转。
- 命令：`go vet ./cmd/... ./internal/... && go test -count=1 ./cmd/... ./internal/...`。数据竞争检测需要 cgo（本机无 gcc）：CI 里加 `-race`。

## 12. 交付与部署

- `build/Dockerfile`：多阶段、`golang:1.27-alpine` 构建、`distroless/static:nonroot` 运行，`ARG SERVICE`；镜像 `couponkill-<svc>`；探针 `/healthz` `/readyz`。
- Helm（`charts/couponkill`）：5 个 Deployment + ConfigMap/Secret 注入 `CK_*`；删除 nacos、sentinel、db-init（迁移由服务自己执行）；保留 PG/Redis/Kafka、KEDA（消费组 `seckill-order-create-group`、主题 `seckill_order_create`）、Istio（仅暴露 gateway）、监控；DLT 主题预建。
- CI：Go（vet + test + 在 `services: postgres, redis` 下跑集成测试）、前端（lint/test/build）、Helm 渲染断言、Operator。
- 本地：`docker-compose.migration.yml` 保留 PG/Redis/Kafka，移除 Nacos；`scripts/` 里的冒烟/压测脚本改为对新 API；新增 Go 编写的 E2E（`test/e2e`，`CK_E2E_BASE_URL` 指向运行中的栈）：注册→登录→查券→秒杀→轮询→取消→再抢。

## 13. 代码地图与完成定义

| 路径 | 内容 |
|---|---|
| `cmd/<svc>/main.go` | 只做装配：配置 → 日志 → 依赖 → `app.Run`；`cmd/devinfra` 是无 Docker 时的 Redis/Kafka 开发替身 |
| `internal/platform/**` | 共享基础设施，API 速查见 `internal/platform/README.md` |
| `internal/contracts/**` | 跨服务契约：`keys`（Redis 键）、`events`（Kafka 载荷）、`internalapi`（内部端点与客户端） |
| `internal/<svc>/**` | 各服务：`handler`（HTTP 适配）→ `service`（业务规则，自带依赖接口）→ `repo`（pgx / redis）；每个服务目录有 README |
| `internal/<svc>/migrations/*.sql` | 各服务自己 schema 的迁移，服务启动时在 advisory lock 下执行 |
| `test/e2e` | 对真实五个服务进程的端到端测试（`CK_E2E_BASE_URL`） |
| `build/Dockerfile`、`charts/couponkill`、`docker-compose.yml`、`k8s-istio` | 交付与部署 |

完成定义：`go vet` 与 `go test` 全绿、每条行为有测试、公开标识符有文档注释、无 TODO/占位。
