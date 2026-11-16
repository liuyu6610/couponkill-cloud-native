package orders_test

// 订单过期器：把「已创建、已过期」的订单置为 3（已过期），让持有上限不再被过期券永久占满。
// 过期不归还库存（券已经发出去并过期了，库存不回流）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/liuyu6610/couponkill-cloud-native/internal/order/orders"
	"github.com/liuyu6610/couponkill-cloud-native/internal/order/orders/orderstest"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/apperr"
)

// seedOrder 插入一张创建于 getAt、过期于 expireAt 的订单（状态 1），返回订单。
func seedOrder(t *testing.T, pool *pgxpool.Pool, user, coupon int64, getAt, expireAt time.Time) orders.Order {
	t.Helper()
	o := newOrder(user, coupon, "exp-"+strconv.FormatInt(nextID.Add(1), 10))
	o.Now, o.ExpireAt = getAt, expireAt
	mustInsert(t, pool, o)
	got, found, err := orders.FindByRequest(context.Background(), pool, user, o.RequestID)
	if err != nil || !found {
		t.Fatalf("seed order: found=%v err=%v", found, err)
	}
	return got
}

func fetch(t *testing.T, pool *pgxpool.Pool, o orders.Order) orders.Order {
	t.Helper()
	got, found, err := orders.FindByID(context.Background(), pool, o.UserID, o.ID)
	if err != nil || !found {
		t.Fatalf("reload order %d: found=%v err=%v", o.ID, found, err)
	}
	return got
}

// sameOrder 按字段值比较两次读到的订单（指针字段按所指的值比，不比较 time.Location 的内部指针）。
func sameOrder(a, b orders.Order) bool { return fmt.Sprintf("%+v", a) == fmt.Sprintf("%+v", b) }

func newExpirer(t *testing.T, db orders.Querier, now time.Time, batch int) *orders.Expirer {
	t.Helper()
	x, err := orders.NewExpirer(db, orders.ExpirerOptions{Batch: batch, Interval: 10 * time.Millisecond, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewExpirer: %v", err)
	}
	return x
}

func mustOnce(t *testing.T, x *orders.Expirer) int {
	t.Helper()
	n, err := x.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	return n
}

// 只有「已创建且过期」的订单被置 3，updated_at 记下过期时刻；未过期、已取消、已使用、已过期的订单一概不动。
// 把 WHERE status = 1 或 expire_time < now 任一条件去掉，本测试变红。
func TestExpirerExpiresOnlyDueCreatedOrdersAndTouchesNothingElse(t *testing.T) {
	pool := orderstest.NewPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	past := now.Add(-48 * time.Hour)

	due := seedOrder(t, pool, 1, 101, past, now.Add(-time.Hour))
	boundary := seedOrder(t, pool, 2, 101, past, now) // expire_time == now：还没过期
	future := seedOrder(t, pool, 3, 101, past, now.Add(time.Hour))
	cancelled := seedOrder(t, pool, 4, 101, past, now.Add(-time.Hour))
	if won, err := orders.Cancel(ctx, pool, cancelled.UserID, cancelled.ID, now.Add(-2*time.Hour)); err != nil || !won {
		t.Fatalf("cancel seed: %v %v", won, err)
	}
	used := seedOrder(t, pool, 5, 101, past, now.Add(-time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE ord.orders SET status = 2, use_time = $3 WHERE user_id = $1 AND id = $2`, used.UserID, used.ID, past.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	already := seedOrder(t, pool, 6, 101, past, now.Add(-time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE ord.orders SET status = 3 WHERE user_id = $1 AND id = $2`, already.UserID, already.ID); err != nil {
		t.Fatal(err)
	}
	before := map[string]orders.Order{"boundary": fetch(t, pool, boundary), "future": fetch(t, pool, future),
		"cancelled": fetch(t, pool, cancelled), "used": fetch(t, pool, used), "already": fetch(t, pool, already)}

	if n := mustOnce(t, newExpirer(t, pool, now, 100)); n != 1 {
		t.Fatalf("expired %d orders, want exactly the one due created order", n)
	}

	got := fetch(t, pool, due)
	if got.Status != orders.StatusExpired || !got.UpdatedAt.Equal(now) || got.CancelTime != nil || got.UseTime != nil {
		t.Fatalf("due order = %+v, want status 3 stamped at %v", got, now)
	}
	for name, was := range before {
		if after := fetch(t, pool, was); !sameOrder(after, was) {
			t.Errorf("%s order was touched:\n before %+v\n after  %+v", name, was, after)
		}
	}
}

// 第二次运行是空操作；过期订单不会被反复改写（updated_at 不变）。
func TestExpirerSecondRunIsANoOp(t *testing.T) {
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	o := seedOrder(t, pool, 1, 101, now.Add(-48*time.Hour), now.Add(-time.Hour))
	x := newExpirer(t, pool, now, 10)
	if n := mustOnce(t, x); n != 1 {
		t.Fatalf("first run expired %d", n)
	}
	first := fetch(t, pool, o)

	later := newExpirer(t, pool, now.Add(time.Hour), 10)
	if n := mustOnce(t, later); n != 0 {
		t.Fatalf("second run expired %d, want 0", n)
	}
	if again := fetch(t, pool, o); !sameOrder(again, first) {
		t.Fatalf("an expired order was rewritten: %+v -> %+v", first, again)
	}
}

// updateCounter 数「UPDATE ord.orders」语句条数，并可注入失败。
type updateCounter struct {
	orders.Querier
	updates atomic.Int32
	failing atomic.Bool
}

func (c *updateCounter) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "UPDATE ord.orders") {
		c.updates.Add(1)
		if c.failing.Load() {
			return pgconn.CommandTag{}, errors.New("disk full")
		}
	}
	return c.Querier.Exec(ctx, sql, args...)
}

