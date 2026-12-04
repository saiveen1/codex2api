import { useEffect, useRef, useState } from 'react'
import { Button } from './ui/button'
import { filterMaterial, type Account } from '../lib/oauthGateway'
import { gatewayRequest } from '../lib/oauthGatewayApi'

type Match = { account_id?: number; status: 'not_found' | 'matched' | 'already_enabled' | 'ambiguous' | 'disabled' | 'unsupported'; credential_version?: string; recovery_epoch?: number }
type Result = { key: string; matches?: Record<string, Match>; error?: string }
export type EnrollResult = { enabled: number; queued: number; already_enabled: number; skipped: number; rows: { account_id: number; identifier: string; status: string }[] }

export function OAuthAccountMatches({ source, format, accounts, error, zh, revision, locked, onBusy, onSuccess }: { source: string; format: 'txt' | 'json'; accounts: Account[]; error: string; zh: boolean; revision: number; locked: boolean; onBusy: (busy: boolean) => void; onSuccess: (result: EnrollResult) => void }) {
  const [result, setResult] = useState<Result | null>(null)
  const [refresh, setRefresh] = useState(0)
  const [failed, setFailed] = useState(false)
  const [exportFeedback, setExportFeedback] = useState<{ key: string; state: 'copied' | 'copy_failed' | 'export_failed' } | null>(null)
  const submitting = useRef(false)
  const submission = useRef<AbortController | null>(null)
  useEffect(() => () => submission.current?.abort(), [])
  const ids = [...new Set(accounts.map(a => a.identifier.trim().toLowerCase()))]
  const valid = ids.length > 0 && ids.every(id => id.length <= 254 && (/^[^@\s]+@[^@\s]+$/.test(id) || /^\+[0-9]{7,15}$/.test(id)))
  const query = valid && !error ? JSON.stringify(ids) : ''
  const key = JSON.stringify([query, revision, refresh])
  useEffect(() => {
    setFailed(false)
    if (!query) return
    const abort = new AbortController()
    const timer = setTimeout(() => {
      void gatewayRequest<Record<string, Match>>('/recovery/matches', 'POST', { identifiers: JSON.parse(query) }, abort.signal).then(matches => {
        if (!abort.signal.aborted) setResult({ key, matches })
      }).catch(() => {
        if (!abort.signal.aborted) setResult({ key, error: zh ? '匹配失败，请刷新匹配。' : 'Matching failed. Refresh matches.' })
      })
    }, 250)
    return () => { clearTimeout(timer); abort.abort() }
  }, [key, query, zh])
  const matches = result?.key === key ? result.matches : undefined
  const counts = new Map<string, number>()
  accounts.forEach(a => { const id = a.identifier.trim().toLowerCase(); counts.set(id, (counts.get(id) || 0) + 1) })
  const candidates = accounts.flatMap(a => {
    const id = a.identifier.trim().toLowerCase(), m = matches?.[id]
    return m?.status === 'matched' && counts.get(id) === 1 && Number.isSafeInteger(m.account_id) && (m.account_id ?? 0) > 0 && typeof m.credential_version === 'string' && m.credential_version.length > 0 && Number.isSafeInteger(m.recovery_epoch) && (m.recovery_epoch ?? -1) >= 0
      ? [{ account_id: m.account_id!, credential_version: m.credential_version, recovery_epoch: m.recovery_epoch!, identifier: a.identifier, password: a.password, totp_secret: a.totp_secret }] : []
  })
  const enroll = async () => {
    if (submitting.current || locked || failed || !candidates.length) return
    submitting.current = true; onBusy(true)
    const abort = new AbortController()
    submission.current = abort
    try {
      const value = await gatewayRequest<EnrollResult>('/recovery/enroll', 'POST', { accounts: candidates }, abort.signal)
      if (abort.signal.aborted) return
      if (!value || !['enabled', 'queued', 'already_enabled', 'skipped'].every(k => Number.isSafeInteger(value[k as keyof EnrollResult]) && (value[k as keyof EnrollResult] as number) >= 0) || !Array.isArray(value.rows) || !value.rows.every(row => row && Number.isSafeInteger(row.account_id) && typeof row.identifier === 'string' && typeof row.status === 'string')) throw new Error('Unexpected response')
      // Never remove material on an incomplete or mismatched acceptance receipt.
      if (value.rows.length !== candidates.length || new Set(value.rows.map(row => row.account_id)).size !== candidates.length || value.rows.some(row => !candidates.some(candidate => candidate.account_id === row.account_id && candidate.identifier.trim().toLowerCase() === row.identifier.trim().toLowerCase()))) throw new Error('Unexpected receipt')
      onSuccess(value)
    } catch {
      if (!abort.signal.aborted) setFailed(true)
    } finally { submitting.current = false; if (!abort.signal.aborted) onBusy(false) }
  }
  const labels: Record<string, string> = zh ? { not_found: '未找到', matched: '尚未启用', already_enabled: '已启用', ambiguous: '多个候选，不自动选择', disabled: '账号已禁用', unsupported: '凭据或身份信息不足' } : { not_found: 'Not found', matched: 'Not enrolled', already_enabled: 'Already enrolled', ambiguous: 'Multiple candidates', disabled: 'Account disabled', unsupported: 'Missing credential or identity data' }
  const rows = matches ? Object.entries(matches).filter(([id]) => ids.includes(id)) : []
  const matched = rows.filter(([, m]) => m.status === 'matched' || m.status === 'already_enabled').length
  const enabled = rows.filter(([, m]) => m.status === 'already_enabled').length
  const unmatched = rows.filter(([, m]) => m.status === 'not_found').map(([id]) => id)
  const unmatchedIDs = new Set(unmatched)
  const unmatchedMaterial = () => filterMaterial(source, format, id => unmatchedIDs.has(id))
  const copyUnmatched = async () => {
    if (locked || !unmatched.length) return
    try { await navigator.clipboard.writeText(unmatchedMaterial()); setExportFeedback({ key, state: 'copied' }) }
    catch { setExportFeedback({ key, state: 'copy_failed' }) }
  }
  const exportUnmatched = () => {
    if (locked || !unmatched.length) return
    try {
      const blob = new Blob([unmatchedMaterial()], { type: format === 'json' ? 'application/json;charset=utf-8' : 'text/plain;charset=utf-8' })
      const url = URL.createObjectURL(blob)
      const link = document.createElement('a')
      try { link.href = url; link.download = `oauth-unmatched.${format}`; document.body.appendChild(link); link.click() }
      finally { link.remove(); window.setTimeout(() => URL.revokeObjectURL(url), 1000) }
    } catch { setExportFeedback({ key, state: 'export_failed' }) }
  }
  return <div className="space-y-2 text-sm">
    <p className="text-muted-foreground">{zh ? '正常账号待命；已失效账号立即进入恢复队列。启用不表示材料已经 OAuth 验证成功；保留原代理和分组。' : 'Healthy accounts stand by; invalid accounts enter the recovery queue immediately. Enrollment does not mean the material has passed OAuth verification. Existing proxies and groups are preserved.'}</p>
    {!valid || error ? <p role="status">{error || (zh ? '请填写含有效邮箱或手机号的材料。' : 'Enter material with a valid email address or phone number.')}</p> : !result || result.key !== key ? <p role="status">{zh ? '正在匹配…' : 'Matching…'}</p> : result.error ? <p role="alert">{result.error}</p> : <><p role="status" className="font-medium">{zh ? `匹配到 ${matched} 个可恢复的已有账号，其中 ${enabled} 个已启用 401 自动恢复。` : `Matched ${matched} eligible accounts; ${enabled} already enrolled in 401 recovery.`}</p><details><summary className="cursor-pointer">{zh ? '查看匹配明细' : 'Match details'}</summary><ul className="mt-2 space-y-1">{rows.filter(([, match]) => match.status !== 'not_found').map(([id, match]) => <li className="break-all" key={id}>{id} · {match.account_id ? `#${match.account_id} · ` : ''}{labels[match.status] || match.status}</li>)}</ul></details></>}
    {matches && <section aria-label={zh ? '未匹配账号' : 'Unmatched accounts'} className="space-y-2 rounded-md border border-border p-3">
      <p className="font-medium">{zh ? `未匹配 ${unmatched.length} 个账号` : `${unmatched.length} unmatched accounts`}</p>
      <ul className="max-h-48 space-y-1 overflow-y-auto">{unmatched.map(id => <li className="break-all" key={id}>{id}</li>)}</ul>
      <p className="text-xs text-muted-foreground">{zh ? '仅包含明确未找到的账号，不包含冲突、禁用或身份不足的记录。复制或导出的是完整材料（含密码、TOTP 和原始代理字段），请妥善保管，用于单独导入；不会自动新增账号。' : 'Only accounts explicitly not found are included; conflicts, disabled and unsupported records are excluded. Copy/export contains complete material, including passwords, TOTP and original proxy fields. Keep it private and import separately; no accounts are created automatically.'}</p>
      <div className="flex flex-wrap gap-2"><Button type="button" variant="outline" disabled={locked || !unmatched.length} onClick={() => void copyUnmatched()}>{zh ? '复制未匹配材料' : 'Copy unmatched material'}</Button><Button type="button" variant="outline" disabled={locked || !unmatched.length} onClick={exportUnmatched}>{zh ? '导出未匹配材料' : 'Export unmatched material'} ({format.toUpperCase()})</Button></div>
      {exportFeedback?.key === key && <p role={exportFeedback.state === 'copied' ? 'status' : 'alert'}>{exportFeedback.state === 'copied' ? (zh ? '未匹配材料已复制。' : 'Unmatched material copied.') : exportFeedback.state === 'copy_failed' ? (zh ? '复制失败，请使用导出；材料仍保留。' : 'Copy failed. Export instead; material is retained.') : (zh ? '导出失败，材料仍保留，请重试。' : 'Export failed. Material is retained; try again.')}</p>}
    </section>}
    {failed && <p role="alert">{zh ? '提交失败或结果未知，材料已保留。请刷新匹配并检查恢复列表后再操作，勿自动重发。' : 'Submission failed or its outcome is unknown. Material is retained. Refresh matches and check recovery before acting again; do not resend automatically.'}</p>}
    <div className="flex flex-wrap gap-2"><Button type="button" disabled={locked || failed || !candidates.length} onClick={() => void enroll()}>{zh ? '补材料并启用 401 恢复' : 'Enroll matched accounts in 401 recovery'}</Button><Button type="button" variant="outline" disabled={locked || !query} onClick={() => setRefresh(n => n + 1)}>{zh ? '刷新匹配' : 'Refresh matches'}</Button></div>
  </div>
}
