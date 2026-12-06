import { createContext, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { AdminAPIError, api } from '../api'
import { isReadablePromptArchive, readArchivedErrorFields, type DiagnosticRecord, type PromptArchiveState, type ReadablePromptArchive } from '../lib/diagnosticContext'
import { Button } from '@/components/ui/button'
import { DiagnosticSimpleClientInput } from './DiagnosticSimpleClientInput'

const archiveNotices: Record<Exclude<PromptArchiveState['status'], 'recorded' | 'failure_only'>, string> = {
  invalid_capture_id: '失败请求诊断未提供有效的采集 ID。',
  diagnostics_off: '该请求未归档：独立的失败请求诊断开关未开启；这不表示提示词检查已关闭。',
  legacy: '历史记录未提供归档状态；无法判断是否归档。',
  invalid_record_id: '诊断标记为已归档，但没有有效的归档记录 ID。',
  inspection_off: '该请求未归档：提示词检查未开启。',
  scope_limited: '该请求未归档：不在允许归档的检查范围内。',
  key_excluded: '该请求未归档：此 Key 已排除归档。',
  write_failed: '归档写入失败；原始请求正文不可用。',
  body_unavailable: '归档时未能取得请求体；原始请求正文不可用。',
  not_reached: '请求未到达归档步骤。',
  unavailable: '归档状态不可用；无法判断是否归档。',
}

export const DiagnosticArchiveLifetime = createContext<AbortSignal | undefined>(undefined)

const partLabels = { input: '客户端原始请求正文', submitted: '上游实发原文', error_raw: '错误原文' }
const failureOnlyNotFound = '没有可用的失败请求归档 (404)。请求可能仍在处理、最终成功后已丢弃，或归档已过期、被排除或不可用；无法确定具体原因。'
type SecondaryPart = 'submitted' | 'error_raw'
type ArchiveLoad =
  | { state: 'loading' }
  | { state: 'loaded'; text: string; encoding: 'utf-8' | 'base64' }
  | { state: 'error'; message: string }

async function copyArchiveText(raw: string) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(raw)
    return
  }
  // Pass the payload directly; a textarea can normalize original line endings.
  let handled = false
  const onCopy = (event: ClipboardEvent) => {
    if (!event.clipboardData) return
    event.clipboardData.setData('text/plain', raw)
    event.preventDefault()
    handled = true
  }
  document.addEventListener('copy', onCopy)
  try {
    if (!document.execCommand('copy') || !handled) throw new Error('copy failed')
  } finally {
    document.removeEventListener('copy', onCopy)
  }
}

function ErrorBody({ text, label, detailed }: { text: string; label: string; detailed: boolean }) {
  const fields = useMemo(() => readArchivedErrorFields(text), [text])
  const original = <div role="region" aria-label={`${label}内容`} tabIndex={0} className="max-h-64 overflow-auto whitespace-pre-wrap rounded-md border p-2.5 font-geist-mono text-xs [overflow-wrap:anywhere]">{text}</div>
  if (!fields) {
    if (detailed || text.length <= 600) return original
    return <p className="whitespace-pre-wrap text-sm [overflow-wrap:anywhere]">{text.slice(0, 600)}… <span className="text-muted-foreground">（错误预览，详细版可看全文）</span></p>
  }
  return <>
    <p aria-label="错误消息" className="max-h-48 overflow-auto whitespace-pre-wrap text-sm font-medium [overflow-wrap:anywhere]">{fields.message}</p>
    <dl className="flex flex-wrap gap-x-5 gap-y-1 text-xs [overflow-wrap:anywhere]">
      {fields.param && <div><dt className="inline text-muted-foreground">出错参数：</dt><dd className="inline font-geist-mono">{fields.param}</dd></div>}
      {fields.code && <div><dt className="inline text-muted-foreground">错误码：</dt><dd className="inline font-geist-mono">{fields.code}</dd></div>}
    </dl>
    {detailed && <details><summary className="cursor-pointer text-xs">查看完整错误帧</summary>{original}</details>}
  </>
}

