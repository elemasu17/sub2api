import { describe, expect, it } from 'vitest'
import { localCallback } from '../codexLocalCallback'

describe('local consent callback', () => {
  const query = '?code=' + 'A'.repeat(43) + '&state=' + 'B'.repeat(43)
  const good = 'http://127.0.0.1:49152/codex/callback' + query
  it('accepts the exact loopback callback', () => expect(localCallback(good)).toBe(good))
  it.each([good.replace('127.0.0.1', 'localhost'), good.replace('127.0.0.1', 'example.test'), good.replace('49152','80'),
    good.replace('49152','65536'),good.replace('49152','049152'),good.replace('callback','other'),good + '&other=1',good + '#x'])(
    'rejects an invalid destination', value => expect(localCallback(value)).toBeNull()
  )
})
