package redisx_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liuyu6610/couponkill-cloud-native/internal/contracts/keys"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/config"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/idgen"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/redisx"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/testkit"
)

const leaseTTL = 30 * time.Second

// claimLease 抢一个租约；测试结束时尽力归还。未指定 Name 时用固定名字，让所有调用方从同一个槽开始扫描（最坏的争用）。
func claimLease(t *testing.T, rdb redis.Cmdable, o redisx.WorkerIDOptions) *redisx.WorkerLease {
	t.Helper()
	if o.Name == "" {
		o.Name = "order-7d9f8c6b5-abcde"
	}
	l, err := redisx.ClaimWorkerID(context.Background(), rdb, o)
	if err != nil {
		t.Fatalf("ClaimWorkerID: %v", err)
	}
	t.Cleanup(func() { _ = l.Release(context.Background()) })
	return l
}

// runLease 在后台运行续期循环，返回取消函数与结果通道。
func runLease(t *testing.T, l *redisx.WorkerLease) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	t.Cleanup(cancel)
	return cancel, done
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return in time")
		return nil
	}
}

func assertStillRunning(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("Run returned although the lease must still be held: %v", err)
	default:
	}
}

func leaseKeys(mr interface{ Keys() []string }) []string {
	var out []string
	for _, k := range mr.Keys() {
		if strings.HasPrefix(k, "ck:wid:") {
			out = append(out, k)
		}
	}
	return out
}

// nameWithStart 找一个主机名，使其扫描起点（哈希对 slots 取模）恰为 want。
func nameWithStart(t *testing.T, slots, want int) string {
	t.Helper()
	for i := range 10000 {
		name := fmt.Sprintf("pod-%d", i)
		if int(idgen.WorkerIDFromName(name))%slots == want {
			return name
		}
	}
	t.Fatalf("no name hashes to slot %d of %d", want, slots)
	return ""
}

// ---------- 抢占 ----------

// 根因回归：64 个同主机名（哈希起点完全相同）的实例并发抢号，必须各得一个互不相同的号。
// 旧实现按主机名哈希推导，这 64 个实例会得到同一个号。
func TestClaimWorkerIDConcurrentClaimsAreAllDistinct(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	const n = 64
	ids := make([]int64, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{Name: "same-host"})
			errs[i] = err
			if err == nil {
				ids[i] = l.ID
			}
		}()
	}
	wg.Wait()

	seen := map[int64]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("claim %d: %v", i, errs[i])
		}
		if ids[i] < 0 || ids[i] > idgen.MaxWorkerID {
			t.Fatalf("claim %d returned out-of-range id %d", i, ids[i])
		}
		seen[ids[i]] = true
	}
	if len(seen) != n {
		t.Fatalf("64 concurrent claims produced only %d distinct ids: %v", len(seen), ids)
	}
	held := leaseKeys(mr)
	if len(held) != n {
		t.Fatalf("expected %d lease keys in redis, got %d", n, len(held))
	}
	tokens := map[string]bool{}
	for _, k := range held {
		v, _ := mr.Get(k)
		if v == "" || tokens[v] {
			t.Fatalf("every lease must carry its own unique token, key %s has %q", k, v)
		}
		tokens[v] = true
	}
}

// 扫描从 hash(主机名)%槽数 开始以分散争用，到末尾回绕。
func TestClaimWorkerIDScansFromTheHostnameHashAndWrapsAround(t *testing.T) {
	rdb, _ := testkit.Redis(t)

	name := "order-7d9f8c6b5-abcde"
	if got := claimLease(t, rdb, redisx.WorkerIDOptions{Name: name}).ID; got != idgen.WorkerIDFromName(name) {
		t.Fatalf("first claim should start at hash(hostname)=%d, got %d", idgen.WorkerIDFromName(name), got)
	}

	rdb2, _ := testkit.Redis(t)
	wrap := nameWithStart(t, 4, 3)
	var got []int64
	for range 4 {
		got = append(got, claimLease(t, rdb2, redisx.WorkerIDOptions{Name: wrap, Slots: 4}).ID)
	}
	want := []int64{3, 0, 1, 2}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("scan order = %v, want %v (start at the hash, wrap past the last slot)", got, want)
		}
	}
}

