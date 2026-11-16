package orders_test

// Cancel 对「已经取消」的订单重放归还的时间窗：窗口内用来补完崩溃遗留的归还，窗口外必须是纯幂等的空操作。
// 秒杀订单的 Redis 回补只在请求哈希（TTL 24h）存活期间幂等，窗口之外再回补会把计数多加一次。

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/liuyu6610/couponkill-cloud-native/internal/contracts/keys"
	"github.com/liuyu6610/couponkill-cloud-native/internal/order/orders"
)

// recancelWindow 是被测实现允许重放归还的上限（请求哈希 TTL 的一半）；测试只依赖这个对外可见的比例。
const recancelWindow = keys.SeckillRequestTTL / 2

func (e *env) cancelOK(user, orderID int64) {
	e.t.Helper()
	res := e.cancel(user, orderID)
	var done bool
	res.Decode(&done)
	if res.Status != http.StatusOK || !done {
		e.t.Fatalf("cancel = %d %s, want an idempotent success", res.Status, res.Body)
	}
}

// 去掉 Cancel 里按 CancelTime 判断的窗口检查，旧订单的重复取消会再次调用 Restorer，本测试变红。
func TestCancelDoesNotReplayTheRestoreOfASeckillOrderCancelledLongAgo(t *testing.T) {
	e := newEnv(t)
	o := e.insertSeckillOrder(42, seckillCoupon, "rid-old")
	e.cancelOK(42, o.ID)
	if e.restorer.count() != 1 {
		t.Fatalf("the first cancel must restore once, got %d", e.restorer.count())
	}

	e.clock.Advance(recancelWindow + time.Minute)
	e.cancelOK(42, o.ID)
	e.cancelOK(42, o.ID)

	if e.restorer.count() != 1 {
		t.Fatalf("restorer calls = %d: a re-cancel past the window must be a pure no-op", e.restorer.count())
	}
	got, _, _ := orders.FindByID(context.Background(), e.db.Pool, 42, o.ID)
	if got.Status != orders.StatusCancelled {
		t.Fatalf("status = %d", got.Status)
	}
}

// 窗口之内的重放照旧：把「提交取消之后、归还之前崩溃」遗留的归还补完。
// 把窗口收得太小（例如 0），这个测试变红。
func TestCancelInsideTheWindowStillReplaysTheRestore(t *testing.T) {
	e := newEnv(t)
	o := e.insertSeckillOrder(42, seckillCoupon, "rid-recent")
	e.restorer.fail = 1
	if res := e.cancel(42, o.ID); res.Status != http.StatusInternalServerError {
		t.Fatalf("the interrupted cancel = %d %s", res.Status, res.Body)
	}

	e.clock.Advance(recancelWindow - time.Minute)
	e.cancelOK(42, o.ID)

	if e.restorer.count() != 2 {
		t.Fatalf("restorer calls = %d, want the retry inside the window to run the restore again", e.restorer.count())
	}
}

// 第一次取消始终执行归还；取消发生在刚刚（CancelTime = 现在），不受窗口影响。
func TestFirstCancelOfASeckillOrderRestoresExactlyOnceRegardlessOfItsAge(t *testing.T) {
	e := newEnv(t)
	o := e.insertSeckillOrder(42, seckillCoupon, "rid-aged")
	e.clock.Advance(3 * keys.SeckillRequestTTL)

	e.cancelOK(42, o.ID)

	if e.restorer.count() != 1 {
		t.Fatalf("restorer calls = %d: an old order's first cancel is a real restore", e.restorer.count())
	}
}

// 常驻券订单没有 Redis 回补，DB 归还靠 coupon 账本永久幂等：窗口之外的重试仍然有用（补完当年没成功的 release），不受影响。
func TestCancelOfANormalOrderIsNotSubjectToTheWindow(t *testing.T) {
	e := newEnv(t)
	o := e.mustCreate(42, normalCoupon)
	e.cancelOK(42, o.ID)
	if e.coupon.ReleaseCalls() != 1 {
		t.Fatalf("release calls = %d after the first cancel", e.coupon.ReleaseCalls())
	}

	e.clock.Advance(recancelWindow + time.Hour)
	e.cancelOK(42, o.ID)

	if e.coupon.ReleaseCalls() != 2 || e.coupon.Stock(normalCoupon) != 10 {
		t.Fatalf("release calls %d stock %d: the idempotent DB release keeps healing", e.coupon.ReleaseCalls(), e.coupon.Stock(normalCoupon))
	}
}
