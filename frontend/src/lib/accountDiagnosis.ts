import type { AccountRow } from '../types'

export function getAccountFailure(account: Pick<AccountRow, 'status' | 'error_message' | 'cooldown_reason' | 'quota_pause_window'>) {
  const status = account.status
  if (status === 'active' || status === 'ready' || status === 'refreshing' || status === 'unsampled') return null
  if (status === 'quota_paused' && account.quota_pause_window) return { code: `rate_limited_${account.quota_pause_window}` }
  if (['rate_limited', 'rate_limited_5h', 'rate_limited_7d', 'usage_limited', 'usage_exhausted'].includes(status)) {
    return { code: account.cooldown_reason || status }
  }
  const message = account.error_message?.trim()
  const upstream = message?.match(/^上游返回 (\d{3}): ([a-z][a-z0-9_]+)$/)
  if (upstream) return { code: upstream[2], detail: `HTTP ${upstream[1]} · ${upstream[2]}` }
  if (message && !/^上游返回 401:\s*Unauthorized$/i.test(message)) return { detail: message }
  if (status === 'unauthorized') return { code: 'authorization_unknown' }
  if (status === 'error') return { code: 'error_unknown' }
  const reason = account.cooldown_reason
  if (reason && reason !== status) return { code: reason }
  return null
}
