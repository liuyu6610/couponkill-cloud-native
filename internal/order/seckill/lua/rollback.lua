-- 回滚一次预扣：库存键存在才 INCR、清占位与冷却、（失败终态时）置 FAILED、移出在途集合。
-- 对同一 requestId 幂等：请求哈希里的 rolledBack 字段保证库存最多回补一次。
-- 该字段只活请求哈希的 TTL（keys.SeckillRequestTTL）：哈希过期后无法再区分「从未回补」与「早已回补」，
-- 因此调用方（orders.Service.Cancel）不得对很久以前取消的订单重放回补；本脚本只保证 TTL 之内的幂等。
-- KEYS 与 enter.lua 相同：1 stock 2 userMarker 3 cooldown 4 reqHash 5 inflight
-- ARGV[1]=requestId ARGV[2]=nowMs ARGV[3]=reason（空串=仅回补，不改状态：取消订单用）
-- ARGV[4]=keepMarker（"1" 保留占位标记：用户仍持有订单时的 REPEAT 失败） ARGV[5]=请求哈希 TTL(秒)
-- 占位标记在任何模式下都只在其值仍等于本 requestId 时才删除：同一用户之后的新一轮秒杀会写入自己的 requestId，
-- 旧请求（旧订单的迟到取消、迟到回滚）不得抹掉它，否则该用户会被放行第二次。
-- 返回：1 本次完成回补；0 此前已回补（空操作）；-1 请求已 SUCCESS 而调用方要求置 FAILED（拒绝，不改任何东西）；
--       -2 请求哈希不存在且要求置 FAILED（过期，只清在途集合）
local fail = ARGV[3] ~= ''
local status = redis.call('HGET', KEYS[4], 'status')
if status == false then
    redis.call('ZREM', KEYS[5], ARGV[1])
    if fail then
        return -2
    end
end
-- rolledBack 的判定独立于 status：取消模式在哈希已过期时会重建一个只有 rolledBack/updatedAt 的哈希（没有 status），
-- 若把这个判定挂在 status 存在的分支上，紧接着的重复取消会无视 rolledBack 再 INCR 一次。
if redis.call('HEXISTS', KEYS[4], 'rolledBack') == 1 then
    redis.call('ZREM', KEYS[5], ARGV[1])
    return 0
end
if fail and status == 'SUCCESS' then
    return -1
end

if redis.call('EXISTS', KEYS[1]) == 1 then
    redis.call('INCR', KEYS[1])
end
if ARGV[4] ~= '1' then
    if redis.call('GET', KEYS[2]) == ARGV[1] then
        redis.call('DEL', KEYS[2])
    end
end
redis.call('DEL', KEYS[3])
if fail then
    redis.call('HSET', KEYS[4], 'status', 'FAILED', 'reason', ARGV[3])
end
redis.call('HSET', KEYS[4], 'rolledBack', '1', 'updatedAt', ARGV[2])
redis.call('EXPIRE', KEYS[4], ARGV[5])
redis.call('ZREM', KEYS[5], ARGV[1])
return 1