// 25 张到期订单、批大小 10：分三批（10、10、5）处理完，遇到短批停止；各分区的订单都被扫到。
// 去掉批循环（只跑一批）或把批大小当成总上限，本测试变红。
func TestExpirerDrainsMoreThanOneBatchAndStopsAfterAShortOne(t *testing.T) {
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	var all []orders.Order
	for u := int64(1); u <= 25; u++ {
		all = append(all, seedOrder(t, pool, u, 101, now.Add(-72*time.Hour), now.Add(-time.Duration(u)*time.Minute)))
	}
	q := &updateCounter{Querier: pool}

	n, err := newExpirer(t, q, now, 10).Once(context.Background())

	if err != nil || n != 25 {
		t.Fatalf("Once = %d, %v, want all 25", n, err)
	}
	if got := q.updates.Load(); got != 3 {
		t.Fatalf("update statements = %d, want 3 batches (10+10+5), stopping at the short one", got)
	}
	for _, o := range all {
		if got := fetch(t, pool, o); got.Status != orders.StatusExpired {
			t.Fatalf("order %d (user %d) status %d, want expired", o.ID, o.UserID, got.Status)
		}
	}
}

// 批大小恰好整除时多跑一次空批（短批 = 0 行）才停：不漏、不死循环。
func TestExpirerWithAnExactMultipleOfTheBatchEndsOnAnEmptyBatch(t *testing.T) {
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for u := int64(1); u <= 20; u++ {
		seedOrder(t, pool, u, 101, now.Add(-72*time.Hour), now.Add(-time.Hour))
	}
	q := &updateCounter{Querier: pool}

	n, err := newExpirer(t, q, now, 10).Once(context.Background())

	if err != nil || n != 20 || q.updates.Load() != 3 {
		t.Fatalf("Once = %d, %v with %d statements, want 20 rows in 3 statements (10, 10, 0)", n, err, q.updates.Load())
	}
}

// 多个副本同时运行：每张订单恰好被一个副本处理（各副本返回数之和 = 到期订单数），没有死锁/错误。
// 并发测试，配合 -count=20 运行。
func TestConcurrentExpirersProcessEveryDueOrderExactlyOnce(t *testing.T) {
	const due, replicas = 150, 4
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for u := int64(1); u <= due; u++ {
		seedOrder(t, pool, u, 101, now.Add(-72*time.Hour), now.Add(-time.Duration(u)*time.Second))
	}
	for u := int64(1000); u < 1010; u++ { // 不该被碰的未过期订单
		seedOrder(t, pool, u, 101, now.Add(-time.Hour), now.Add(time.Hour))
	}

	var wg sync.WaitGroup
	var total atomic.Int64
	start := make(chan struct{})
	for range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			n, err := newExpirer(t, pool, now, 7).Once(context.Background())
			if err != nil {
				t.Errorf("Once: %v", err)
			}
			total.Add(int64(n))
		}()
	}
	close(start)
	wg.Wait()

	if total.Load() != due {
		t.Fatalf("replicas expired %d orders in total, want exactly %d", total.Load(), due)
	}
	if got := rowCount(t, pool, "status = 3"); got != due {
		t.Fatalf("%d rows are expired, want %d", got, due)
	}
	if got := rowCount(t, pool, "status = 1"); got != 10 {
		t.Fatalf("%d rows are still created, want the 10 unexpired ones", got)
	}
}

