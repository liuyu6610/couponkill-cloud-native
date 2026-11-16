import { http } from '../lib/apiClient'
import { toList } from '../lib/page'
import { CouponType } from '../types/api'
import type { Coupon } from '../types/api'

/** 创建优惠券的请求体（JSON，POST /api/v1/coupon/create，admin） */
export interface CreateCouponParams {
  name: string
  description?: string
  type: number
  /** 金额，最多两位小数 */
  faceValue: number
  minSpend: number
  validDays: number
  perUserLimit: number
  /** 发行总量；秒杀券即秒杀总库存 */
  totalStock: number
  /** ISO-8601（带时区），如 2026-11-06T10:00:00.000Z */
  seckillStartAt?: string
  seckillEndAt?: string
}

/**
 * 管理台全量拉取 /api/v1/coupon/list 时每页的条数：后端允许的最大值
 * （internal/coupon/service 的 MaxPageSize=100，超过会被 400 拒绝）。不带 size 时后端只给 20 条。
 */
const ADMIN_LIST_PAGE_SIZE = 100

/** 全量拉取的页数硬上限，防止 total 异常或服务端不收敛时无限翻页（100 页 × 100 条 = 1 万张券） */
const ADMIN_LIST_MAX_PAGES = 100

/** /coupon/list 的 data：分页信封（含 total）或老接口的裸数组 */
type CouponListData = Coupon[] | { items: Coupon[]; total?: number }

/** 取分页信封里的 total；裸数组或缺字段时为 undefined（调用方改用「是否满页」判断） */
function totalOf(raw: CouponListData | null | undefined): number | undefined {
  if (!raw || Array.isArray(raw)) return undefined
  return typeof raw.total === 'number' ? raw.total : undefined
}

// 优惠券接口（对齐 coupon-service: /api/v1/coupon/**）；列表兼容裸数组与分页信封
export const couponService = {
  // 可用优惠券列表（公开；后端一次返回全部，最多 1000 条，不分页）
  async getAvailableCoupons(): Promise<Coupon[]> {
    return toList(await http.get<Coupon[] | { items: Coupon[] }>('/api/v1/coupon/available'))
  },

  /**
   * 全部优惠券（管理台用，含停用券）：按后端上限 size=100 从 page=1 起逐页拉取并按页序合并。
   *
   * 停止条件（任一满足即停，第 1 页的响应直接复用，不重复请求）：
   * - 本页没有新券（空页，或服务端无视分页参数而重复返回同一页）；
   * - 累计条数已达信封里的 total（最后一页恰好满页也不会多请求一页）；
   * - 本页不满 size（已是最后一页；裸数组响应没有 total，靠这一条收尾）。
   * 翻页期间若有新券插入导致页间重叠，按 id 去重并保留首次出现的顺序。
   * 最多翻 100 页，超出则告警并返回已取到的部分，避免失控循环。
   * 任何一页请求失败都会直接抛出（ApiError，由 apiClient 已记录日志），不返回被截断的列表，
   * 以免管理台把残缺的列表当成全部券展示。
   */
  async getAllCoupons(): Promise<Coupon[]> {
    const byId = new Map<string, Coupon>()
    for (let page = 1; page <= ADMIN_LIST_MAX_PAGES; page++) {
      const raw = await http.get<CouponListData>('/api/v1/coupon/list', {
        params: { page, size: ADMIN_LIST_PAGE_SIZE },
      })
      const items = toList(raw)
      const before = byId.size
      for (const c of items) {
        const key = String(c.id)
        if (!byId.has(key)) byId.set(key, c)
      }
      if (byId.size === before) break
      const total = totalOf(raw)
      if (total !== undefined && byId.size >= total) break
      if (items.length < ADMIN_LIST_PAGE_SIZE) break
      if (page === ADMIN_LIST_MAX_PAGES) {
        console.warn(
          `[couponService] getAllCoupons 翻满 ${ADMIN_LIST_MAX_PAGES} 页仍未取完，已截断返回 ${byId.size} 条`,
        )
      }
    }
    return [...byId.values()]
  },

  // 优惠券详情
  async getCouponById(id: string): Promise<Coupon> {
    return http.get<Coupon>(`/api/v1/coupon/${encodeURIComponent(id)}`)
  },

  // 秒杀优惠券：后端无专用列表接口，从可用列表按 type 过滤
  async getSeckillCoupons(): Promise<Coupon[]> {
    const all = await couponService.getAvailableCoupons()
    return all.filter((c) => c.type === CouponType.SECKILL)
  },

  /** 管理写：创建（admin）。POST /create {…} → Coupon */
  async createCoupon(params: CreateCouponParams): Promise<Coupon> {
    return http.post<Coupon>('/api/v1/coupon/create', params)
  },

  /** 管理写：更新秒杀时间窗。POST /{id}/seckill-window {seckillStartAt, seckillEndAt}（ISO-8601） */
  async updateSeckillWindow(id: string, seckillStartAt: string, seckillEndAt: string): Promise<Coupon> {
    return http.post<Coupon>(`/api/v1/coupon/${encodeURIComponent(id)}/seckill-window`, {
      seckillStartAt,
      seckillEndAt,
    })
  },

  /** 管理写：更新状态 0/1。POST /{id}/status {status} */
  async updateCouponStatus(id: string, status: number): Promise<number> {
    return http.post<number>(`/api/v1/coupon/${encodeURIComponent(id)}/status`, { status })
  },

  /** 管理写：删除。DELETE /{id} */
  async deleteCoupon(id: string): Promise<number> {
    return http.del<number>(`/api/v1/coupon/${encodeURIComponent(id)}`)
  },
}

export default couponService
