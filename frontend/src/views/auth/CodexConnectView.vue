<template>
  <AuthLayout>
    <section class="space-y-5" aria-labelledby="device-title">
      <h1 id="device-title" class="text-xl font-semibold text-gray-900 dark:text-white">{{ t('codexConnect.title') }}</h1>
      <p v-if="approved" role="status">{{ t('codexConnect.done') }}</p>
      <p v-else-if="!code" role="alert">{{ t('codexConnect.invalid') }}</p>
      <template v-else>
        <p>{{ t('codexConnect.terms') }}</p>
        <p class="font-mono text-lg">{{ code.slice(0, 10) }}••••</p>
        <fieldset v-if="groupChoice" class="space-y-2" :disabled="busy">
          <legend class="input-label">{{ t('codexConnect.groupLabel') }}</legend>
          <label v-for="option in deviceGroups" :key="option.id" class="flex items-center gap-2">
            <input type="radio" name="device-group" :value="option.id" :checked="group === option.id" @change="chooseGroup(option.id)" />
            <span>{{ t(option.label) }}</span>
          </label>
        </fieldset>
        <p v-else class="text-sm text-gray-600 dark:text-gray-400">{{ t('codexConnect.legacyGroup') }}</p>
        <form v-if="auth.user && auth.isAuthenticated" class="space-y-4" @submit.prevent="approve">
          <p class="break-all">{{ t('codexConnect.account', { email: auth.user.email }) }}</p>
          <label class="block">
            <span class="input-label">{{ t('codexConnect.confirmCode') }}</span>
            <input v-model="suffix" maxlength="4" required autocomplete="off" autocapitalize="characters"
              spellcheck="false" class="input font-mono uppercase" :disabled="busy" />
          </label>
          <p v-if="error" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ error }}</p>
          <button class="btn btn-primary w-full" type="submit" :disabled="busy || !matches">{{ t('codexConnect.approve') }}</button>
        </form>
        <div v-else class="flex flex-wrap gap-3">
          <RouterLink class="btn btn-primary" :to="{ path: '/login', query: { redirect: connectPath } }">{{ t('auth.signIn') }}</RouterLink>
          <RouterLink v-if="app.cachedPublicSettings?.registration_enabled" class="btn btn-secondary" :to="{ path: '/register', query: { redirect: connectPath } }">{{ t('auth.signUp') }}</RouterLink>
        </div>
        <button class="btn btn-secondary" type="button" :disabled="busy" @click="cancel">{{ t('common.cancel') }}</button>
      </template>
    </section>
  </AuthLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { AuthLayout } from '@/components/layout'
import { useAuthStore, useAppStore } from '@/stores'
import { bindDeviceAccount, clearDeviceIntent, connectPath, deviceGroups, deviceIntent, deviceLinkRevision, selectDeviceGroup } from '@/utils/codexDevice'

const auth = useAuthStore()
const app = useAppStore()
const router = useRouter()
const { t } = useI18n()
const initialIntent = deviceIntent()
const code = ref(initialIntent?.code || '')
const groupChoice = initialIntent?.groupChoice
const group = ref(initialIntent?.group ?? 9)
const suffix = ref('')
const error = ref('')
const busy = ref(false)
const approved = ref(false)
const revision = deviceLinkRevision.value
const controller = new AbortController()
onBeforeUnmount(() => controller.abort())
const matches = computed(() => !!code.value && suffix.value.trim().toUpperCase() === code.value.slice(-4))

watch(() => auth.user?.id, id => {
  suffix.value = ''
  if (id !== undefined && code.value && !bindDeviceAccount(id)) code.value = ''
}, { immediate: true })

function chooseGroup(id: (typeof deviceGroups)[number]['id']) {
  if (selectDeviceGroup(code.value, id)) group.value = id
}

async function approve() {
  const intent = deviceIntent()
  if (!matches.value || !auth.user || busy.value) return
  if (!intent || intent.code !== code.value || intent.account !== auth.user.id ||
      !auth.token || localStorage.getItem('auth_token') !== auth.token) {
    clearDeviceIntent()
    code.value = ''
    return
  }
  busy.value = true
  error.value = ''
  try {
    // Pin the displayed user's token for this decision. A generic refresh retry can switch accounts.
    const response = await fetch('/api/v1/codex-device/approve', {
      method: 'POST', credentials: 'same-origin', redirect: 'error', referrerPolicy: 'no-referrer',
      headers: { Authorization: 'Bearer ' + auth.token, 'Content-Type': 'application/json' },
      body: JSON.stringify({ user_code: intent.code, group_id: group.value }), signal: controller.signal
    })
    if (!response.ok || (await response.json()).code !== 0) {
      error.value = t(response.status === 403 ? 'codexConnect.forbidden' : 'codexConnect.failed')
      return
    }
    // A response to the previous link must not clear a newer pending pairing.
    if (revision !== deviceLinkRevision.value || controller.signal.aborted) return
    clearDeviceIntent()
    approved.value = true
  } catch {
    error.value = t('codexConnect.failed')
  } finally {
    busy.value = false
  }
}

function cancel() {
  clearDeviceIntent()
  void router.replace(auth.isAuthenticated ? '/dashboard' : '/login')
}
</script>
