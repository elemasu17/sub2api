import { afterEach, describe, expect, it, vi } from 'vitest'

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ checkAuth: vi.fn(), isAuthenticated: false }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ cachedPublicSettings: null }) }))
vi.mock('@/stores/adminSettings', () => ({ useAdminSettingsStore: () => ({}) }))
vi.mock('@/composables/useNavigationLoading', () => ({
  useNavigationLoadingState: () => ({ startNavigation: vi.fn(), endNavigation: vi.fn() })
}))
vi.mock('@/composables/useRoutePrefetch', () => ({ useRoutePrefetch: () => ({ triggerPrefetch: vi.fn() }) }))
vi.mock('@/views/auth/LoginView.vue', () => ({ default: { template: '<div />' } }))
vi.mock('@/views/auth/CodexConnectView.vue', () => ({ default: { template: '<div />' } }))
vi.mock('@/router/title', () => ({ resolveRouteDocumentTitle: () => 'Codex' }))

afterEach(() => {
  window.history.replaceState(null, '', '/')
  sessionStorage.clear()
  vi.restoreAllMocks()
  vi.resetModules()
})

describe('Codex device links', () => {
  it('captures the group marker and strips the code before cold-start login navigation', async () => {
    vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
    window.history.replaceState(null, '', '/codex/connect?local=1&intent=login&groups=1&group=12#ABCD-EFGH-2345')
    const { default: router } = await import('@/router')
    const { deviceIntent } = await import('@/utils/codexDevice')
    expect(window.location.pathname + window.location.search + window.location.hash).toBe('/codex/connect')
    await router.push(window.location.pathname)
    expect(router.currentRoute.value.path).toBe('/login')
    expect(router.currentRoute.value.query).toEqual({ redirect: '/codex/connect' })
    expect(deviceIntent()).toMatchObject({ code: 'ABCD-EFGH-2345', group: 12, local: true })
  })

  it('captures an exact SPA link or a legacy link and rejects incomplete or ambiguous parameters', async () => {
    vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
    const { default: router } = await import('@/router')
    const { deviceIntent } = await import('@/utils/codexDevice')
    for (const [query, expected] of [['?groups=1&group=11', 11], ['', 9], ['?groups=1', null], ['?groups=1&group=8', null],
      ['?groups=1&group=9&group=12', null], ['?groups=1&groups=1&group=12', null], ['?group=12', null]] as const) {
      await router.push('/codex/connect' + query + '#ABCD-EFGH-2345')
      expect(router.currentRoute.value.fullPath).toBe('/codex/connect')
      expect(deviceIntent()?.group ?? null).toBe(expected)
    }
  })
})
