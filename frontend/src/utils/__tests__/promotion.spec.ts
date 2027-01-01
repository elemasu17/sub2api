import { afterEach, describe, expect, it, vi } from 'vitest'
import { receivePromotion } from '../promotion'

describe('promotion handoff', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    history.replaceState({}, '', '/')
  })
  it('cleans the fragment, preserves existing query, and claims once without blocking registration', () => {
    const token = '003b7d3e-2004-4b70-b48f-584df6a6a264'
    history.replaceState({}, '', '/register?aff=EXAMPLE#promo=' + token)
    const post = vi.fn().mockRejectedValue(new Error('offline'))
    vi.stubGlobal('fetch', post)
    const confirm = receivePromotion()
    expect(receivePromotion()).toBeUndefined()
    expect(post).not.toHaveBeenCalled()
    confirm?.()
    confirm?.()
    expect(location.hash).toBe('')
    expect(location.search).toBe('?aff=EXAMPLE')
    expect(post).toHaveBeenCalledOnce()
    expect(post.mock.calls[0][1].body).toBe(JSON.stringify({ token }))
  })
  it('does not count a signed-in visitor redirected to their dashboard', () => {
    vi.stubGlobal('fetch', vi.fn())
    history.replaceState({}, '', '/register#promo=003b7d3e-2004-4b70-b48f-584df6a6a264')
    const confirm = receivePromotion()
    history.replaceState({}, '', '/dashboard')
    confirm?.()
    expect(fetch).not.toHaveBeenCalled()
  })
  it('does not change normal registration or submit a raw campaign code', () => {
    vi.stubGlobal('fetch', vi.fn())
    history.replaceState({}, '', '/register#help')
    receivePromotion()
    expect(location.hash).toBe('#help')
    history.replaceState({}, '', '/register#promo=11112222')
    receivePromotion()
    expect(fetch).not.toHaveBeenCalled()
  })
})