// 另一个副本（或一个正在取消订单的事务）持有某行锁时，过期器跳过它而不是阻塞：其余订单照常过期，
// 锁释放后下一轮补上。去掉 SKIP LOCKED，Once 会一直等锁，超时变红。
func TestExpirerSkipsRowsLockedByAnotherTransactionInsteadOfBlocking(t *testing.T) {
	pool := orderstest.NewPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	locked := seedOrder(t, pool, 1, 101, now.Add(-72*time.Hour), now.Add(-time.Hour))
	var others []orders.Order
	for u := int64(2); u <= 6; u++ {
		others = append(others, seedOrder(t, pool, u, 101, now.Add(-72*time.Hour), now.Add(-time.Hour)))
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, `SELECT 1 FROM ord.orders WHERE user_id = $1 AND id = $2 FOR UPDATE`, locked.UserID, locked.ID); err != nil {
		t.Fatal(err)
	}

	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	began := time.Now()
	n, err := newExpirer(t, pool, now, 100).Once(bounded)
	if err != nil || n != len(others) {
		t.Fatalf("Once = %d, %v, want the %d unlocked orders (and no blocking)", n, err, len(others))
	}
	if time.Since(began) > 5*time.Second {
		t.Fatalf("Once took %v: it waited for the locked row", time.Since(began))
	}
	if got := fetch(t, pool, locked); got.Status != orders.StatusCreated {
		t.Fatalf("the locked order = %+v, must be left for the next round", got)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := mustOnce(t, newExpirer(t, pool, now, 100)); n != 1 {
		t.Fatalf("next round expired %d, want the previously locked order", n)
	}
	if got := fetch(t, pool, locked); got.Status != orders.StatusExpired {
		t.Fatalf("the previously locked order = %+v", got)
	}
}

// 过期器与取消竞争同一张订单：各自靠 status = 1 的 CAS，订单只会终结在 3 或 4 之一，不会两者都「赢」。
func TestExpirerAndCancelRacingOnTheSameOrderHaveExactlyOneWinner(t *testing.T) {
	pool := orderstest.NewPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for round := range 20 {
		o := seedOrder(t, pool, int64(100+round), 101, now.Add(-72*time.Hour), now.Add(-time.Hour))
		var wg sync.WaitGroup
		var cancelWon bool
		var expired int
		wg.Add(2)
		go func() {
			defer wg.Done()
			won, err := orders.Cancel(ctx, pool, o.UserID, o.ID, now)
			if err != nil {
				t.Errorf("cancel: %v", err)
			}
			cancelWon = won
		}()
		go func() {
			defer wg.Done()
			n, err := newExpirer(t, pool, now, 1000).Once(ctx)
			if err != nil {
				t.Errorf("expire: %v", err)
			}
			expired = n
		}()
		wg.Wait()
		got := fetch(t, pool, o)
		switch {
		case cancelWon && expired == 0 && got.Status == orders.StatusCancelled:
		case !cancelWon && expired >= 1 && got.Status == orders.StatusExpired:
		default:
			t.Fatalf("round %d: cancelWon=%v expired=%d status=%d, want exactly one winner", round, cancelWon, expired, got.Status)
		}
	}
}

// 过期的订单让位给新订单：达到持有上限的用户，旧券过期后可以再领别的券（上限只数状态 1、2）。
// 去掉过期器（或让过期订单仍算持有），第三次下单一直是 CouponLimitExceeded，本测试变红。
func TestHoldingCapFreesUpOnceTheOldCouponsExpire(t *testing.T) {
	e := newEnv(t, func(o *orders.Options) { o.MaxActiveCoupons = 2 })
	e.coupon.AddCoupon(orderstest.NormalCoupon(2002), 5)
	e.coupon.AddCoupon(orderstest.NormalCoupon(2003), 5)
	e.mustCreate(42, normalCoupon)
	e.mustCreate(42, 2002)
	wantFailure(t, e.create(42, 2003), http.StatusConflict, apperr.CouponLimitExceeded)
	x, err := orders.NewExpirer(e.db.Pool, orders.ExpirerOptions{Now: e.clock.Now, Batch: 10})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := x.Once(context.Background()); err != nil || n != 0 {
		t.Fatalf("nothing is due yet, Once = %d, %v", n, err)
	}
	wantFailure(t, e.create(42, 2003), http.StatusConflict, apperr.CouponLimitExceeded)

	e.clock.Advance(8 * 24 * time.Hour) // 券有效期 7 天
	if n, err := x.Once(context.Background()); err != nil || n != 2 {
		t.Fatalf("Once = %d, %v, want both held coupons expired", n, err)
	}

	counts, err := e.svc.Counts(context.Background(), 42)
	if err != nil || counts.Total != 0 || counts.Expired != 2 {
		t.Fatalf("counts = %+v, %v, want 0 held and 2 expired", counts, err)
	}
	if o := e.mustCreate(42, 2003); o.Status != orders.StatusCreated {
		t.Fatalf("order after the expiry = %+v", o)
	}
	// 过期不归还库存。
	if e.coupon.Stock(normalCoupon) != 9 || e.coupon.Stock(2002) != 4 || e.coupon.ReleaseCalls() != 0 {
		t.Fatalf("stock %d/%d releases %d: expiry must not return stock", e.coupon.Stock(normalCoupon), e.coupon.Stock(2002), e.coupon.ReleaseCalls())
	}
}

// 过期订单不能再被取消：返回 false，且不会触发任何库存归还。
func TestCancelOfAnExpiredOrderIsRefusedWithoutReleasingAnything(t *testing.T) {
	e := newEnv(t)
	o := e.mustCreate(42, normalCoupon)
	e.clock.Advance(8 * 24 * time.Hour)
	x, err := orders.NewExpirer(e.db.Pool, orders.ExpirerOptions{Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := x.Once(context.Background()); err != nil || n != 1 {
		t.Fatalf("Once = %d, %v", n, err)
	}

	res := e.cancel(42, o.ID)
	var done bool
	res.Decode(&done)
	if res.Status != http.StatusOK || done {
		t.Fatalf("cancel of an expired order = %d %s, want false", res.Status, res.Body)
	}
	if e.coupon.Stock(normalCoupon) != 9 || e.coupon.ReleaseCalls() != 0 || e.restorer.count() != 0 {
		t.Fatal("an expired order keeps its stock")
	}
}

// 数据库错误不被吞掉：Once 返回包装后的错误和此前已处理的条数；已取消的 ctx 立即返回。
func TestExpirerReportsDatabaseErrorsAndHonoursCancellation(t *testing.T) {
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for u := int64(1); u <= 5; u++ {
		seedOrder(t, pool, u, 101, now.Add(-72*time.Hour), now.Add(-time.Hour))
	}
	q := &updateCounter{Querier: pool}
	q.failing.Store(true)

	n, err := newExpirer(t, q, now, 2).Once(context.Background())
	if err == nil || !strings.Contains(err.Error(), "disk full") || n != 0 {
		t.Fatalf("Once = %d, %v, want the database error surfaced", n, err)
	}
	if rowCount(t, pool, "status = 3") != 0 {
		t.Fatal("a failed statement must not expire anything")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := newExpirer(t, pool, now, 2).Once(ctx); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("Once with a cancelled context = %d, %v", n, err)
	}
}

// Run 周期性地处理新到期的订单，ctx 取消时返回 nil（不是错误），单轮失败不会让 worker 退出。
func TestExpirerRunKeepsExpiringAndStopsOnCancel(t *testing.T) {
	pool := orderstest.NewPool(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	q := &updateCounter{Querier: pool}
	q.failing.Store(true) // 先让前几轮失败：worker 必须活下来
	x := newExpirer(t, q, now, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- x.Run(ctx) }()

	o := seedOrder(t, pool, 1, 101, now.Add(-72*time.Hour), now.Add(-time.Hour))
	deadline := time.Now().Add(10 * time.Second)
	for q.updates.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatal("the run loop never retried after a failed round")
		}
		time.Sleep(5 * time.Millisecond)
	}
	q.failing.Store(false)
	for fetch(t, pool, o).Status != orders.StatusExpired {
		if time.Now().After(deadline) {
			t.Fatal("the run loop never expired the due order")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil on cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestNewExpirerRequiresADatabase(t *testing.T) {
	if _, err := orders.NewExpirer(nil, orders.ExpirerOptions{}); err == nil {
		t.Fatal("a nil database must be rejected")
	}
}