func TestClaimWorkerIDWritesTheContractKeyWithTTLAndToken(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: 45 * time.Second})
	key := keys.WorkerID(l.ID)
	if !mr.Exists(key) {
		t.Fatalf("lease key %s missing, have %v", key, mr.Keys())
	}
	if ttl := mr.TTL(key); ttl != 45*time.Second {
		t.Fatalf("lease ttl = %v, want 45s", ttl)
	}
}

func TestClaimWorkerIDExhaustionReturnsAnError(t *testing.T) {
	rdb, _ := testkit.Redis(t)
	for range 3 {
		claimLease(t, rdb, redisx.WorkerIDOptions{Slots: 3})
	}
	_, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{Name: "late", Slots: 3})
	if !errors.Is(err, redisx.ErrWorkerIDExhausted) {
		t.Fatalf("a full id space must fail with ErrWorkerIDExhausted, got %v", err)
	}
}

func TestClaimWorkerIDRejectsBadOptions(t *testing.T) {
	rdb, _ := testkit.Redis(t)
	for _, slots := range []int{-1, 1025} {
		if _, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{Slots: slots}); err == nil {
			t.Errorf("Slots=%d must be rejected: the id has only 10 bits", slots)
		}
	}
	l := claimLease(t, rdb, redisx.WorkerIDOptions{}) // 零值 = 全部默认：1024 个槽、契约 TTL
	if l.ID < 0 || l.ID > idgen.MaxWorkerID {
		t.Fatalf("default options returned id %d", l.ID)
	}
}

func TestClaimWorkerIDFailsWithAClearErrorWhenRedisIsDown(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	mr.Close()
	_, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{})
	if err == nil {
		t.Fatal("claiming without Redis must fail; a silent fallback is how duplicate ids happen")
	}
	if errors.Is(err, redisx.ErrWorkerIDExhausted) || !strings.Contains(err.Error(), "worker id") {
		t.Fatalf("the failure must name the worker id and must not look like exhaustion: %v", err)
	}
}

// ---------- 归还与复用 ----------

func TestWorkerIDIsReusableAfterRelease(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	a := claimLease(t, rdb, redisx.WorkerIDOptions{Slots: 1})
	if _, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{Slots: 1}); !errors.Is(err, redisx.ErrWorkerIDExhausted) {
		t.Fatalf("the only slot is held, want ErrWorkerIDExhausted, got %v", err)
	}
	if err := a.Release(context.Background()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if mr.Exists(keys.WorkerID(a.ID)) {
		t.Fatal("Release must delete the key")
	}
	if b := claimLease(t, rdb, redisx.WorkerIDOptions{Slots: 1}); b.ID != a.ID {
		t.Fatalf("released id %d should be claimable again, got %d", a.ID, b.ID)
	}
}

func TestWorkerIDIsReusableAfterTheTTLExpiresWithoutRenewal(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	a := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1}) // 崩溃的实例：从不续期也不归还
	mr.FastForward(leaseTTL - time.Second)
	if _, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1}); !errors.Is(err, redisx.ErrWorkerIDExhausted) {
		t.Fatalf("the lease is still valid for 1s, want ErrWorkerIDExhausted, got %v", err)
	}
	mr.FastForward(2 * time.Second)
	if b := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1}); b.ID != a.ID {
		t.Fatalf("an expired lease must free its id, got %d want %d", b.ID, a.ID)
	}
}

// 令牌校验：过期后被别人接手的号，原持有者晚到的 Release 不能把别人的租约删掉。
func TestReleaseOnlyDeletesTheCallersOwnLease(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	stale := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1})
	mr.FastForward(leaseTTL + time.Second)
	fresh := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1})
	if fresh.ID != stale.ID {
		t.Fatalf("setup: both must own id %d at different times, got %d", stale.ID, fresh.ID)
	}
	key := keys.WorkerID(fresh.ID)

	if err := stale.Release(context.Background()); err != nil {
		t.Fatalf("releasing a lease that is already gone is not an error: %v", err)
	}
	if !mr.Exists(key) {
		t.Fatal("a stale instance deleted the lease of the instance that now owns the id")
	}
	if err := fresh.Release(context.Background()); err != nil || mr.Exists(key) {
		t.Fatalf("the owner must be able to release: err=%v exists=%v", err, mr.Exists(key))
	}
	if err := fresh.Release(context.Background()); err != nil {
		t.Fatalf("Release must be idempotent: %v", err)
	}
}

// ---------- 续期 ----------

