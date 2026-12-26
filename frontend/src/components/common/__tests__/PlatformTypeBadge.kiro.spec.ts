import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'

import PlatformTypeBadge from '../PlatformTypeBadge.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

describe('PlatformTypeBadge Kiro', () => {
  it('shows the Kiro login method instead of OAuth, and the subscription title', () => {
    const wrapper = mount(PlatformTypeBadge, {
      props: { platform: 'kiro', type: 'oauth', kiroAuthMethod: 'social', planType: 'Kiro PRO' },
    })
    expect(wrapper.text()).toContain('Social')
    expect(wrapper.text()).not.toContain('OAuth')
    expect(wrapper.text()).toContain('Kiro PRO')
  })

  it('maps builder_id / idc / api_key and falls back to OAuth when unknown', async () => {
    const wrapper = mount(PlatformTypeBadge, {
      props: { platform: 'kiro', type: 'oauth', kiroAuthMethod: 'builder_id' },
    })
    expect(wrapper.text()).toContain('Builder ID')
    await wrapper.setProps({ kiroAuthMethod: 'idc' })
    expect(wrapper.text()).toContain('IdC')
    await wrapper.setProps({ kiroAuthMethod: 'api_key' })
    expect(wrapper.text()).toContain('API Key')
    await wrapper.setProps({ kiroAuthMethod: undefined })
    expect(wrapper.text()).toContain('OAuth')
  })
})
