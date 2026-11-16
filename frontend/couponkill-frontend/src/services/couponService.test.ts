import { AxiosError } from 'axios'
import type { InternalAxiosRequestConfig } from 'axios'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import instance from '../lib/apiClient'
import type { Coupon } from '../types/api'
import { couponService } from './couponService'

/**
 * getAllCoupons（管理台全量列表）的分页拉取行为。
 * 后端 GET /api/v1/coupon/list 默认每页 20、最大 100（超过 100 直接 400），响应是 {items,total,page,size}；
 * 这里用假适配器模拟服务端，断言真实发出的 query string 与请求次数。
 */

const originalAdapter = instance.defaults.adapter

// 雪花 ID 超过 2^53：必须始终是字符串，任何一层都不能转成 Number
const BASE_ID = 9007199254740993n

/** 生成第 n 张券（id 为大于 2^53 的字符串） */
function coupon(n: number): Coupon {
  return { id: String(BASE_ID + BigInt(n)), name: `券${n}` } as Coupon
}

/** 生成 [from, to] 闭区间的券，保持创建时间倒序的下标顺序 */
function coupons(from: number, to: number): Coupon[] {
  const out: Coupon[] = []
  for (let n = from; n <= to; n++) out.push(coupon(n))
  return out
}

/** 与后端一致的分页信封（total 为全量条数） */
function pageOf(all: Coupon[], total: number, page: number, size: number) {
  const start = (page - 1) * size
  return { items: all.slice(start, start + size), total, page, size }
}

/**
 * 假服务端：记录每次请求的完整 URL（含 query），由 respond(page, size, 第几次请求) 给出响应 data。
 * 返回的数组随请求增长，测试据此断言请求次数与 query。
 */
function serveList(respond: (page: number, size: number, call: number) => unknown): string[] {
  const urls: string[] = []
  instance.defaults.adapter = async (config: InternalAxiosRequestConfig) => {
    const uri = instance.getUri(config)
    urls.push(uri)
    const q = new URL(uri, 'http://gateway.test').searchParams
    const data = respond(Number(q.get('page')), Number(q.get('size')), urls.length)
    return {
      data: { code: 200, message: 'ok', data },
      status: 200,
      statusText: '',
      headers: {},
      config,
      request: {},
    }
  }
  return urls
}

const listUrl = (page: number) => `/api/v1/coupon/list?page=${page}&size=100`

describe('couponService.getAllCoupons 分页拉取', () => {
  let warn: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
  })
  afterEach(() => {
    instance.defaults.adapter = originalAdapter
    vi.restoreAllMocks()
  })

  it('三页：按 page=1,2,3 / size=100 依次请求，结果按页序合并，ID 保持字符串', async () => {
    const all = coupons(1, 250)
    const urls = serveList((page, size) => pageOf(all, all.length, page, size))

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2), listUrl(3)])
    expect(got).toHaveLength(250)
    expect(got.map((c) => c.id)).toEqual(all.map((c) => c.id))
    expect(got.every((c) => typeof c.id === 'string')).toBe(true)
    expect(warn).not.toHaveBeenCalled()
  })

  it('只有一页：恰好一次请求，且带 page=1&size=100', async () => {
    const all = coupons(1, 7)
    const urls = serveList((page, size) => pageOf(all, all.length, page, size))

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1)])
    expect(got.map((c) => c.id)).toEqual(all.map((c) => c.id))
  })

  it('一张券都没有：一次请求，返回空数组', async () => {
    const urls = serveList((page, size) => pageOf([], 0, page, size))

    await expect(couponService.getAllCoupons()).resolves.toEqual([])
    expect(urls).toEqual([listUrl(1)])
  })

  it('裸数组响应仍可用：不满页即结束，只请求一次', async () => {
    const all = coupons(1, 3)
    const urls = serveList(() => all)

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1)])
    expect(got.map((c) => c.id)).toEqual(all.map((c) => c.id))
  })

  it('裸数组没有 total：满页继续翻，直到不满页为止', async () => {
    const all = coupons(1, 130)
    const urls = serveList((page, size) => all.slice((page - 1) * size, page * size))

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got).toHaveLength(130)
  })

  it('累计条数达到 total 就停：最后一页恰好是满页也不再多请求一页', async () => {
    const all = coupons(1, 200)
    const urls = serveList((page, size) => pageOf(all, all.length, page, size))

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got).toHaveLength(200)
  })

  it('遇到空页就停：即使 total 声称还有更多', async () => {
    const first = coupons(1, 100)
    const urls = serveList((page, size) =>
      page === 1 ? pageOf(first, 500, page, size) : { items: [], total: 500, page, size },
    )

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got).toHaveLength(100)
  })

  it('遇到不满页就停：即使 total 声称还有更多', async () => {
    const all = coupons(1, 140)
    const urls = serveList((page, size) => pageOf(all, 500, page, size))

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got).toHaveLength(140)
  })

  it('翻页期间有新券插入导致页间重叠：按 ID 去重并保留首次出现的顺序', async () => {
    // 第 2 页以第 1 页最后一张（第 100 张）开头，等价于翻页中间新插入了一张券
    const page1 = coupons(1, 100)
    const page2 = coupons(100, 150)
    const urls = serveList((page, size) =>
      page === 1 ? { items: page1, total: 150, page, size } : { items: page2, total: 150, page, size },
    )

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got.map((c) => c.id)).toEqual(coupons(1, 150).map((c) => c.id))
  })

  it('服务端无视分页参数（每次都回同一整页）：第二页没有新券即停，不会翻满 100 页', async () => {
    const same = coupons(1, 100)
    const urls = serveList(() => same)

    const got = await couponService.getAllCoupons()

    expect(urls).toEqual([listUrl(1), listUrl(2)])
    expect(got).toHaveLength(100)
    expect(warn).not.toHaveBeenCalled()
  })

  it('防失控硬上限：total 永远收敛不了时最多请求 100 页，然后告警并返回已取到的部分', async () => {
    // 每页都是全新的 100 张券、total 大得离谱：只有硬上限能终止循环
    const urls = serveList((page, size) => ({
      items: coupons((page - 1) * 100 + 1, page * 100),
      total: 10_000_000,
      page,
      size,
    }))

    const got = await couponService.getAllCoupons()

    expect(urls).toHaveLength(100)
    expect(urls[0]).toBe(listUrl(1))
    expect(urls[99]).toBe(listUrl(100))
    expect(got).toHaveLength(10_000)
    expect(warn).toHaveBeenCalledTimes(1)
    expect(String(warn.mock.calls[0][0])).toContain('getAllCoupons')
  })

  it('中途某页失败：整体 reject（ApiError），不返回被截断的列表', async () => {
    const all = coupons(1, 250)
    let calls = 0
    instance.defaults.adapter = async (config: InternalAxiosRequestConfig) => {
      calls++
      const q = new URL(instance.getUri(config), 'http://gateway.test').searchParams
      if (calls === 2) {
        const response = {
          data: { code: 50000, message: 'boom', data: null },
          status: 500,
          statusText: '',
          headers: {},
          config,
          request: {},
        }
        throw new AxiosError('Request failed with status code 500', 'ERR_BAD_RESPONSE', config, {}, response)
      }
      const data = pageOf(all, all.length, Number(q.get('page')), Number(q.get('size')))
      return { data: { code: 200, message: 'ok', data }, status: 200, statusText: '', headers: {}, config, request: {} }
    }

    await expect(couponService.getAllCoupons()).rejects.toMatchObject({ name: 'ApiError', status: 500, code: 50000 })
    expect(calls).toBe(2)
  })
})