function ArchivedText({ recordId, part, digest, label = partLabels[part], detailed = true }: { recordId: number | string; label?: string; detailed?: boolean } & (
  { part: 'input'; digest?: never } | { part: SecondaryPart; digest: string }
)) {
  const [result, setResult] = useState<ArchiveLoad>({ state: 'loading' })
  const [copyResult, setCopyResult] = useState('')
  const lifetime = useContext(DiagnosticArchiveLifetime)
  useEffect(() => {
    const controller = new AbortController()
    const { signal } = controller
    const abort = () => controller.abort()
    if (lifetime?.aborted) return
    lifetime?.addEventListener('abort', abort, { once: true })
    void api.getPromptRequestDiagnosticInput(recordId, signal, part === 'input' ? undefined : { part, digest }).then(input => {
      if (signal.aborted) return
      setResult(typeof input?.text === 'string' && input.truncated === false && (input.encoding === 'utf-8' || input.encoding === 'base64')
        ? { state: 'loaded', text: input.text, encoding: input.encoding }
        : { state: 'error', message: `归档接口未返回完整的${label}。` })
    }, error => {
      if (signal.aborted) return
      const status = error instanceof AdminAPIError ? error.status : undefined
      const message = status === 404 ? (typeof recordId === 'string' ? failureOnlyNotFound : `归档中未找到${label} (404)。`)
        : status === 401 ? '需要管理员身份验证 (401) 才能读取归档。'
          : status === 403 ? '没有读取此归档的权限 (403)。'
            : `无法读取归档中的${label}。`
      setResult({ state: 'error', message })
    })
    return () => { lifetime?.removeEventListener('abort', abort); abort() }
  }, [recordId, part, digest, label, lifetime])

  if (result.state === 'loading') return <p role="status" className="text-xs text-muted-foreground">正在读取{label}…</p>
  if (result.state === 'error') return <p role="status" className="text-xs text-muted-foreground">{result.message}</p>
  const binary = result.encoding === 'base64'
  if (!detailed && part === 'input') return <DiagnosticSimpleClientInput text={result.text} encoding={result.encoding} />
  if (!detailed && binary) return <p className="text-sm">错误体是二进制数据，详细版可查看和复制完整字节。</p>
  return <>
    {binary && <p className="text-xs text-muted-foreground">原始字节以可还原的 Base64 显示和复制。</p>}
    {result.text === '' ? <p className="text-xs text-muted-foreground">归档正文为空。</p> : part === 'error_raw' && !binary ? <ErrorBody text={result.text} label={label} detailed={detailed} /> : (
      <div role="region" aria-label={`${label}内容`} tabIndex={0} className="max-h-48 overflow-auto whitespace-break-spaces rounded-md border border-border bg-muted/25 p-2.5 font-geist-mono text-xs leading-relaxed [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-ring">{result.text}</div>
    )}
    {detailed && <div className="flex flex-wrap items-center gap-2">
      <Button type="button" variant="outline" size="xs" onClick={() => {
        void copyArchiveText(result.text).then(() => setCopyResult('已复制。'), () => setCopyResult('无法复制，请手动选中正文。'))
      }}>复制{label}{binary ? ' (Base64)' : ''}</Button>
      {copyResult && <span role="status" className="text-xs text-muted-foreground">{copyResult}</span>}
    </div>}
  </>
}

export function DiagnosticArchiveInput({ archive, detailed }: { archive: PromptArchiveState; detailed: boolean }) {
  const heading = detailed ? partLabels.input : '客户端传入'
  return (
    <section aria-label={heading} className="min-w-0 space-y-1.5 text-left">
      <h3 className="text-sm font-semibold">{heading}</h3>
      {isReadablePromptArchive(archive)
        ? <ArchivedText key={`${archive.status}:${archive.recordId}`} recordId={archive.recordId} part="input" detailed={detailed} />
        : <p className="text-xs text-muted-foreground">{archiveNotices[archive.status]}</p>}
    </section>
  )
}

