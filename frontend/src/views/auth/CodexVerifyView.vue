<template>
  <AuthLayout>
    <section class="space-y-5" aria-labelledby="mail-title">
      <h1 id="mail-title" class="text-xl font-semibold text-gray-900 dark:text-white">{{ t('codexConnect.mailTitle') }}</h1>
      <p v-if="sent" role="status">{{ t('codexConnect.mailDone') }}</p>
      <template v-else-if="proof">
        <p class="break-all">{{ t('codexConnect.mailConfirm', { email: proof.email }) }}</p>
        <p class="font-mono">{{ proof.userCode }}</p>
        <button class="btn btn-primary" type="button" :disabled="busy" @click="confirm">{{ t('codexConnect.mailAction') }}</button>
      </template>
      <p v-if="failure || !proof && !sent" role="alert">{{ t('codexConnect.mailFallback') }}</p>
    </section>
  </AuthLayout>
</template>

<script setup lang="ts">
import { onUnmounted, ref, shallowRef } from 'vue'
import { useI18n } from 'vue-i18n'
import { AuthLayout } from '@/components/layout'
import { deliverMailCode, takeMailProof } from '@/utils/codexDevice'

const { t } = useI18n()
const proof = shallowRef(takeMailProof())
const sent = ref(false)
const busy = ref(false)
const failure = ref(false)
const controller = new AbortController()
onUnmounted(() => { controller.abort(); proof.value = null })

async function confirm() {
  if (!proof.value || busy.value) return
  busy.value = true
  try {
    sent.value = await deliverMailCode(proof.value, controller.signal)
    if (sent.value) proof.value = null
    failure.value = !sent.value
  } catch {
    failure.value = true
  } finally {
    busy.value = false
  }
}
</script>