func TestRenewalKeepsTheLeaseAlivePastItsOriginalTTL(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond})
	key := keys.WorkerID(l.ID)
	cancel, done := runLease(t, l)

	for range 5 { // 共快进 100s，远超最初的 30s
		mr.FastForward(20 * time.Second)
		waitFor(t, "a renewal to reset the ttl", func() bool { return mr.TTL(key) == leaseTTL })
	}
	assertStillRunning(t, done)
	if _, err := redisx.ClaimWorkerID(context.Background(), rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1}); !errors.Is(err, redisx.ErrWorkerIDExhausted) {
		t.Fatalf("a renewed lease must keep other instances out, got %v", err)
	}

	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatalf("cancelling the context is a normal stop, got %v", err)
	}
	if !mr.Exists(key) {
		t.Fatal("Run must leave releasing to the owner (the shutdown hook), not drop the lease on cancel")
	}
}

func TestReleaseEndsTheRenewalLoopWithoutReportingALoss(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond})
	_, done := runLease(t, l)
	time.Sleep(10 * time.Millisecond)
	if err := l.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, done); err != nil {
		t.Fatalf("a deliberate Release is not a lost lease, Run returned %v", err)
	}
	if mr.Exists(keys.WorkerID(l.ID)) {
		t.Fatal("the key must be gone after Release")
	}
}

// ---------- 丢失 ----------

func TestRunReportsErrLeaseLostWhenTheKeyIsDeleted(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond})
	mr.Del(keys.WorkerID(l.ID)) // 例如 Redis 数据丢失 / 被人工清理
	_, done := runLease(t, l)
	if err := waitDone(t, done); !errors.Is(err, redisx.ErrLeaseLost) {
		t.Fatalf("a deleted lease key must end Run with ErrLeaseLost, got %v", err)
	}
}

func TestRunReportsErrLeaseLostWhenTheKeyBelongsToSomeoneElse(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond})
	key := keys.WorkerID(l.ID)
	if err := mr.Set(key, "another-instance-token"); err != nil {
		t.Fatal(err)
	}
	_, done := runLease(t, l)
	if err := waitDone(t, done); !errors.Is(err, redisx.ErrLeaseLost) {
		t.Fatalf("an overwritten lease must end Run with ErrLeaseLost, got %v", err)
	}
	if v, _ := mr.Get(key); v != "another-instance-token" {
		t.Fatalf("a lost lease must never touch the new owner's key, value is now %q", v)
	}
}

func TestRunReportsErrLeaseLostWhenTheLeaseExpiredBeforeTheFirstRenewal(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond})
	mr.FastForward(leaseTTL + time.Second) // 启动过慢：Run 还没来得及续期租约就过期了
	_, done := runLease(t, l)
	if err := waitDone(t, done); !errors.Is(err, redisx.ErrLeaseLost) {
		t.Fatalf("an expired lease cannot be renewed back, want ErrLeaseLost, got %v", err)
	}
}

// 暂时性的 Redis 错误可以容忍，但距上次成功续期超过 ttl/2 就必须自认丢号：
// 此时租约键最多还剩 ttl/2 的寿命，别的实例尚不能接手，进程有时间停止产出 ID。
func TestTransientRedisErrorsShorterThanHalfTheTTLDoNotLoseTheLease(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	clk := testkit.NewClock(time.Unix(1_800_000_000, 0))
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond, Now: clk.Now})
	key := keys.WorkerID(l.ID)
	_, done := runLease(t, l)

	mr.SetError("LOADING redis is loading the dataset in memory")
	clk.Advance(10 * time.Second) // < ttl/2 = 15s
	time.Sleep(30 * time.Millisecond)
	assertStillRunning(t, done)

	// 一次成功的续期把时间窗口清零：标记 TTL 被重置为 30s，说明续期确实成功了。
	mr.SetError("")
	mr.SetTTL(key, 5*time.Second)
	waitFor(t, "a successful renewal after the outage", func() bool { return mr.TTL(key) == leaseTTL })

	// 距离“最近一次成功”只过了 10s（而不是距起点的 20s）：仍然健康。
	mr.SetError("LOADING redis is loading the dataset in memory")
	clk.Advance(10 * time.Second)
	time.Sleep(30 * time.Millisecond)
	assertStillRunning(t, done)

	clk.Advance(6 * time.Second) // 累计 16s >= ttl/2
	if err := waitDone(t, done); !errors.Is(err, redisx.ErrLeaseLost) {
		t.Fatalf("no successful renewal for more than ttl/2 must end Run with ErrLeaseLost, got %v", err)
	}
}

