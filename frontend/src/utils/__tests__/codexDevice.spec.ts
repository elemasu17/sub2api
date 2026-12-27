import { webcrypto } from 'node:crypto'
import { BroadcastChannel } from 'node:worker_threads'
import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest'
import {
  bindDeviceAccount, captureDeviceFragment, connectPath, deliverMailCode, deviceIntent,
  receiveMailCode, takeDeviceForm, takeMailProof, verifyPath
} from '../codexDevice'

const code = 'ABCD-EFGH-2345'
const email = 'example@example.test'
const otp = '123456'

beforeEach(() => {
  sessionStorage.clear()
  vi.stubGlobal('crypto', webcrypto)
  vi.stubGlobal('BroadcastChannel', BroadcastChannel)
  captureDeviceFragment(connectPath, '#' + code)
})

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

describe('device registration exchange', () => {
  it('requires a single allowed installer group and keeps it across email verification', () => {
    expect(deviceIntent()?.group).toBe(9)
    for (const [marker, group] of [['1', undefined], ['1', ['11', '12']], ['1', '012'], [undefined, '12'], [['1', '1'], '12']]) {
      captureDeviceFragment(connectPath, '#' + code, 'register', marker, group)
      expect(deviceIntent()).toBeNull()
      expect(takeDeviceForm(false)).toBeNull()
    }
    captureDeviceFragment(connectPath, '#' + code, 'login', '1', '11')
    expect(takeDeviceForm(false)).toBe('login')
    captureDeviceFragment(verifyPath, '#invalid')
    expect(bindDeviceAccount(7)).toBe(true)
    expect(deviceIntent()).toMatchObject({ group: 11, account: 7 })
    captureDeviceFragment(connectPath, '#WXYZ-ABCD-5672', 'register', '1', '12')
    expect(deviceIntent()?.group).toBe(12)
    captureDeviceFragment(connectPath, '#WXYZ-ABCD-5672', 'register', '1', '18')
    expect(deviceIntent()?.group).toBe(18)
    captureDeviceFragment(connectPath, '#WXYZ-ABCD-5672', 'register', '1', '13')
    expect(deviceIntent()).toBeNull()
  })
  it('opens the chosen form once for a signed-out device holder', () => {
    for (const form of ['login', 'register']) {
      captureDeviceFragment(connectPath, '#' + code, form)
      expect(takeDeviceForm(false)).toBe(form)
      expect(takeDeviceForm(false)).toBeNull()
      captureDeviceFragment(connectPath, '#' + code, form)
      expect(takeDeviceForm(true)).toBeNull()
    }
    captureDeviceFragment(connectPath, '#invalid', 'register')
    expect(takeDeviceForm(false)).toBeNull()
    captureDeviceFragment(connectPath, '#' + code, 'https://example.test')
    expect(takeDeviceForm(false)).toBeNull()
  })
  it('expires after 15 minutes and invalidates a prior account binding', () => {
    vi.useFakeTimers()
    expect(bindDeviceAccount(7)).toBe(true)
    expect(bindDeviceAccount(8)).toBe(false)
    expect(deviceIntent()).toBeNull()
    captureDeviceFragment(connectPath, '#' + code)
    vi.advanceTimersByTime(14 * 60_000)
    expect(deviceIntent()?.code).toBe(code)
    vi.advanceTimersByTime(60_000)
    expect(deviceIntent()).toBeNull()
  })

  it('rejects malformed links and drops any older code', () => {
    captureDeviceFragment(connectPath, '#bad')
    expect(deviceIntent()).toBeNull()
    captureDeviceFragment(verifyPath, '#email=test&verify_code=123456')
    expect(takeMailProof()).toBeNull()
  })

  it('keeps the mail code out of storage and transfers only after a click to a matching recipient', async () => {
    const fill = vi.fn()
    const receiver = await receiveMailCode(email, code, fill)
    expect(receiver).toBeTruthy()
    try {
      const params = new URLSearchParams({ email, user_code: code, verify_code: otp, binding: receiver!.binding })
      captureDeviceFragment(verifyPath, '#' + params)
      const proof = takeMailProof()!
      expect(takeMailProof()).toBeNull()
      expect(fill).not.toHaveBeenCalled()
      expect(JSON.stringify(sessionStorage)).not.toContain(otp)
      const delivered = await deliverMailCode(proof, new AbortController().signal)
      expect(delivered).toBe(true)
      expect(fill).toHaveBeenCalledWith(otp)
    } finally {
      receiver?.close()
    }
  })

  it.each(['email', 'userCode', 'binding'])('does not deliver a link for another %s', async field => {
    const fill = vi.fn()
    const receiver = await receiveMailCode(email, code, fill)
    try {
      const proof = { email, userCode: code, otp, binding: receiver!.binding, [field]: field === 'binding' ? 'a'.repeat(64) : 'other' }
      const abort = new AbortController()
      const delivery = deliverMailCode(proof, abort.signal)
      setTimeout(() => abort.abort(), 40)
      expect(await delivery).toBe(false)
      expect(fill).not.toHaveBeenCalled()
    } finally {
      receiver?.close()
    }
  })
})
