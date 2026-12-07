package redisx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liuyu6610/couponkill-cloud-native/internal/contracts/keys"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/config"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/idgen"
)

var (
	// ErrLeaseLost 表示本实例已不再拥有它的 snowflake 节点号：租约键被删除、过期、被别的实例接手，
	// 或者连续 ttl/2 都没能续期成功。丢号的进程必须立刻停止产出 ID（让 app.Run 关闭进程，由 Kubernetes 重启），
	// 否则可能和接手这个号的实例产出相同的 ID。
	ErrLeaseLost = errors.New("redisx: worker id lease lost")
	// ErrWorkerIDExhausted 表示全部节点号都被存活的实例占着。
	ErrWorkerIDExhausted = errors.New("redisx: no free worker id")
)

// releaseTimeout 是 Release 单次访问 Redis 的上限（关闭钩子不能被一个挂住的 Redis 拖死）。
const releaseTimeout = 2 * time.Second

// WorkerIDOptions 调整 ClaimWorkerID。零值字段取默认值。
type WorkerIDOptions struct {
	// TTL 是租约有效期，默认 keys.WorkerIDTTL。持有者每 RenewEvery 续期，崩溃实例的号最迟 TTL 后被回收。
	TTL time.Duration
	// Slots 是可抢的节点号个数（号为 0..Slots-1），默认且最大为 idgen.MaxWorkerID+1 = 1024。测试用小值制造耗尽。
	Slots int
	// Name 是实例名，默认主机名（Pod 名）。它决定扫描起点 hash(Name)%Slots，也写进令牌方便排障（redis GET ck:wid:N）。
	Name string
	// RenewEvery 是续期间隔，默认 TTL/3。只应在测试里调小。
	RenewEvery time.Duration
	// Now 注入时钟，仅用于“距上次成功续期多久”的判断（测试用）；默认 time.Now。
	Now func() time.Time
	// Logger 默认 slog.Default()。
	Logger *slog.Logger
}

// normalized 返回填好默认值并校验过的副本。
func (o WorkerIDOptions) normalized() (WorkerIDOptions, error) {
	total := int(idgen.MaxWorkerID) + 1
	switch {
	case o.Slots == 0:
		o.Slots = total
	case o.Slots < 0 || o.Slots > total:
		return o, fmt.Errorf("redisx: worker id slots must be in [1,%d], got %d", total, o.Slots)
	}
	if o.TTL <= 0 {
		o.TTL = keys.WorkerIDTTL
	}
	if o.Name == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown-host"
		}
		o.Name = host
	}
	if o.RenewEvery <= 0 {
		o.RenewEvery = max(o.TTL/3, time.Millisecond)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o, nil
}

// WorkerLease 是本实例对一个 snowflake 节点号（ID）的独占租约。
//
// 不变式：
//  1. 租约存续期间（键 ck:wid:{ID} 的值是本实例令牌），没有别的实例能得到同一个号。
//  2. 只有令牌匹配才会续期/删除，过期后被别人接手的号不会被旧持有者的续期或 Release 误伤。
//  3. 租约不可恢复：丢了就是丢了（ErrLeaseLost），不会偷偷重新抢号——重新抢到的号可能和
//     丢号期间别人产出的 ID 的时间窗口重叠，唯一安全的做法是整个进程重启。
//
// 用法见 ClaimWorkerID / WorkerIDFromConfig；Run 交给 app.Run 当后台任务，Release 放进 OnClose。
type WorkerLease struct {
	// ID 是本实例独占的节点号，传给 idgen.New。
	ID int64

	fixed          bool // 显式节点号：没有租约，Run 只是阻塞到 ctx 结束，Release 什么也不做
	rdb            redis.Cmdable
	key            string
	token          string
	ttl            time.Duration
	every          time.Duration
	attemptTimeout time.Duration
	now            func() time.Time
	log            *slog.Logger
	renew          *Script
	release        *Script

	lastOK time.Time // 最近一次成功续期（含初次抢占）的发起时间；只被 Run 所在的 goroutine 使用

	stop     chan struct{} // Release 时关闭：通知 Run 正常退出，而不是把自己删的键当成“丢号”
	stopOnce sync.Once
	mu       sync.Mutex // 保护 released
	released bool
}