func TestRedisErrorsLongerThanHalfTheTTLLoseTheLease(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	clk := testkit.NewClock(time.Unix(1_800_000_000, 0))
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1, RenewEvery: time.Millisecond, Now: clk.Now})
	_, done := runLease(t, l)

	mr.SetError("READONLY You can't write against a read only replica.")
	clk.Advance(16 * time.Second)
	err := waitDone(t, done)
	if !errors.Is(err, redisx.ErrLeaseLost) {
		t.Fatalf("a long outage must end Run with ErrLeaseLost, got %v", err)
	}
	if !strings.Contains(err.Error(), "worker id") {
		t.Fatalf("the error should say which id was lost: %v", err)
	}
}

// ---------- 配置入口 ----------

func TestWorkerIDFromConfigExplicitIDNeedsNoRedis(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	mr.Close() // 显式节点号“无租约”：Redis 完全不可用也能取得
	l, err := redisx.WorkerIDFromConfig(context.Background(), rdb, config.Common{WorkerID: 5}, slog.Default())
	if err != nil {
		t.Fatalf("an explicit CK_WORKER_ID must not need Redis: %v", err)
	}
	if l.ID != 5 {
		t.Fatalf("ID = %d, want 5", l.ID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("Run of an explicit id must block until cancelled (it is registered as an app.Worker), got %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatalf("Run after cancel = %v, want nil", err)
	}
	if err := l.Release(context.Background()); err != nil {
		t.Fatalf("releasing an explicit id is a no-op, got %v", err)
	}
}

func TestWorkerIDFromConfigNegativeClaimsALeaseWithTheConfiguredTTL(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	var cfg struct{ config.Common }
	if err := config.Load(&cfg, config.WithMap(map[string]string{"CK_WORKER_ID_TTL": "45s"})); err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerID != -1 {
		t.Fatalf("the default CK_WORKER_ID must be -1 (claim a lease), got %d", cfg.WorkerID)
	}
	l, err := redisx.WorkerIDFromConfig(context.Background(), rdb, cfg.Common, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release(context.Background()) }()
	if ttl := mr.TTL(keys.WorkerID(l.ID)); ttl != 45*time.Second {
		t.Fatalf("lease ttl = %v, want the configured 45s", ttl)
	}
}

// config 的 default tag 是字符串，契约常量是 time.Duration：两处必须一致。
func TestConfigDefaultTTLMatchesTheKeysContract(t *testing.T) {
	var cfg struct{ config.Common }
	if err := config.Load(&cfg, config.WithMap(nil)); err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerIDTTL != keys.WorkerIDTTL {
		t.Fatalf("CK_WORKER_ID_TTL default %v != keys.WorkerIDTTL %v", cfg.WorkerIDTTL, keys.WorkerIDTTL)
	}
}

// Close 是给 app.Options.OnClose 用的版本：归还失败（例如 Redis 先于服务下线）只记日志，
// 不能把一次优雅关闭变成非零退出码——租约会在 TTL 后自行过期。
func TestCloseHookNeverFailsAGracefulShutdown(t *testing.T) {
	rdb, mr := testkit.Redis(t)
	l := claimLease(t, rdb, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1})
	mr.Close() // Redis 先走了
	if err := l.Release(context.Background()); err == nil {
		t.Fatal("Release reports a Redis failure honestly")
	}
	if err := l.Close(context.Background()); err != nil {
		t.Fatalf("the close hook must swallow the failure (it only costs one TTL), got %v", err)
	}

	rdb2, mr2 := testkit.Redis(t)
	l2 := claimLease(t, rdb2, redisx.WorkerIDOptions{TTL: leaseTTL, Slots: 1})
	if err := l2.Close(context.Background()); err != nil || mr2.Exists(keys.WorkerID(l2.ID)) {
		t.Fatalf("Close must release when Redis is healthy: err=%v exists=%v", err, mr2.Exists(keys.WorkerID(l2.ID)))
	}
	if err := redisx.FixedWorkerID(3).Close(context.Background()); err != nil {
		t.Fatalf("Close of an explicit id is a no-op, got %v", err)
	}
}
