import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import CodexConnectView from '../CodexConnectView.vue'
import CodexVerifyView from '../CodexVerifyView.vue'
import { captureDeviceFragment, connectPath, deviceIntent, deviceLinkRevision, verifyPath } from '@/utils/codexDevice'
import { defineComponent, h, nextTick } from 'vue'

vi.mock('@/stores', () => ({
  useAuthStore: () => ({ user: { id: 8, email: 'sample@example.test' }, isAuthenticated: true, token: 'synthetic-session' }),
  useAppStore: () => ({ cachedPublicSettings: {} })
}))
vi.mock('vue-router', () => ({ useRouter: () => ({ replace: vi.fn() }) }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (s: string) => s }) }))
vi.mock('@/components/layout', () => ({ AuthLayout: { template: '<section><slot/></section>' } }))
const code = 'ABCD-EFGH-2345'
const fetchMock = vi.fn()

beforeEach(() => {
  sessionStorage.clear()
  localStorage.setItem('auth_token', 'synthetic-session')
  vi.stubGlobal('fetch', fetchMock.mockReset())
  captureDeviceFragment(connectPath, '#' + code)
})
afterEach(() => { vi.unstubAllGlobals(); localStorage.clear() })

describe('browser device confirmation', () => {
  it('only approves the displayed session after typing the terminal suffix and submitting', async () => {
    const view = mount(CodexConnectView)
    expect(view.text()).not.toContain(code.slice(-4))
    expect(fetchMock).not.toHaveBeenCalled()
    await view.find('input').setValue('AAAA')
    await view.find('form').trigger('submit')
    expect(fetchMock).not.toHaveBeenCalled()
    await view.find('input').setValue('2345')
    fetchMock.mockResolvedValue({ ok: true, json: () => ({ code: 0 }) })
    await view.find('form').trigger('submit')
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/codex-device/approve', expect.objectContaining({
      method: 'POST', body: JSON.stringify({ user_code: code })
    }))
    expect(deviceIntent()).toBeNull()
    expect(view.text()).toContain('codexConnect.done')
    view.unmount()
  })

  it('requires a new intent after the active account changes in another tab', async () => {
    const view = mount(CodexConnectView)
    await view.find('input').setValue('2345')
    localStorage.setItem('auth_token', 'other-session')
    await view.find('form').trigger('submit')
    expect(fetchMock).not.toHaveBeenCalled()
    expect(deviceIntent()).toBeNull()
    view.unmount()
  })

  it('opens fresh consent in the same tab even if the previous approval is still in flight', async () => {
    const newer = 'WXYZ-ABCD-5672'
    const view = mount(defineComponent({
      setup: () => () => h(CodexConnectView, { key: deviceLinkRevision.value })
    }), { global: { stubs: { RouterLink: true } } })
    let finish!: (response: unknown) => void
    fetchMock.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    await view.get('input').setValue('2345')
    await view.get('form').trigger('submit')
    captureDeviceFragment(connectPath, '#' + newer)
    await nextTick()
    finish({ ok: true, json: async () => ({ code: 0 }) })
    await flushPromises()
    expect(deviceIntent()?.code).toBe(newer)
    expect(view.get('button[type=submit]').attributes('disabled')).toBeDefined()
    expect(view.text()).not.toContain('codexConnect.done')
    view.unmount()
  })

  it('renders a mail link without exposing or forwarding the email code on page load', () => {
    const channel = vi.fn()
    vi.stubGlobal('BroadcastChannel', channel)
    captureDeviceFragment(verifyPath, '#user_code=' + code + '&email=test%40example.test&verify_code=678901&binding=' + 'a'.repeat(64))
    const view = mount(CodexVerifyView)
    expect(view.text()).not.toContain('678901')
    expect(view.find('button').exists()).toBe(true)
    expect(channel).not.toHaveBeenCalled()
    expect(fetchMock).not.toHaveBeenCalled()
    view.unmount()
  })
})