// ClaimWorkerID 从 Redis 抢一个全局唯一的 snowflake 节点号。
//
// 算法：从 hash(Name)%Slots 开始依次尝试 SET ck:wid:{n} {令牌} NX PX ttl（起点按主机名分散，
// 避免所有副本同时挤在 0 号），第一个成功的就是本实例的号，扫到末尾回绕；全部被占返回 ErrWorkerIDExhausted。
// Redis 不可用时直接返回错误——不退回主机名哈希，哈希碰撞正是重复 ID 的来源。
//
// 抢到后必须尽快运行 Run（它负责续期）：从抢号到第一次续期之间最多只有 TTL 的空窗。
func ClaimWorkerID(ctx context.Context, rdb redis.Cmdable, opts WorkerIDOptions) (*WorkerLease, error) {
	o, err := opts.normalized()
	if err != nil {
		return nil, err
	}
	token, err := newLeaseToken(o.Name)
	if err != nil {
		return nil, err
	}
	scripts := NewScripts(rdb)
	l := &WorkerLease{
		rdb:            rdb,
		token:          token,
		ttl:            o.TTL,
		every:          o.RenewEvery,
		attemptTimeout: max(o.TTL/6, 50*time.Millisecond),
		now:            o.Now,
		log:            o.Logger,
		renew:          scripts.Add("worker-id-renew", renewLua),
		release:        scripts.Add("worker-id-release", releaseLua),
		stop:           make(chan struct{}),
	}

	start := int(idgen.WorkerIDFromName(o.Name)) % o.Slots
	for i := range o.Slots {
		n := int64((start + i) % o.Slots)
		attemptStart := o.Now()
		ok, err := rdb.SetNX(ctx, keys.WorkerID(n), token, o.TTL).Result()
		if err != nil {
			return nil, fmt.Errorf("redisx: claim worker id (slot %d): %w", n, err)
		}
		if ok {
			l.ID, l.key, l.lastOK = n, keys.WorkerID(n), attemptStart
			o.Logger.Info("worker id lease claimed", "workerId", n, "instance", o.Name,
				"ttl", o.TTL.String(), "renewEvery", o.RenewEvery.String(), "skipped", i)
			return l, nil
		}
	}
	return nil, fmt.Errorf("%w: all %d slots are held by live instances (ttl %v)", ErrWorkerIDExhausted, o.Slots, o.TTL)
}

// FixedWorkerID 返回一个显式节点号的“租约”：不访问 Redis，由部署保证唯一（单实例或测试）。
// 它和真实租约有同样的方法，所以服务装配时不必区分两种情况：Run 阻塞到 ctx 结束后返回 nil，Release 是空操作。
func FixedWorkerID(id int64) *WorkerLease {
	return &WorkerLease{ID: id, fixed: true, stop: make(chan struct{})}
}

// WorkerIDFromConfig 按配置取得本进程的节点号：CK_WORKER_ID>=0 为显式节点号（无租约，不访问 Redis），
// CK_WORKER_ID=-1（默认）从 Redis 抢租约，有效期取 CK_WORKER_ID_TTL。
// 抢不到（Redis 不可用或号用尽）时返回错误，调用方应让服务启动失败。
func WorkerIDFromConfig(ctx context.Context, rdb redis.Cmdable, c config.Common, log *slog.Logger) (*WorkerLease, error) {
	if log == nil {
		log = slog.Default()
	}
	if c.WorkerID >= 0 {
		log.Info("using explicit worker id without a lease; the deployment must keep it unique", "workerId", c.WorkerID)
		return FixedWorkerID(int64(c.WorkerID)), nil
	}
	l, err := ClaimWorkerID(ctx, rdb, WorkerIDOptions{TTL: c.WorkerIDTTL, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("CK_WORKER_ID=-1 needs a worker id lease from Redis: %w", err)
	}
	return l, nil
}

// Run 周期性续期，直到 ctx 结束或 Release 被调用（返回 nil），或丢号（返回包装了 ErrLeaseLost 的错误）。
// 它满足 app.Worker：丢号时返回错误会让 app.Run 关闭整个进程。每个租约只能调用一次 Run。
//
// 续期是带令牌校验的 Lua（键仍是本实例令牌才 PEXPIRE）：
//   - 返回“不是本实例的键”（被删、过期、被接手）：立即视为丢号；
//   - Redis 暂时报错：容忍并重试，但距最近一次成功续期满 ttl/2 仍没成功就视为丢号。
//     此时租约键最多还剩 ttl/2 的寿命，别的实例尚不能接手，进程有 ttl/2 的时间停止产出 ID。
func (l *WorkerLease) Run(ctx context.Context) error {
	if l.fixed {
		select {
		case <-ctx.Done():
		case <-l.stop:
		}
		return nil
	}
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-l.stop:
			return nil
		case <-t.C:
		}
		if err := l.renewOnce(ctx); err != nil {
			return err
		}
	}
}

