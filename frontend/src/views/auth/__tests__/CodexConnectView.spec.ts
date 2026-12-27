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

  it.each(['login','register'])('requires a click but no typed suffix after local %s', async form => {
    captureDeviceFragment(connectPath, '#' + code, form, '1', '12', '1')
    session.signedIn = false
    const loggedOut = mount(CodexConnectView, { global: { stubs: { RouterLink: RouterLinkStub } } })
    expect(loggedOut.find('form').exists()).toBe(false)
    loggedOut.unmount()
    session.signedIn = true
    const view = mount(CodexConnectView)
    expect(view.find('input').exists()).toBe(false)
    expect(view.text()).toContain('codexConnect.localConfirm')
    expect(fetchMock).not.toHaveBeenCalled()
    fetchMock.mockResolvedValue({ ok: true, json: () => ({ code: 0, data: {redirect_uri:'https://external.invalid'} }) })
    await view.get('form').trigger('submit')
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/codex-local/approve', expect.objectContaining({body:JSON.stringify({user_code:code,group_id:12})}))
    expect(view.text()).toContain('codexConnect.failed')
    expect(deviceIntent()?.local).toBe(true)
    view.unmount()
  })

  it.each(['login', 'register'])('retains the selection after %s and retries the same group', async form => {
    captureDeviceFragment(connectPath, '#' + code, undefined, '1', '11')
    session.signedIn = false
    const initial = mount(CodexConnectView, { global: { stubs: { RouterLink: RouterLinkStub } } })
    expect(initial.get('dd').text()).toBe('codexConnect.stable015')
    expect(initial.find('input[type="radio"]').exists()).toBe(false)
    expect(initial.findAllComponents(RouterLinkStub).some(link =>
      link.props('to')?.path === '/' + form && link.props('to')?.query.redirect === connectPath
    )).toBe(true)
    initial.unmount()
    session.signedIn = true
    const returned = mount(CodexConnectView)
    expect(returned.get('dd').text()).toBe('codexConnect.stable015')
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

  it.each([12, 9, 18])('submits group %i for a current installer', async id => {
    captureDeviceFragment(connectPath, '#' + code, undefined, '1', String(id))
    const view = mount(CodexConnectView)
    expect(view.get('dd').text()).toBe({ 12: 'codexConnect.stable020', 9: 'codexConnect.discount010', 18: 'codexConnect.claudeKiro' }[id])
    expect(view.get('h1').text()).toBe(id === 18 ? 'codexConnect.claudeTitle' : 'codexConnect.title')
    await view.get('input[maxlength="4"]').setValue('2345')
    fetchMock.mockResolvedValueOnce({ ok: true, json: () => ({ code: 0 }) })
    await view.get('form').trigger('submit')
    await flushPromises()
    expect(JSON.parse(fetchMock.mock.calls[0][1].body)).toEqual({ user_code: code, group_id: id })
    view.unmount()
  })

  it('shows a restart message and prevents approval of an incomplete installer link', () => {
    captureDeviceFragment(connectPath, '#' + code, undefined, '1')
    const view = mount(CodexConnectView)
    expect(view.get('[role=alert]').text()).toBe('codexConnect.invalid')
    expect(view.find('form').exists()).toBe(false)
    expect(fetchMock).not.toHaveBeenCalled()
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
