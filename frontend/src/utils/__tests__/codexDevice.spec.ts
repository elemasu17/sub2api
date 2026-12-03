import { webcrypto } from 'node:crypto'
import { BroadcastChannel } from 'node:worker_threads'
import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest'
import {
  bindDeviceAccount, captureDeviceFragment, connectPath, deliverMailCode, deviceIntent,
  receiveMailCode, selectDeviceGroup, takeDeviceForm, takeMailProof, verifyPath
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
  it('selects groups only for the exact new installer marker and resets on a new link', () => {
    for (const marker of [undefined, '12', 'true', ['1', '1']]) {
      captureDeviceFragment(connectPath, '#' + code, 'register', marker)
      expect(deviceIntent()).toMatchObject({ group: 9, groupChoice: false })
      expect(selectDeviceGroup(code, 12)).toBe(false)
    }
    captureDeviceFragment(connectPath, '#' + code, 'login', '1')
    expect(takeDeviceForm(false)).toBe('login')
    expect(deviceIntent()).toMatchObject({ group: 12, groupChoice: true })
    expect(selectDeviceGroup(code, 11)).toBe(true)
    captureDeviceFragment(verifyPath, '#invalid')
    expect(bindDeviceAccount(7)).toBe(true)
    expect(deviceIntent()).toMatchObject({ group: 11, groupChoice: true, account: 7 })
    captureDeviceFragment(connectPath, '#WXYZ-ABCD-5672', 'register', '1')
    expect(selectDeviceGroup(code, 9)).toBe(false)
    expect(deviceIntent()?.group).toBe(12)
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
