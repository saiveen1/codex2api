import { useTranslation } from 'react-i18next'
import type { AccountRow } from '../types'
import { getAccountFailure } from '../lib/accountDiagnosis'
import { formatBeijingTime } from '../utils/time'

export default function AccountDiagnosis({ account, compact = false }: { account: AccountRow; compact?: boolean }) {
  const { t } = useTranslation()
  // The status badge already exposes failures in compact rows/cards.
  const failure = compact && account.enabled !== false && (account.status === 'error' || account.status === 'unauthorized')
    ? null : getAccountFailure(account)
  const recovery = account.oauth_recovery
  const reason = (code: string) => t(`accounts.diagnosis.reason.${code}`, { defaultValue: code })
  const failureText = failure && (failure.code
    ? t(`accounts.diagnosis.reason.${failure.code}`, {
      defaultValue: failure.badgeKey ? t(`accounts.diagnosis.badge.${failure.badgeKey}`) : failure.code,
    })
    : failure.detail)
  const recoveryCode = recovery?.cause || recovery?.code
  const recoveryText = recovery && [
    recoveryCode && reason(recoveryCode),
    t(`accounts.diagnosis.recovery.${recovery.outcome || recovery.state}`, { defaultValue: recovery.state }),
  ].filter(Boolean).join(' · ')
  const recoveryDetail = recovery && [
    recovery.http_status && `HTTP ${recovery.http_status}`,
    recovery.cause,
    recovery.code !== recovery.cause && recovery.code,
    recovery.outcome_at && formatBeijingTime(recovery.outcome_at),
  ].filter(Boolean).join(' · ')
  if (!failureText && !recoveryText) return null
  const lineClass = compact ? 'truncate text-[11px]' : 'break-words text-xs leading-snug'
  return (
    <div className={`min-w-0 space-y-0.5 ${compact ? 'max-w-[240px]' : ''}`}>
      {failureText && <div className={lineClass} title={failure?.detail || failureText}>
        <span className="font-medium text-foreground">{failureText}</span>
        {!compact && failure?.detail && failure.detail !== failureText && <span className="block whitespace-pre-wrap text-muted-foreground">{failure.detail}</span>}
      </div>}
      {recoveryText && <div className={`${lineClass} text-muted-foreground`} title={[recoveryText, recoveryDetail].filter(Boolean).join('\n')}>
        {t('accounts.diagnosis.oauth')}: {recoveryText}
        {!compact && recoveryDetail && <span className="block">{recoveryDetail}</span>}
      </div>}
    </div>
  )
}