// renewOnce 做一次续期尝试；只有确认丢号时才返回错误。
func (l *WorkerLease) renewOnce(ctx context.Context) error {
	attemptStart := l.now() // 取发起前的时间：比响应后的时间更保守（键的新到期点晚于它）
	rctx, cancel := context.WithTimeout(ctx, l.attemptTimeout)
	n, err := l.renew.Run(rctx, []string{l.key}, l.token, l.ttl.Milliseconds()).Int64()
	cancel()

	switch {
	case err == nil && n == 1:
		l.lastOK = attemptStart
		return nil
	case ctx.Err() != nil || l.isStopped():
		return nil // 正在关闭：续期失败（或键被 Release 删了）不是丢号
	case err == nil:
		return l.lostError("the lease key expired, was deleted or is owned by another instance")
	}

	l.log.Warn("worker id lease renewal failed; will retry", "workerId", l.ID, "err", err)
	if since := l.now().Sub(l.lastOK); since >= l.ttl/2 {
		return l.lostError(fmt.Sprintf("no successful renewal for %v (limit ttl/2 = %v), last error: %v", since, l.ttl/2, err))
	}
	return nil
}

func (l *WorkerLease) lostError(reason string) error {
	l.log.Error("worker id lease lost; this process must stop minting ids", "workerId", l.ID, "reason", reason)
	return fmt.Errorf("%w: worker id %d (%s)", ErrLeaseLost, l.ID, reason)
}

func (l *WorkerLease) isStopped() bool {
	select {
	case <-l.stop:
		return true
	default:
		return false
	}
}

// Release 归还节点号：先让 Run 正常退出，再仅当键里仍是本实例令牌时删除它（令牌校验，
// 绝不会删掉过期后接手这个号的别的实例的租约）。租约已不存在或已易主不算错误；只有访问 Redis 失败才返回错误，
// 此时租约会在 TTL 后自行过期，调用方可以重试。幂等，应放在 app.Options.OnClose 里（在关闭 Redis 之前执行）。
func (l *WorkerLease) Release(ctx context.Context) error {
	l.stopOnce.Do(func() { close(l.stop) })
	if l.fixed {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	n, err := l.release.Run(rctx, []string{l.key}, l.token).Int64()
	if err != nil {
		return fmt.Errorf("redisx: release worker id %d: %w", l.ID, err)
	}
	l.released = true
	if n == 0 {
		l.log.Warn("worker id lease was already gone when releasing it", "workerId", l.ID)
	} else {
		l.log.Info("worker id lease released", "workerId", l.ID)
	}
	return nil
}

// Close 是 Release 的关闭钩子版本，签名与 app.Options.OnClose 一致：归还失败只记 Warn 并返回 nil。
// 失败只会让租约多占一个 TTL，不应让一次优雅关闭（例如 Redis 先于服务下线）变成非零退出码——
// 这和 Locker.Run 对锁释放失败的处理一致。需要知道失败时直接调用 Release。
func (l *WorkerLease) Close(ctx context.Context) error {
	if err := l.Release(ctx); err != nil {
		l.log.Warn("worker id lease release failed; it will expire on its own", "workerId", l.ID, "ttl", l.ttl.String(), "err", err)
	}
	return nil
}

// newLeaseToken 生成实例唯一的令牌：实例名便于排障，16 字节随机数保证唯一。
func newLeaseToken(name string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("redisx: generate worker id lease token: %w", err)
	}
	return name + "/" + hex.EncodeToString(b[:]), nil
}
