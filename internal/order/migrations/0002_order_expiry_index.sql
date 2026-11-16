-- 订单过期器的扫描索引。迁移执行时 search_path 已设为 ord。
-- 过期器（orders.Expirer）每轮取「status = 1 且 expire_time < now()」的一批订单置为已过期，候选查询不带 user_id，
-- 必须扫全部 16 个分区；这个部分索引只包含待过期（status = 1）的行并按 expire_time 排序，
-- 成本与历史订单（已取消/已使用/已过期）的数量无关，行一旦离开 status = 1 就自动退出索引。
-- 在分区表父表上建索引会级联建到每个分区（分区上的索引名形如 orders_p00_expire_time_idx）。
-- IF NOT EXISTS 让本文件可以安全重放；已发布的 0001 不得修改。
-- 注意：这里是事务内的非 CONCURRENTLY 建索引，会在建索引期间阻塞对 orders 的写入；
-- 迁移在服务启动时执行，订单表规模较大的环境应先在低峰期手工按分区 CREATE INDEX CONCURRENTLY，再让本迁移成为空操作。

CREATE INDEX IF NOT EXISTS idx_orders_expire_pending ON orders (expire_time) WHERE status = 1;
