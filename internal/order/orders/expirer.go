package orders

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/logx"
)

// ExpirerOptions 配置订单过期器；零值字段取默认值。
type ExpirerOptions struct {
	// Interval 是两轮之间的间隔，默认 1m（CK_ORDER_EXPIRE_INTERVAL）。
	Interval time.Duration
	// Batch 是每个批次最多过期的订单数，默认 500（CK_ORDER_EXPIRE_BATCH）。
	Batch int
	// Now 返回当前时间，测试注入；默认 time.Now。
	Now func() time.Time
}

func (o ExpirerOptions) withDefaults() ExpirerOptions {
	if o.Interval <= 0 {
		o.Interval = time.Minute
	}
	if o.Batch <= 0 {
		o.Batch = 500
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Expirer 定时把「已创建、已过期」的订单置为已过期（status 1→3），让持有上限（只数 status 1、2）
// 不再被过期的券永久占满。过期不归还库存：券已经发出并过了有效期，库存不回流。
//
// 多实例并发安全靠行级的 FOR UPDATE SKIP LOCKED（见 ExpireDue），不另加 Redis 分布式锁：
// 每个副本每轮只执行一条走部分索引的廉价语句，各取不相交的批；语句本身以 status = 1 为条件，天然幂等，
// 即使多个副本同时跑也不会重复处理或互相阻塞。再叠一把锁只会增加「抢不到锁/锁过期」的失败模式，换不来任何正确性。
type Expirer struct {
	db   Querier
	opts ExpirerOptions
}

// NewExpirer 创建过期器；db 通常是 *pgxpool.Pool。
func NewExpirer(db Querier, opts ExpirerOptions) (*Expirer, error) {
	if db == nil {
		return nil, errors.New("orders: expirer needs a database")
	}
	return &Expirer{db: db, opts: opts.withDefaults()}, nil
}

// Run 循环执行过期直到 ctx 取消（返回 nil）。单轮失败只记日志，不会让 worker 退出。
func (x *Expirer) Run(ctx context.Context) error {
	ticker := time.NewTicker(x.opts.Interval)
	defer ticker.Stop()
	for {
		x.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// tick 执行一轮并隔离错误与 panic；ctx 取消引起的错误属于正常关闭，不记为失败。
func (x *Expirer) tick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			logx.From(ctx).Error("order expirer panicked", "panic", fmt.Sprint(r))
		}
	}()
	n, err := x.Once(ctx)
	switch {
	case err != nil && ctx.Err() == nil:
		logx.From(ctx).Error("order expirer round failed", "expired", n, "err", err)
	case n > 0:
		logx.From(ctx).Info("order expirer expired orders", "count", n)
	}
}

// Once 执行一轮：反复处理一批（至多 Batch 张）直到遇到短批，返回本轮置为已过期的订单总数。
// 出错时返回已处理的条数与错误（已提交的批不回滚）；ctx 取消时在批与批之间立即返回 ctx 的错误。
func (x *Expirer) Once(ctx context.Context) (int, error) {
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := ExpireDue(ctx, x.db, x.opts.Now(), x.opts.Batch)
		if err != nil {
			return total, err
		}
		total += int(n)
		if int(n) < x.opts.Batch {
			return total, nil
		}
	}
}
