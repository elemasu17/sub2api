/**
 * User Groups API endpoints (non-admin)
 * Handles group-related operations for regular users
 */

import { getWithRetry, isTransientGetError } from './client'
import type { Group } from '@/types'

const GROUPS_CACHE_PREFIX = 'sub2api:available-groups:'
const RATES_CACHE_PREFIX = 'sub2api:user-group-rates:'

function currentUserCacheKey(prefix: string): string | null {
  try {
    const raw = localStorage.getItem('auth_user')
    if (!raw) return null
    const user = JSON.parse(raw) as { id?: unknown; email?: unknown }
    const identity = typeof user.id === 'number' || typeof user.id === 'string'
      ? String(user.id)
      : typeof user.email === 'string' ? user.email : ''
    return identity ? `${prefix}${identity}` : null
  } catch {
    return null
  }
}

function readCached<T>(key: string | null): T | null {
  if (!key) return null
  try {
    const raw = sessionStorage.getItem(key)
    return raw ? JSON.parse(raw) as T : null
  } catch {
    return null
  }
}

function writeCached<T>(key: string | null, value: T): void {
  if (!key) return
  try {
    sessionStorage.setItem(key, JSON.stringify(value))
  } catch {
    // Browser storage may be disabled or full. The in-memory request still succeeds.
  }
}

/**
 * Get available groups that the current user can bind to API keys
 * This returns groups based on user's permissions:
 * - Standard groups: public (non-exclusive) or explicitly allowed
 * - Subscription groups: user has active subscription
 * @returns List of available groups
 */
export async function getAvailable(options?: { signal?: AbortSignal }): Promise<Group[]> {
  const cacheKey = currentUserCacheKey(GROUPS_CACHE_PREFIX)
  try {
    const { data } = await getWithRetry<Group[]>('/groups/available', {
      signal: options?.signal
    }, { signal: options?.signal })
    writeCached(cacheKey, data)
    return data
  } catch (error) {
    const cached = readCached<Group[]>(cacheKey)
    if (cached && isTransientGetError(error)) return cached
    throw error
  }
}

/**
 * Get current user's custom group rate multipliers
 * @returns Map of group_id to custom rate_multiplier
 */
export async function getUserGroupRates(options?: { signal?: AbortSignal }): Promise<Record<number, number>> {
  const cacheKey = currentUserCacheKey(RATES_CACHE_PREFIX)
  try {
    const { data } = await getWithRetry<Record<number, number> | null>('/groups/rates', {
      signal: options?.signal
    }, { signal: options?.signal })
    const rates = data || {}
    writeCached(cacheKey, rates)
    return rates
  } catch (error) {
    const cached = readCached<Record<number, number>>(cacheKey)
    if (cached && isTransientGetError(error)) return cached
    throw error
  }
}

export const userGroupsAPI = {
  getAvailable,
  getUserGroupRates
}

export default userGroupsAPI