export function DiagnosticArchiveExport({ archive, event, usageId }: {
  archive: ReadablePromptArchive; event: DiagnosticRecord; usageId: number
}) {
  const [state, setState] = useState<'idle' | 'loading' | 'failed' | 'not_found'>('idle')
  const active = useRef<AbortController | null>(null)
  const lifetime = useContext(DiagnosticArchiveLifetime)
  useEffect(() => () => active.current?.abort(), [])
  async function download() {
    if (active.current || lifetime?.aborted) return
    const controller = new AbortController()
    active.current = controller
    const abort = () => controller.abort()
    lifetime?.addEventListener('abort', abort, { once: true })
    setState('loading')
    try {
      const get = (part?: SecondaryPart, digest?: string, missingStatus?: string) => !part || digest
        ? api.getPromptRequestDiagnosticInput(archive.recordId, controller.signal, part && digest ? { part, digest } : undefined)
        : Promise.resolve({ status: missingStatus || 'not_observed' })
      const [ingress, submitted, error_raw] = await Promise.all([get(), get('submitted', archive.submittedDigest, archive.submittedStatus), get('error_raw', archive.errorDigest, archive.errorStatus)])
      if (controller.signal.aborted) return
      const blob = new Blob([JSON.stringify({ usage_id: usageId, archive_id: archive.recordId, event, ingress, submitted, error_raw }, null, 2)], { type: 'application/json' })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a'); a.href = url; a.download = `request-${archive.recordId}-usage-${usageId}.json`
      a.click(); setTimeout(() => URL.revokeObjectURL(url), 1000)
      setState('idle')
    } catch (error) { if (!controller.signal.aborted) setState(archive.status === 'failure_only' && error instanceof AdminAPIError && error.status === 404 ? 'not_found' : 'failed') }
    finally { lifetime?.removeEventListener('abort', abort); active.current = null }
  }
  return <div className="flex items-center gap-2"><Button type="button" size="xs" variant="outline" disabled={state === 'loading'} onClick={() => void download()}>{state === 'loading' ? '正在读取归档…' : '导出本次诊断（含原文）'}</Button>{state === 'failed' && <span role="alert" className="text-xs">读取失败，未导出文件。</span>}{state === 'not_found' && <span role="alert" className="text-xs">{failureOnlyNotFound} 未导出文件。</span>}</div>
}

function archivePartNotice(status?: string): string {
  switch (status) {
    case 'transport_prefix': return '握手传输层只提供了以下字节，不能确认是完整响应。'
    case 'partial': return '传输层只取得部分响应，未确认完整原文。'
    case 'write_failed': return '归档数据库写入失败。'
    case 'read_failed': case 'read_error': return '读取正文时中断。'
    case 'memory_exhausted': return '进程内存预算不足，未取得完整正文。'
    case 'no_longer_visible': return '归档已过期或已被隐藏。'
    case 'recording_stopped': return '请求执行期间已停止完整归档。'
    case 'body_unavailable': return '此传输未提供可读取的正文。'
    default: return ''
  }
}

export function DiagnosticArchiveError({ archive, source, detailed }: { archive: PromptArchiveState; source?: string; detailed: boolean }) {
  const label = source === 'upstream_http' || source === 'upstream_stream' || source === 'upstream_handshake' ? '上游错误原文'
    : source === 'downstream_response' || source === 'websocket_gateway' ? '网关错误原文' : partLabels.error_raw
  return <div className="space-y-1.5">
    <h3 className="text-sm font-semibold">{label}</h3>
    {isReadablePromptArchive(archive) && archivePartNotice(archive.errorStatus) && <p className="text-xs text-muted-foreground">{archivePartNotice(archive.errorStatus)}</p>}
    {isReadablePromptArchive(archive) && archive.errorDigest
      ? <ArchivedText key={`${archive.recordId}:${archive.errorDigest}:${label}`} recordId={archive.recordId} part="error_raw" digest={archive.errorDigest} label={label} detailed={detailed} />
      : <p className="text-xs text-muted-foreground">没有此失败记录可读取的{label}。{!isReadablePromptArchive(archive) && archiveNotices[archive.status]}</p>}
  </div>
}

function SubmittedDisclosure({ recordId, digest, requestEncoding }: { recordId: number | string; digest: string; requestEncoding?: string }) {
  const [expanded, setExpanded] = useState(false)
  return (
    <details className="min-w-0" onToggle={event => setExpanded(event.currentTarget.open)}>
      <summary className="cursor-pointer text-xs font-medium">{partLabels.submitted}</summary>
      {expanded && <div className="mt-2 space-y-1.5">
        {requestEncoding && <p className="text-xs text-muted-foreground">请求传输编码：<code>{requestEncoding}</code></p>}
        <ArchivedText recordId={recordId} part="submitted" digest={digest} />
      </div>}
    </details>
  )
}

export function DiagnosticArchiveSubmitted({ archive, requestEncoding }: { archive: PromptArchiveState; requestEncoding?: string }) {
  if (!isReadablePromptArchive(archive) || !archive.submittedDigest) {
    return <p className="text-xs text-muted-foreground">{(isReadablePromptArchive(archive) && archivePartNotice(archive.submittedStatus)) || '没有该次尝试可读取的上游实发原文。'}</p>
  }
  return <SubmittedDisclosure key={`${archive.recordId}:${archive.submittedDigest}`} recordId={archive.recordId} digest={archive.submittedDigest} requestEncoding={requestEncoding} />
}
