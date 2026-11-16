package seckill_test

// 取消订单的 Redis 回补（rollback.lua 的 cancel 模式）与请求哈希 TTL 的交互。
//
// 请求哈希 ck:sk:req:{requestId} 的 rolledBack 字段是回补幂等的唯一依据，而它只活 keys.SeckillRequestTTL（24h）。
// 这里用真实 PostgreSQL + miniredis + 真实 seckill.Service 作为 Restorer，把「哈希过期之后」的取消走一遍。

import (
	"context"
	"testing"
	"time"

	"github.com/liuyu6610/couponkill-cloud-native/internal/contracts/keys"
	"github.com/liuyu6610/couponkill-cloud-native/internal/order/orders"
)

// expireRequestHashes 把假时钟与 miniredis 的 TTL 一起推进 d：请求哈希、占位标记都会过期。
func (e *env) expireRequestHashes(d time.Duration) {
	e.t.Helper()
	e.clock.Advance(d)
	e.mr.FastForward(d)
}

// marker 返回用户占位标记的值（不存在为空串）。
func (e *env) marker(couponID, userID int64) string {
	e.t.Helper()
	v, err := e.mr.Get(keys.SeckillUser(couponID, userID))
	if err != nil {
		return ""
	}
	return v
}

// 复现：用户取消订单 → 请求哈希过期 → 同一用户再次秒杀成功（写入新的占位标记）→ 旧订单被再次取消。
// 旧实现对已取消订单重放整套归还：哈希已不在，rollback.lua 当作「从未回补」，把计数再 INCR 一次，
// 还无条件删掉属于新一轮秒杀的占位标记（用户因此可以被放行第二次）。
func TestRecancelOfAnOldOrderAfterTheRequestHashExpiredLeavesCounterAndNewMarkerAlone(t *testing.T) {
	const stock = 3
	e := newEnv(t)
	e.seed(couponID, stock)
	svc := e.orderService()

	first := e.enter(42, couponID)
	e.consumeAll()
	old := e.mustOrder(42, first)
	if ok, err := svc.Cancel(context.Background(), 42, old.ID); err != nil || !ok {
		t.Fatalf("first Cancel = %v, %v", ok, err)
	}
	if n, _ := e.counter(couponID); n != stock {
		t.Fatalf("counter after the first cancel = %d, want %d", n, stock)
	}

	e.expireRequestHashes(keys.SeckillRequestTTL + time.Hour)
	if e.mr.Exists(keys.SeckillRequest(first)) {
		t.Fatal("precondition: the request hash must have expired")
	}

	second := e.enter(42, couponID)
	e.consumeAll()
	if e.status(second) != "SUCCESS" {
		t.Fatalf("second request status = %q", e.status(second))
	}
	if got := e.marker(couponID, 42); got != second {
		t.Fatalf("precondition: marker = %q, want the new request %q", got, second)
	}

	ok, err := svc.Cancel(context.Background(), 42, old.ID)
	if err != nil || !ok {
		t.Fatalf("re-cancel of the old order = %v, %v; it must stay an idempotent success", ok, err)
	}

	if n, _ := e.counter(couponID); n != stock-1 {
		t.Fatalf("counter = %d, want %d: a re-cancel of an old order must not return stock again", n, stock-1)
	}
	if got := e.marker(couponID, 42); got != second {
		t.Fatalf("marker = %q, want %q: the old order's cancel must not delete the new round's marker", got, second)
	}
	e.assertConserved(couponID, stock)
	if got := e.mustOrder(42, second); got.Status != orders.StatusCreated {
		t.Fatalf("the new order = %+v, must be untouched", got)
	}
	// 用户仍持有第二张券：再秒杀必须被判重复，而不是被放行。
	if _, err := e.svc.Enter(context.Background(), 42, couponID); err == nil {
		t.Fatal("the user holds an order again: a third seckill must be rejected as a repeat")
	}
}

