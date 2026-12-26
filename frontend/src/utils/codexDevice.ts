import { ref } from 'vue'

export const connectPath = '/codex/connect'
export const verifyPath = '/codex/verify'
export const deviceLinkRevision = ref(0)
const codePattern = /^[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}$/
const bindingPattern = /^[a-f0-9]{64}$/
const storageKey = 'codex.device.intent.v1'
const ttl = 15 * 60 * 1000

export const deviceGroupLabels = {
  12: 'codexConnect.stable020', 11: 'codexConnect.stable015', 9: 'codexConnect.discount010', 18: 'codexConnect.claudeKiro'
} as const
type GroupID = keyof typeof deviceGroupLabels
type Intent = { code: string; expires: number; account?: number; group: GroupID; local?: true }
type MailProof = { email: string; userCode: string; otp: string; binding: string }
let mailProof: MailProof | null = null
let formIntent: 'login' | 'register' | null = null

export function clearDeviceIntent() {
  sessionStorage.removeItem(storageKey)
}

export function deviceIntent(): Intent | null {
  try {
    const value = JSON.parse(sessionStorage.getItem(storageKey) || 'null')
    if (value && codePattern.test(value.code) && Number.isSafeInteger(value.expires) && value.expires > Date.now()) {
      const group = value.group === undefined ? 9 : value.group
      if (group === 9 || group === 11 || group === 12 || group === 18) {
        return { code: value.code, expires: value.expires, account: value.account, group, ...(value.local === true ? { local: true as const } : {}) }
      }
    }
  } catch { /* Invalid or unavailable tab state. */ }
  clearDeviceIntent()
  return null
}

export function bindDeviceAccount(account: number) {
  const intent = deviceIntent()
  if (!intent) return false
  if (intent.account !== undefined && intent.account !== account) {
    clearDeviceIntent()
    return false
  }
  sessionStorage.setItem(storageKey, JSON.stringify({ ...intent, account }))
  return true
}

function installerGroup(marker: unknown, group: unknown): GroupID | undefined {
  if (marker === undefined && group === undefined) return 9
  if (marker === '1' && (group === '9' || group === '11' || group === '12' || group === '18')) return Number(group) as GroupID
}

export function captureDeviceFragment(path: string, hash: string, form?: unknown, groups?: unknown, selected?: unknown, local?: unknown) {
  deviceLinkRevision.value++
  formIntent = null
  if (path === connectPath) {
    const code = hash.slice(1)
    clearDeviceIntent()
    const group = installerGroup(groups, selected)
    if (local !== undefined && (local !== '1' || groups !== '1')) return
    if (group !== undefined && codePattern.test(code)) {
      sessionStorage.setItem(storageKey, JSON.stringify({ code, expires: Date.now() + ttl, group, ...(local === '1' ? { local: true } : {}) }))
      if (form === 'login' || form === 'register') formIntent = form
    }
  } else if (path === verifyPath) {
    mailProof = null
    if (hash.length > 1200) return
    const params = new URLSearchParams(hash.slice(1))
    if ([...params].length !== 4) return
    const email = params.get('email') || ''
    const userCode = params.get('user_code') || ''
    const otp = params.get('verify_code') || ''
    const binding = params.get('binding') || ''
    if (email.length <= 254 && /^[^\s@]+@[^\s@]+$/.test(email) && codePattern.test(userCode) &&
        /^\d{6}$/.test(otp) && bindingPattern.test(binding)) mailProof = { email, userCode, otp, binding }
  }
}

export function takeDeviceForm(isAuthenticated: boolean) {
  const selected = formIntent
  formIntent = null
  return isAuthenticated ? null : selected
}

export function takeMailProof() {
  const proof = mailProof
  mailProof = null
  return proof
}

function hex(bytes: ArrayBuffer) {
  return Array.from(new Uint8Array(bytes), n => n.toString(16).padStart(2, '0')).join('')
}

async function digest(nonce: string) {
  return hex(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(nonce)))
}

// The register tab keeps the nonce in memory. A link alone cannot create its receiver.
export async function receiveMailCode(email: string, userCode: string, fill: (otp: string) => void) {
  if (!globalThis.crypto?.subtle || typeof BroadcastChannel === 'undefined') return null
  const nonce = hex(crypto.getRandomValues(new Uint8Array(32)).buffer)
  const binding = await digest(nonce)
  const channel = new BroadcastChannel('codex-register:' + binding)
  channel.onmessage = ({ data }) => {
    if (!data || data.email !== email || data.userCode !== userCode || deviceIntent()?.code !== userCode) return
    if (data.type === 'challenge') channel.postMessage({ type: 'proof', nonce })
    if (data.type === 'fill' && /^\d{6}$/.test(data.otp)) {
      fill(data.otp)
      channel.postMessage({ type: 'received' })
    }
  }
  return { binding, close: () => channel.close() }
}

export async function deliverMailCode(proof: MailProof, signal: AbortSignal): Promise<boolean> {
  if (signal.aborted || !globalThis.crypto?.subtle || typeof BroadcastChannel === 'undefined') return false
  const channel = new BroadcastChannel('codex-register:' + proof.binding)
  return new Promise(resolve => {
    let sent = false
    let closed = false
    function finish(ok: boolean) {
      closed = true
      clearTimeout(timer)
      signal.removeEventListener('abort', abort)
      channel.close()
      resolve(ok)
    }
    const abort = () => finish(false)
    const timer = setTimeout(abort, 2500)
    signal.addEventListener('abort', abort, { once: true })
    channel.onmessage = async ({ data }) => {
      if (data?.type === 'received' && sent) return finish(true)
      if (sent || data?.type !== 'proof' || !bindingPattern.test(data.nonce)) return
      if (await digest(data.nonce) !== proof.binding || closed || sent) return
      sent = true
      channel.postMessage({ type: 'fill', userCode: proof.userCode, email: proof.email, otp: proof.otp })
    }
    channel.postMessage({ type: 'challenge', userCode: proof.userCode, email: proof.email })
  })
}
