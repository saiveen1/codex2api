import { useEffect, useState } from 'react'
import { gatewayRequest } from '../lib/oauthGatewayApi'

type Match = { account_id?: number; status: 'not_found' | 'matched' | 'already_enabled' | 'ambiguous' | 'disabled' | 'unsupported' }
type Result = { query: string; matches?: Record<string, Match>; error?: string }

export function OAuthAccountMatches({ identifiers, error, zh }: { identifiers: string[]; error: string; zh: boolean }) {
  const [result, setResult] = useState<Result | null>(null)
  const ids = [...new Set(identifiers.map(id => id.trim().toLowerCase()))]
  const valid = ids.length > 0 && ids.every(id => id.length <= 254 && (/^[^@\s]+@[^@\s]+$/.test(id) || /^\+[0-9]{7,15}$/.test(id)))
  const query = valid && !error ? JSON.stringify(ids) : ''
  useEffect(() => {
    if (!query) return
    const abort = new AbortController()
    const timer = setTimeout(() => {
      void gatewayRequest<Record<string, Match>>('/recovery/matches', 'POST', { identifiers: JSON.parse(query) }, abort.signal).then(matches => {
        if (!abort.signal.aborted) setResult({ query, matches })
      }).catch((e: unknown) => {
        if (!abort.signal.aborted) setResult({ query, error: e instanceof Error ? e.message : 'Request failed' })
      })
    }, 250)
    return () => { clearTimeout(timer); abort.abort() }
  }, [query])
  if (error || !valid) return <p role="status">{error || (zh ? '请填写含有效邮箱或手机号的材料。' : 'Enter material with a valid email address or phone number.')}</p>
  if (!result || result.query !== query) return <p role="status">{zh ? '正在匹配…' : 'Matching…'}</p>
  if (!result.matches) return <p role="alert">{result.error}</p>
  const labels = zh ? { not_found: '未找到', matched: '尚未启用', already_enabled: '已启用', ambiguous: '多个候选，不自动选择', disabled: '账号已禁用', unsupported: '凭据或身份信息不足' } : { not_found: 'Not found', matched: 'Not enrolled', already_enabled: 'Already enrolled', ambiguous: 'Multiple candidates', disabled: 'Account disabled', unsupported: 'Missing credential or identity data' }
  const rows = Object.entries(result.matches)
  const matched = rows.filter(([, m]) => m.status === 'matched' || m.status === 'already_enabled').length
  const enabled = rows.filter(([, m]) => m.status === 'already_enabled').length
  return <div className="space-y-2 text-sm"><p role="status" className="font-medium">{zh ? `匹配到 ${matched} 个可恢复的已有账号，其中 ${enabled} 个已启用 401 自动恢复。` : `Matched ${matched} eligible accounts; ${enabled} already enrolled in 401 recovery.`}</p><details><summary className="cursor-pointer">{zh ? '查看匹配明细' : 'Match details'}</summary><ul className="mt-2 space-y-1">{rows.map(([id, match]) => <li className="break-all" key={id}>{id} · {match.account_id ? `#${match.account_id} · ` : ''}{labels[match.status]}</li>)}</ul></details></div>
}