// Lua 层：占位标记属于另一个请求时，回补只做计数与状态，不删标记（任何模式）。
// 去掉 rollback.lua 里 GET == requestId 的判断，标记被删，本测试变红。
func TestRestoreNeverDeletesAMarkerOwnedByAnotherRequest(t *testing.T) {
	e := newEnv(t)
	e.seed(couponID, 3)
	if err := e.mr.Set(keys.Stock(couponID), "2"); err != nil {
		t.Fatal(err)
	}
	other := "00000000000000000000000000000002"
	if err := e.mr.Set(keys.SeckillUser(couponID, 42), other); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.Restore(context.Background(), "00000000000000000000000000000001", couponID, 42); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if got := e.marker(couponID, 42); got != other {
		t.Fatalf("marker = %q, want %q: a rollback may only delete the marker of its own request", got, other)
	}
	if n, _ := e.counter(couponID); n != 3 {
		t.Fatalf("counter = %d, the first restore of a request must still return its unit (want 3)", n)
	}
}

// 属于本请求的占位标记照常被删（取消后用户可以再抢，见 server_test 的端到端用例）。
func TestRestoreDeletesTheMarkerOfItsOwnRequest(t *testing.T) {
	e := newEnv(t)
	e.seed(couponID, 3)
	rid := e.enter(42, couponID)
	e.consumeAll()

	if err := e.svc.Restore(context.Background(), rid, couponID, 42); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if e.marker(couponID, 42) != "" {
		t.Fatal("the marker of the restored request must be deleted")
	}
}

// 订单老于 24h、请求哈希早已过期时第一次取消：计数回补一次；紧接着的重复取消（用户连点、客户端重试）不得再回补。
// 旧实现里第一次回补重建的哈希只有 rolledBack/updatedAt 两个字段，没有 status，
// 第二次取消在 status 判空的分支里直接落到 INCR（幂等标记被无视）。
func TestRepeatCancelRightAfterTheHashExpiredRestoresTheCounterOnlyOnce(t *testing.T) {
	const stock = 3
	e := newEnv(t)
	e.seed(couponID, stock)
	svc := e.orderService()
	rid := e.enter(42, couponID)
	e.consumeAll()
	o := e.mustOrder(42, rid)
	e.expireRequestHashes(keys.SeckillRequestTTL + time.Hour)

	for i := range 3 {
		if ok, err := svc.Cancel(context.Background(), 42, o.ID); err != nil || !ok {
			t.Fatalf("Cancel #%d = %v, %v", i, ok, err)
		}
		if n, _ := e.counter(couponID); n != stock {
			t.Fatalf("counter after cancel #%d = %d, want %d: stock must be returned exactly once", i, n, stock)
		}
	}
	if e.coupon.Stock(couponID) != stock || e.coupon.Held() != 0 {
		t.Fatalf("DB stock %d held %d", e.coupon.Stock(couponID), e.coupon.Held())
	}
}

// 崩溃在「取消已提交、归还未完成」之间（这里用 coupon 的 release 返回 503 模拟）：
// 订单已是已取消，Redis 一点没动；窗口内重试同一个取消必须把归还补完（计数、占位、DB 库存）。
func TestRecentRecancelStillCompletesAnInterruptedRestore(t *testing.T) {
	const stock = 3
	e := newEnv(t)
	e.seed(couponID, stock)
	svc := e.orderService()
	rid := e.enter(42, couponID)
	e.consumeAll()
	o := e.mustOrder(42, rid)
	e.coupon.FailRelease(1)

	if ok, err := svc.Cancel(context.Background(), 42, o.ID); err == nil || ok {
		t.Fatalf("the interrupted cancel = %v, %v, want an error", ok, err)
	}
	if got := e.mustOrder(42, rid); got.Status != orders.StatusCancelled {
		t.Fatalf("status = %d: the cancellation itself is committed", got.Status)
	}
	if n, _ := e.counter(couponID); n != stock-1 || e.marker(couponID, 42) != rid {
		t.Fatalf("counter %d marker %q: nothing may be restored yet", n, e.marker(couponID, 42))
	}

	e.clock.Advance(time.Minute)
	if ok, err := svc.Cancel(context.Background(), 42, o.ID); err != nil || !ok {
		t.Fatalf("the retry inside the window = %v, %v", ok, err)
	}

	if n, _ := e.counter(couponID); n != stock {
		t.Fatalf("counter = %d, want %d after the retry", n, stock)
	}
	if e.marker(couponID, 42) != "" || e.coupon.Stock(couponID) != stock || e.coupon.Held() != 0 {
		t.Fatalf("marker %q DB stock %d held %d: the retry must complete the whole restore", e.marker(couponID, 42), e.coupon.Stock(couponID), e.coupon.Held())
	}
	e.assertConserved(couponID, stock)
}
