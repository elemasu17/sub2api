import { flushPromises, mount, RouterLinkStub } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import CodexConnectView from '../CodexConnectView.vue'
import CodexVerifyView from '../CodexVerifyView.vue'
import { captureDeviceFragment, connectPath, deviceIntent, deviceLinkRevision, verifyPath } from '@/utils/codexDevice'
import { defineComponent, h, nextTick } from 'vue'

const session = vi.hoisted(() => ({ signedIn: true }))
vi.mock('@/stores', () => ({
  useAuthStore: () => ({ user: session.signedIn ? { id: 8, email: 'sample@example.test' } : null, isAuthenticated: session.signedIn, token: 'synthetic-session' }),
  useAppStore: () => ({ cachedPublicSettings: { registration_enabled: true } })
}))
vi.mock('vue-router', () => ({ useRouter: () => ({ replace: vi.fn() }) }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (s: string) => s }) }))
vi.mock('@/components/layout', () => ({ AuthLayout: { template: '<section><slot/></section>' } }))
const code = 'ABCD-EFGH-2345'
const fetchMock = vi.fn()

beforeEach(() => {
  session.signedIn = true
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
      method: 'POST', body: JSON.stringify({ user_code: code, group_id: 9 })
    }))
    expect(deviceIntent()).toBeNull()
    expect(view.text()).toContain('codexConnect.done')
    view.unmount()
  })

  it.each(['login', 'register'])('retains the selection after %s and retries the same group', async form => {
    captureDeviceFragment(connectPath, '#' + code, undefined, '1')
    session.signedIn = false
    const initial = mount(CodexConnectView, { global: { stubs: { RouterLink: RouterLinkStub } } })
    expect(initial.get('input[type="radio"]:checked').attributes('value')).toBe('12')
    expect(initial.findAllComponents(RouterLinkStub).some(link =>
      link.props('to')?.path === '/' + form && link.props('to')?.query.redirect === connectPath
    )).toBe(true)
    await initial.get('input[value="11"]').setValue()
    initial.unmount()
    session.signedIn = true
    const returned = mount(CodexConnectView)
    expect(returned.get('input[type="radio"]:checked').attributes('value')).toBe('11')
    await returned.get('input[maxlength="4"]').setValue('2345')
    fetchMock.mockResolvedValueOnce({ ok: false, status: 403 })
    await returned.get('form').trigger('submit')
    await flushPromises()
    expect(deviceIntent()?.group).toBe(11)
    fetchMock.mockResolvedValueOnce({ ok: true, json: () => ({ code: 0 }) })
    await returned.get('form').trigger('submit')
    await flushPromises()
    expect(fetchMock.mock.calls.map(call => JSON.parse(call[1].body).group_id)).toEqual([11, 11])
    returned.unmount()
  })

  it.each([12, 9])('submits group %i for a current installer', async id => {
    captureDeviceFragment(connectPath, '#' + code, undefined, '1')
    const view = mount(CodexConnectView)
    if (id !== 12) await view.get('input[value="' + id + '"]').setValue()
    await view.get('input[maxlength="4"]').setValue('2345')
    fetchMock.mockResolvedValueOnce({ ok: true, json: () => ({ code: 0 }) })
    await view.get('form').trigger('submit')
    await flushPromises()
    expect(JSON.parse(fetchMock.mock.calls[0][1].body)).toEqual({ user_code: code, group_id: id })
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
