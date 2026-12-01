import type { AccountRow } from '../types'

const failureBadges = new Map([
  ['deactivated_workspace', 'workspace_deactivated'],
  ['workspace_deactivated', 'workspace_deactivated'],
  ['account_deactivated', 'account_deactivated'],
  ['token_expired', 'token_expired'],
  ['access_token_expired', 'token_expired'],
  ['token_invalidated', 'token_invalidated'],
  ['invalid_token', 'token_invalidated'],
  ['invalid_access_token', 'token_invalidated'],
  ['token_revoked', 'token_revoked'],
  ['session_expired', 'session_expired'],
  ['session_invalidated', 'session_expired'],
  ['payment_required', 'payment_required'],
  ['insufficient_quota', 'insufficient_quota'],
])

function parseUpstreamFailure(message: string) {
  const prefix = message.match(/^(?:批量测试|WHAM 用量探针|用量探针)?(?:上游)?返回\s*(\d{3})?[:：]\s*/)
  const body = prefix ? message.slice(prefix[0].length) : message
  const direct = body.match(/^([a-z][a-z0-9_]*)(?:（工作区联动.+）)?$/)
  let code = direct?.[1]
  let status = prefix?.[1]
  let description = direct && body !== code ? body : undefined
  if (body.startsWith('{')) {
    try {
      const payload = JSON.parse(body)
      const error = [payload.error, payload.detail, payload].find((entry) => typeof entry?.code === 'string')
      if (error && /^[a-z][a-z0-9_]*$/.test(error.code)) {
        code = error.code
        const reportedStatus = error.status ?? payload.status
        if (!status && typeof reportedStatus === 'number' && Number.isInteger(reportedStatus) && reportedStatus >= 400 && reportedStatus < 600) {
          status = String(reportedStatus)
        }
        if (typeof error.message === 'string') description = error.message.trim()
      }
    } catch {
      return null
    }
  }
  if (!code) return null
  return { code, badgeKey: failureBadges.get(code), detail: [status && `HTTP ${status}`, code, description].filter(Boolean).join('\n') }
}

export function getAccountFailure(
  account: Pick<AccountRow, 'status' | 'error_message' | 'cooldown_reason' | 'quota_pause_window' | 'oauth_recovery'>,
): { code?: string; badgeKey?: string; detail?: string } | null {
  const status = account.status
  if (status === 'active' || status === 'ready' || status === 'refreshing' || status === 'unsampled') return null
  if (status === 'quota_paused' && account.quota_pause_window) return { code: `rate_limited_${account.quota_pause_window}` }
  if (['rate_limited', 'rate_limited_5h', 'rate_limited_7d', 'usage_limited', 'usage_exhausted'].includes(status)) {
    return { code: account.cooldown_reason || status }
  }
  const message = account.error_message?.trim()
  const parsed = message ? parseUpstreamFailure(message) : null
  const recovery = account.oauth_recovery
  if ((status === 'unauthorized' || status === 'error') &&
    (parsed?.code === 'account_deactivated' || recovery?.cause === 'account_deactivated' || recovery?.code === 'account_deactivated')) {
    return parsed?.code === 'account_deactivated' ? parsed : { code: 'account_deactivated', badgeKey: 'account_deactivated' }
  }
  if (message && !/^(?:上游返回 401:\s*)?Unauthorized$/i.test(message)) {
    return parsed ?? { detail: message }
  }
  if (status === 'unauthorized') return { code: 'authorization_unknown' }
  if (status === 'error') return { code: 'error_unknown' }
  const reason = account.cooldown_reason
  if (reason && reason !== status) return { code: reason }
  return null
}
