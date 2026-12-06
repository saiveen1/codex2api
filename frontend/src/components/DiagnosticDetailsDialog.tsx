import { useRef, useState, type ReactElement, type ReactNode } from 'react'
import { Link } from 'react-router-dom'
import { useTranslation } from 'react-i18next'
import { DiagnosticArchiveError, DiagnosticArchiveExport, DiagnosticArchiveInput, DiagnosticArchiveLifetime, DiagnosticArchiveSubmitted } from './DiagnosticArchiveInput'
import { CandidateEvidence } from './ModelDiagnosticsDialog'
import { Check, ChevronDown, Copy, Fingerprint, Info, Network, ShieldAlert } from 'lucide-react'
import type { UsageLog } from '../types'
import {
  diagnosticArray,
  diagnosticBoolean,
  diagnosticCaptureExplanation,
  diagnosticErrorNotes,
  diagnosticContextSummary,
  diagnosticIDs,
  diagnosticNumber,
  diagnosticRecord,
  diagnosticString,
  diagnosticStringArray,
  getDiagnosticError,
  getDiagnosticFailureEvidence,
  getDiagnosticPromptArchive,
  isReadablePromptArchive,
  getDiagnosticRequestComparison,
  getDiagnosticRequestScopes,
  getDispatchDecision,
  getErrorAttempt,
  getPromptCacheDiagnostic,
  getSelectionReason,
  getWSBusyEvidence,
  usageDiagnosticStatus,
  parseDiagnosticContext,
  type DiagnosticContextParseResult,
  type DiagnosticRecord,
  type PromptArchiveState,
} from '../lib/diagnosticContext'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/ui/dialog'

const enumLabels: Record<string, Record<string, string>> = {
  capture_status: {
    complete: '已采集 / complete',
    partial: '部分采集 / partial',
    captured: '已采集 / captured',
    unavailable: '不可用 / unavailable',
    size_limit: '大小限制 / size limit',
    unstructured_omitted: '非结构化内容已省略 / unstructured omitted',
    invalid: '无效 / invalid',
  },
  request_capture: {
    decoded_transport: '从实际传输字节解析 / decoded transport',
    websocket_frame: '最终 WebSocket 帧 / final frame',
    adapter_input: '仅适配器输入 / adapter input',
    body_unavailable: '请求体不可读 / body unavailable',
    unsupported_encoding: '不支持的编码 / unsupported encoding',
    decode_error: '解码失败 / decode error',
    read_error: '读取失败 / read error',
    captured: '已采集 / captured',
    unavailable: '不可用 / unavailable',
    size_limit: '大小限制 / size limit',
    unstructured_omitted: '非结构化内容已省略 / unstructured omitted',
    invalid: '无效 / invalid',
  },
  stage: {
    upstream_http: '上游 HTTP 拒绝 / upstream HTTP',
    upstream_stream: '流内失败 / upstream stream',
    upstream_transport: '连接失败 / upstream transport',
    upstream_handshake: '上游握手失败 / upstream handshake',
    upstream_response: '读取上游响应失败 / upstream response',
    route_not_found: '未匹配网关路由 / route not found',
    local: '本地拒绝 / local',
    local_or_gateway: '本地或网关 / local or gateway',
    websocket_local_or_gateway: 'WebSocket 网关错误 / WS gateway',
    authentication: '鉴权失败 / authentication',
    completion: '请求结束 / completion',
    continuation: '续想 / continuation',
    panic: '内部异常 / panic',
    ingress: '入站 / ingress',
    upstream: '上游 / upstream',
    dispatch: '调度 / dispatch',
    retry: '重试 / retry',
    transport: '传输 / transport',
    response: '响应 / response',
  },
  transport: {
    timeout: '超时 / timeout',
    canceled: '已取消 / canceled',
    dns: 'DNS 失败 / DNS',
    tls: 'TLS 失败 / TLS',
    transport: '连接错误 / transport',
    eof: '意外断流 / EOF',
    missing_terminal: '流结束但无终态', connection_reset: '对端重置连接', connection_refused: '连接被拒绝',
    broken_pipe: '写入已关闭的连接', websocket_abnormal_close: 'WebSocket 异常关闭', websocket_policy_violation: 'WebSocket 策略关闭',
    websocket_internal_error: 'WebSocket 服务端内部错误', websocket_read_limit: 'WebSocket 读取超过限制',
    message_too_big: 'WebSocket 消息过大', sse_read_limit: 'SSE 读取超过限制', ws_busy_acquire: '等待网关 WS 连接超时',
    http: 'HTTP / http',
    websocket: 'WebSocket / websocket',
    ws: 'WebSocket / ws',
  },
  protocol: {
    http: 'HTTP / http',
    https: 'HTTPS / https',
    websocket: 'WebSocket / websocket',
    ws: 'WebSocket / ws',
  },
  outcome: {
    failure: '失败 / failure',
    unknown: '结果未知 / unknown',
    error: '失败 / error',
    success: '成功 / success',
    retry: '重试 / retry',
    canceled: '已取消 / canceled',
  },
}

function formatEnum(group: keyof typeof enumLabels, value: unknown): string {
  const raw = diagnosticString(value)
  if (!raw) return '—'
  return enumLabels[group][raw] ?? `未知值 / unknown: ${raw}`
}

function text(value: unknown, fallback = '—'): string {
  if (typeof value === 'string') return value || fallback
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return fallback
}

function formatBytes(value: unknown): string {
  const bytes = diagnosticNumber(value)
  if (bytes === undefined || bytes < 0) return '—'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`
  return `${(bytes / 1024 / 1024).toFixed(2)} MiB`
}

function formatMilliseconds(value: unknown): string {
  const ms = diagnosticNumber(value)
  if (ms === undefined) return '—'
  return ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms} ms`
}

function joinValues(values: string[]): string {
  return values.length > 0 ? values.join(', ') : '—'
}

function asRecordList(value: unknown): DiagnosticRecord[] {
  return diagnosticArray(value).filter((item): item is DiagnosticRecord => diagnosticRecord(item) !== undefined)
}

export { diagnosticContextSummary }

function DetailRow({ label, value, mono = false }: { label: string; value: ReactNode; mono?: boolean }) {
  return (
    <div className="grid min-w-0 gap-x-3 gap-y-0.5 text-xs sm:grid-cols-[minmax(0,0.9fr)_minmax(0,1.6fr)]">
      <span className="min-w-0 break-words text-muted-foreground">{label}</span>
      <span className={`min-w-0 [overflow-wrap:anywhere] text-foreground ${mono ? 'font-geist-mono text-[11px]' : ''}`}>{value}</span>
    </div>
  )
}

function DetailSection({ title, description, children, defaultOpen = true }: {
  title: string
  description?: string
  children: ReactNode
  defaultOpen?: boolean
}) {
  return (
    <details open={defaultOpen} className="group rounded-lg border border-border bg-card/60">
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 rounded-lg px-3 py-2.5 text-sm font-semibold text-foreground marker:content-none focus-visible:outline-2 focus-visible:outline-ring">
        <span className="min-w-0">
          {title}
          {description ? <span className="mt-0.5 block text-[11px] font-normal leading-relaxed text-muted-foreground">{description}</span> : null}
        </span>
        <ChevronDown className="size-4 shrink-0 text-muted-foreground transition-transform group-open:rotate-180 motion-reduce:transition-none" />
      </summary>
      <div className="border-t border-border px-3 py-3">{children}</div>
    </details>
  )
}

function StatusPill({ label, value, group }: { label: string; value: unknown; group?: keyof typeof enumLabels }) {
  const display = group ? formatEnum(group, value) : text(value)
  if (display === '—') return null
  return <Badge variant="outline" className="max-w-full break-all text-[11px] font-normal">{label}: {display}</Badge>
}

function ShapeCounts({ shape }: { shape: DiagnosticRecord }) {
  const items = [
    ['请求字节 / bytes', formatBytes(shape.bytes)],
    ['检查状态 / inspection', text(shape.inspection)],
    ['输入项 / input items', text(shape.input_items)],
    ['消息 / messages', text(shape.messages)],
    ['工具 / tools', text(shape.tools)],
    ['未知字段 / unknown fields', text(shape.unknown_fields)],
    ['缺失 call ID / missing call IDs', text(shape.missing_call_ids)],
    ['加密项 / encrypted items', text(shape.encrypted_items)],
    ['previous response', text(shape.previous_response)],
    ['流式 / stream', text(shape.stream)],
    ['推理强度 / reasoning effort', text(shape.reasoning_effort)],
    ['工具选择 / tool choice', text(shape.tool_choice)],
    ['未配工具的图像选择 / image choice without tool', text(shape.image_choice_without_tool)],
  ].filter(([, value]) => value !== '—')
  const fingerprints = [
    { label: '请求指纹 / fingerprint', value: diagnosticString(shape.fingerprint) },
    { label: '形状指纹 / shape fingerprint', value: diagnosticString(shape.shape_fingerprint) },
    { label: '模型指纹 / model fingerprint', value: diagnosticString(shape.model_fingerprint) },
  ].filter((item): item is { label: string; value: string } => Boolean(item.value))

  return (
    <div className="space-y-3">
      {items.length > 0 ? <div className="grid gap-2 sm:grid-cols-2">{items.map(([label, value]) => <DetailRow key={label} label={label} value={value} mono />)}</div> : <EmptyHint text="未记录此请求形状的计数。" />}
      {diagnosticStringArray(shape.fields).length > 0 ? <DetailRow label="已知字段 / known fields" value={joinValues(diagnosticStringArray(shape.fields))} mono /> : null}
      {Object.keys(diagnosticRecord(shape.item_types) ?? {}).length > 0 ? <DetailRow label="输入项类型 / item types" value={formatCountMap(diagnosticRecord(shape.item_types)!)} mono /> : null}
      {Object.keys(diagnosticRecord(shape.tool_types) ?? {}).length > 0 ? <DetailRow label="工具类型 / tool types" value={formatCountMap(diagnosticRecord(shape.tool_types)!)} mono /> : null}
      {diagnosticNumber(shape.instructions_bytes) !== undefined ? <DetailRow label="指令字节 / instructions bytes" value={formatBytes(shape.instructions_bytes)} mono /> : null}
      {fingerprints.length > 0 ? (
        <div className="rounded-md border border-primary/15 bg-primary/5 p-2.5">
          <div className="mb-2 flex items-center gap-1.5 text-[11px] font-semibold text-muted-foreground"><Fingerprint className="size-3.5" />用于比较失败模式，不含请求正文 / comparison only, no bodies</div>
          <div className="space-y-1.5">{fingerprints.map((item) => <DetailRow key={item.label} label={item.label} value={item.value} mono />)}</div>
        </div>
      ) : null}
    </div>
  )
}

function formatCountMap(record: DiagnosticRecord): string {
  return Object.entries(record).map(([key, value]) => `${key}: ${text(value)}`).join(', ')
}

function EmptyHint({ text: message }: { text: string }) {
  return <p className="text-xs leading-relaxed text-muted-foreground">{message}</p>
}

function ParameterShapes({ shape }: { shape: DiagnosticRecord }) {
  const parameters = asRecordList(shape.parameters)
  if (parameters.length === 0) return <EmptyHint text="未记录顶层参数形状。" />
  return (
    <div className="space-y-2">
      {parameters.map((parameter, index) => (
        <div key={`${diagnosticString(parameter.path) ?? 'parameter'}-${index}`} className="rounded-md border border-border/70 bg-muted/20 p-2.5">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1 font-geist-mono text-[11px] text-foreground">
            <span>{diagnosticString(parameter.path) ?? `parameter[${index}]`}</span>
            <span className="text-muted-foreground">{diagnosticString(parameter.type) ?? 'unknown type'}</span>
            {diagnosticNumber(parameter.bytes) !== undefined ? <span className="text-muted-foreground">{formatBytes(parameter.bytes)}</span> : null}
          </div>
          {parameter.value !== undefined ? <div className="mt-1.5 break-all text-[11px] text-muted-foreground">value: {safeJson(parameter.value)}</div> : null}
          {parameter.items !== undefined ? <div className="mt-1 break-all text-[11px] text-muted-foreground">items: {safeJson(parameter.items)}</div> : null}
        </div>
      ))}
    </div>
  )
}

function SampleList({ title, samples, kind }: { title: string; samples: DiagnosticRecord[]; kind: 'item' | 'tool' }) {
  if (samples.length === 0) return <EmptyHint text={`未记录${title}。`} />
  return (
    <div className="space-y-2">
      {samples.map((sample, index) => (
        <details key={`${diagnosticString(sample.path) ?? kind}-${index}`} className="rounded-md border border-border/70 bg-muted/15 px-2.5 py-2">
          <summary className="cursor-pointer break-all font-geist-mono text-[11px] text-foreground">
            #{text(sample.index, String(index + 1))} · {diagnosticString(sample.path) ?? kind} · {diagnosticString(sample.type) ?? 'unknown'} · {formatBytes(sample.bytes)}
          </summary>
          <div className="mt-2 space-y-1.5 border-t border-border/60 pt-2">
            {kind === 'item' ? <>
              <DetailRow label="角色 / role" value={text(sample.role)} mono />
              <DetailRow label="内容类型 / content types" value={joinValues(diagnosticStringArray(sample.content_types))} mono />
              <DetailRow label="call ID 指纹" value={text(sample.call_id_fingerprint)} mono />
              <DetailRow label="名称指纹 / name fingerprint" value={text(sample.name_fingerprint)} mono />
              <DetailRow label="arguments / output / encrypted" value={`${formatBytes(sample.arguments_bytes)} / ${formatBytes(sample.output_bytes)} / ${formatBytes(sample.encrypted_bytes)}`} mono />
            </> : <>
              <DetailRow label="名称指纹 / name fingerprint" value={text(sample.name_fingerprint)} mono />
              <DetailRow label="parameters bytes" value={formatBytes(sample.parameters_bytes)} mono />
              <DetailRow label="properties / required" value={`${text(sample.properties)} / ${text(sample.required)}`} mono />
              <DetailRow label="strict" value={text(sample.strict)} mono />
            </>}
          </div>
        </details>
      ))}
    </div>
  )
}

function RequestShapeSection({ title, description, shape }: { title: string; description: string; shape?: DiagnosticRecord }) {
  if (!shape) return <DetailSection title={title} description={description} defaultOpen={false}><EmptyHint text="此记录没有该请求形状；这不代表另一侧请求不存在。" /></DetailSection>
  return (
    <DetailSection title={title} description={description} defaultOpen={false}>
      <div className="space-y-3">
        <ShapeCounts shape={shape} />
        <details className="rounded-md border border-border/70 bg-muted/10 p-2.5">
          <summary className="cursor-pointer text-xs font-semibold text-foreground">顶层参数形状 / top-level parameter shapes</summary>
          <div className="mt-2"><ParameterShapes shape={shape} /></div>
        </details>
        <details className="rounded-md border border-border/70 bg-muted/10 p-2.5">
          <summary className="cursor-pointer text-xs font-semibold text-foreground">输入样本 / ordered item samples{diagnosticBoolean(shape.samples_truncated) ? '（已截断 / truncated）' : ''}</summary>
          <div className="mt-2"><SampleList title="输入样本" samples={asRecordList(shape.item_samples)} kind="item" /></div>
        </details>
        <details className="rounded-md border border-border/70 bg-muted/10 p-2.5">
          <summary className="cursor-pointer text-xs font-semibold text-foreground">工具样本 / ordered tool samples{diagnosticBoolean(shape.samples_truncated) ? '（已截断 / truncated）' : ''}</summary>
          <div className="mt-2"><SampleList title="工具样本" samples={asRecordList(shape.tool_samples)} kind="tool" /></div>
        </details>
      </div>
    </DetailSection>
  )
}

const requestEvidenceNotices = {
  absent: '未记录请求形状；不能判断参数是否存在。',
  incomplete: '请求形状采集不完整或未确认；不能比较参数。',
  adapter_input: '仅采集适配器输入；不代表实际发送的参数。',
}

type RequestComparison = ReturnType<typeof getDiagnosticRequestComparison>

function RequestComparisonSide({ label, evidence }: { label: string; evidence: RequestComparison['ingress'] }) {
  return <div className="min-w-0 space-y-1">
    <h4 className="text-xs font-medium">{label}</h4>
    {evidence.state === 'observed' ? (
      <div className="space-y-1 text-xs text-muted-foreground [overflow-wrap:anywhere]">
        <p>推理强度：{evidence.reasoningEffort ? <code className="text-foreground">{evidence.reasoningEffort}</code> : '未见 reasoning.effort 值'}</p>
        <p>工具类型：{evidence.toolTypes.length ? <code className="text-foreground">{evidence.toolTypes.map(([type, count]) => `${type}: ${count}`).join(', ')}</code> : '未见工具类型'}</p>
      </div>
    ) : <EmptyHint text={requestEvidenceNotices[evidence.state]} />}
  </div>
}

function ErrorSection({ error, showOriginal }: { error?: DiagnosticRecord; showOriginal?: () => void }) {
  const evidence = asRecordList(error?.evidence)
  const fields = [
    { label: 'detail', value: diagnosticString(error?.detail) },
    { label: 'source', value: diagnosticString(error?.source) },
    { label: 'code', value: diagnosticBoolean(error?.code_redacted) ? undefined : diagnosticString(error?.code) },
    { label: 'type', value: diagnosticBoolean(error?.type_redacted) ? undefined : diagnosticString(error?.type) },
    { label: 'param', value: diagnosticBoolean(error?.param_redacted) ? undefined : diagnosticString(error?.param) },
    { label: 'message class', value: error?.message_class === 'message_omitted' ? undefined : diagnosticString(error?.message_class) },
    { label: 'error fingerprint', value: diagnosticString(error?.fingerprint) },
    { label: 'body format', value: diagnosticString(error?.body_format) },
    { label: 'body bytes', value: diagnosticNumber(error?.body_bytes) !== undefined ? formatBytes(error?.body_bytes) : undefined },
    { label: 'body fingerprint', value: diagnosticString(error?.body_fingerprint) },
    { label: 'message bytes', value: diagnosticNumber(error?.message_bytes) !== undefined ? formatBytes(error?.message_bytes) : undefined },
  ].filter((item): item is { label: string; value: string } => item.value !== undefined)

  return (
    <DetailSection title="错误索引与指纹" description="用于对照不同尝试，不是错误原文。" defaultOpen={false}>
      <div className="space-y-3">
        {showOriginal ? <Button size="sm" variant="outline" onClick={showOriginal}>查看本次错误原文</Button> : <div className="rounded-md border border-amber-500/25 bg-amber-500/5 p-2.5 text-xs leading-relaxed text-foreground">
          <div className="mb-1 flex items-center gap-1.5 font-semibold text-amber-700 dark:text-amber-300"><Info className="size-3.5" />如何理解此错误</div>
          <ul className="list-disc space-y-1 pl-4 text-muted-foreground">{diagnosticErrorNotes(error).map((note) => <li key={note}>{note}</li>)}</ul>
        </div>}
        {fields.length > 0 ? <div className="grid gap-2 sm:grid-cols-2">{fields.map((item) => <DetailRow key={item.label} label={item.label} value={item.value} mono />)}</div> : <EmptyHint text="未记录结构化错误字段；不能据此断言上游没有提供任何内容。" />}
        <details className="rounded-md border border-border/70 bg-muted/10 p-2.5">
          <summary className="cursor-pointer text-xs font-semibold text-foreground">安全证据路径 / evidence{diagnosticBoolean(error?.evidence_truncated) ? '（已截断 / truncated）' : ''}</summary>
          <div className="mt-2 space-y-2">
            {evidence.length > 0 ? evidence.map((item, index) => (
              <div key={`${diagnosticString(item.path) ?? 'evidence'}-${index}`} className="rounded border border-border/60 px-2 py-1.5 font-geist-mono text-[11px] text-muted-foreground">
                {diagnosticString(item.path) ?? `evidence[${index}]`} · {diagnosticString(item.type) ?? 'unknown'} · {formatBytes(item.bytes)}{item.items !== undefined ? ` · items: ${text(item.items)}` : ''}{diagnosticString(item.fingerprint) ? ` · fp: ${diagnosticString(item.fingerprint)}` : ''}
              </div>
            )) : <EmptyHint text="未记录安全证据路径。" />}
            {diagnosticString(error?.read_error) ? <div className="text-xs text-amber-700 dark:text-amber-300">读取错误 / read error: {diagnosticString(error?.read_error)}</div> : null}
          </div>
        </details>
      </div>
    </DetailSection>
  )
}

function safeJson(value: unknown): string {
  try {
    const serialized = JSON.stringify(value)
    return serialized === undefined ? String(value) : serialized
  } catch {
    return '[unserializable]'
  }
}

async function copyText(text: string): Promise<void> {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text)
    return
  }
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.readOnly = true
  textarea.style.position = 'fixed'
  textarea.style.top = '-1000px'
  document.body.appendChild(textarea)
  textarea.select()
  const copied = document.execCommand('copy')
  document.body.removeChild(textarea)
  if (!copied) throw new Error('copy failed')
}

function CopySafeJsonButton({ raw }: { raw: string }) {
  const [copied, setCopied] = useState(false)
  const handleCopy = async () => {
    try {
      await copyText(raw)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1500)
    } catch {
      setCopied(false)
    }
  }
  return (
    <Button type="button" variant="outline" size="sm" onClick={() => void handleCopy()}>
      {copied ? <Check className="size-3.5 text-emerald-600" /> : <Copy className="size-3.5" />}
      {copied ? '已复制' : '复制安全 JSON'}
    </Button>
  )
}

function DispatchOverview({ log, event }: { log: UsageLog; event: DiagnosticRecord }) {
  const result = getDispatchDecision(event)
  if (!result) return null
  const [accountId] = diagnosticIDs([event.account_id, log.account_id])
  const { decision, attempted, counts, action, dispatch, label, summary } = result
  const groupIds = diagnosticIDs(decision.group_ids)
  const knownCandidate = diagnosticBoolean(decision.has_candidate)
  const partial = diagnosticBoolean(decision.partial)
  return <section aria-label="请求当时的调度结果" className="min-w-0 space-y-3 rounded-lg border border-primary/20 bg-primary/5 p-3 sm:p-4">
    <div>
      <p className="text-xs font-semibold text-primary">请求当时 · 网关调度</p>
      <p className="mt-1 break-words text-sm font-semibold">{dispatch}：{summary}</p>
      {summary !== label ? <p className="mt-1 text-xs text-muted-foreground">{label}。</p> : null}
    </div>
    <div className="grid gap-2 text-xs sm:grid-cols-2">
      <DetailRow label="所选账号" value={accountId ? <Link to={`/accounts?account_id=${accountId}`} className="rounded text-primary underline underline-offset-4 focus-visible:outline-2 focus-visible:outline-ring">账号 #{accountId}</Link> : attempted === false && knownCandidate === false ? '未选中' : '未记录'} />
      <DetailRow label="已知可用候选" value={knownCandidate === undefined ? '未记录' : knownCandidate ? '有' : partial ? '已采集范围内未发现' : '未发现'} />
      <DetailRow label="请求模型" value={diagnosticString(decision.requested_model) ?? '未记录'} mono />
      <DetailRow label="实际选路模型" value={diagnosticString(decision.effective_model) ?? '未记录'} mono />
      <DetailRow label="有效分组 / 渠道" value={`${groupIds.length ? groupIds.join('、') : '未列出分组'} / ${diagnosticString(decision.channel) ?? '未列出渠道'}`} />
      <DetailRow label="作用域内账号" value={diagnosticNumber(decision.scoped) ?? '未记录'} />
    </div>
    <p className="text-xs leading-relaxed"><strong>下一步：</strong>{action}</p>
    {partial ? <p className="text-xs text-muted-foreground">候选证据只采集了一部分，未能细分的情况不作推断。</p> : null}
    {counts.length || diagnosticArray(decision.samples).length ? <DetailSection title="候选计数与账号样本" description="诊断为有界采集，样本不是完整账号列表。" defaultOpen={false}>
      <div className="text-xs"><CandidateEvidence counts={decision.counts} samples={decision.samples} /></div>
    </DetailSection> : <EmptyHint text="此记录未保存候选计数或账号样本。" />}
  </section>
}

function DiagnosticActions({ requestId, keyId, onSearchRequest }: { requestId?: string; keyId?: number; onSearchRequest?: (id: string) => void }) {
  const [copyResult, setCopyResult] = useState('')
  return <div className="space-y-2">
    {requestId ? <p className="break-all text-xs text-muted-foreground">请求 ID：<code>{requestId}</code></p> : null}
    <div className="flex flex-wrap gap-2">
      {requestId ? <Button type="button" size="sm" variant="outline" className="transition-colors motion-reduce:transition-none" onClick={() => {
        void copyText(requestId).then(() => setCopyResult('请求 ID 已复制'), () => setCopyResult('无法复制，请手动选择上方请求 ID。'))
      }}>复制请求 ID</Button> : null}
      {requestId && onSearchRequest ? <Button type="button" size="sm" variant="outline" className="transition-colors motion-reduce:transition-none" onClick={() => onSearchRequest(requestId)}>查看同一请求的记录</Button> : null}
      {keyId && keyId > 0 ? <Button asChild size="sm" variant="outline" className="transition-colors motion-reduce:transition-none"><Link to={`/api-keys?model_diagnostics=${keyId}`}>检查此 Key 的当前模型目录</Link></Button> : null}
    </div>
    {copyResult ? <p role="status" className="text-xs text-muted-foreground">{copyResult}</p> : null}
  </div>
}

export function ErrorAttemptBadges({ log, parsed, className, explainRetry = false }: {
  log: UsageLog; parsed?: DiagnosticContextParseResult; className?: string; explainRetry?: boolean
}) {
  const { t } = useTranslation()
  const { attemptIndex, retryScheduled } = getErrorAttempt(log, parsed)
  if (attemptIndex === undefined && retryScheduled === undefined) return null
  return (
    <div className={`flex flex-wrap gap-1 ${className ?? ''}`}>
      {attemptIndex !== undefined && <Badge variant="outline" className="text-[11px]">{t('opsErrors.attempt', { index: attemptIndex })}</Badge>}
      {retryScheduled !== undefined && <Badge variant={retryScheduled ? 'secondary' : 'outline'} className="text-[11px]">
        {t(retryScheduled ? 'opsErrors.retryScheduled' : 'opsErrors.retryNotScheduled')}
      </Badge>}
      {explainRetry && retryScheduled && <p className="basis-full text-xs text-muted-foreground">有记录安排重试，具体命中规则未记录。</p>}
    </div>
  )
}

function DiagnosticDetailsContent({ log, parsed, archive, actions, showOriginal }: {
  log: UsageLog; parsed: DiagnosticContextParseResult; archive?: PromptArchiveState; actions: ReactNode; showOriginal?: () => void
}) {
  const { t } = useTranslation()
  const attemptBadges = archive ? <ErrorAttemptBadges log={log} parsed={parsed} explainRetry /> : null
  if (parsed.state === 'legacy') {
    return <div className="space-y-3">{attemptBadges}<LegacyDiagnosticState />{actions}</div>
  }
  if (parsed.state === 'oversize') {
    return <div className="space-y-3">{attemptBadges}<DiagnosticStateNotice title="诊断上下文过大 / context too large">该记录的诊断上下文为 {formatBytes(parsed.bytes)}，超过前端安全读取上限 {formatBytes(parsed.maxBytes)}，因此未展开。原始请求无法由此界面重建。</DiagnosticStateNotice>{actions}</div>
  }
  if (parsed.state === 'invalid') {
    return <div className="space-y-3">{attemptBadges}<DiagnosticStateNotice title="诊断上下文无效 / invalid context">已保存的诊断上下文不是可安全解析的 JSON（{parsed.reason === 'invalid_json' ? 'JSON 格式错误' : '顶层不是对象'}）。页面已保留原日志，不会因该记录崩溃。</DiagnosticStateNotice>{actions}</div>
  }

  const event = parsed.event
  const webErrorCode = event.provider === 'chatgpt_web' ? diagnosticString(event.error_code) : undefined
  const webReply = diagnosticRecord(event.upstream_reply)
  const webReplyText = webErrorCode ? diagnosticString(webReply?.text) : undefined
  const selection = getSelectionReason(event)
  const promptCache = getPromptCacheDiagnostic(event)
  const busy = getWSBusyEvidence(event)
  const attempt = diagnosticRecord(event.attempt)
  const error = getDiagnosticError(event)
  const scopes = getDiagnosticRequestScopes(event)
  const comparison = getDiagnosticRequestComparison(scopes)
  const captureStatus = diagnosticString(event.capture_status)
  const captureExplanation = diagnosticCaptureExplanation(captureStatus)
  const attemptCaptureExplanation = diagnosticCaptureExplanation(scopes.requestCapture)
  const ids = [
    { label: 'request ID', value: diagnosticString(event.request_id) ?? log.request_id },
    { label: 'parent request ID', value: diagnosticString(event.parent_request_id) ?? log.parent_request_id },
    { label: 'upstream request ID', value: diagnosticString(event.upstream_request_id) ?? log.upstream_request_id },
    { label: 'account ID', value: text(event.account_id, log.account_id ? String(log.account_id) : '') },
    { label: 'proxy ID', value: text(event.proxy_id, log.upstream_proxy_id ? String(log.upstream_proxy_id) : '') },
  ].filter((item): item is { label: string; value: string } => Boolean(item.value))
  const overview = [
    ['schema', text(event.schema)],
    ['event', text(event.event)],
    ['stage', formatEnum('stage', event.stage)],
    ['endpoint', diagnosticString(event.endpoint) ?? log.inbound_endpoint ?? log.endpoint],
    ['kind', diagnosticString(event.kind) ?? log.upstream_error_kind],
    ['outcome', formatEnum('outcome', event.outcome)],
    ['outcome status', text(event.outcome_status)],
    ['downstream HTTP status', text(event.downstream_http_status, log.status_code && log.upstream_error_kind !== 'ws_busy_acquire' ? String(log.status_code) : '—')],
    ['duration', formatMilliseconds(event.duration_ms ?? log.duration_ms)],
    ['first token', formatMilliseconds(event.first_token_ms ?? log.first_token_ms)],
  ].filter(([, value]) => value !== '—')
  const usageAttempt = diagnosticNumber(event.usage_attempt)

  return (
    <div className="space-y-3">
      {archive && <section aria-label="推理与工具对照" className="space-y-2 text-left">
        <h3 className="text-sm font-semibold">推理与工具对照</h3>
        <div className="grid gap-2 sm:grid-cols-2">
          <RequestComparisonSide label="客户端入站" evidence={comparison.ingress} />
          <RequestComparisonSide label={comparison.submitted.state === 'observed' ? '该次尝试的上游实发' : '该次尝试的出站采集'} evidence={comparison.submitted} />
        </div>
        <DiagnosticArchiveSubmitted archive={archive} requestEncoding={diagnosticString(attempt?.request_encoding)} />
        {isReadablePromptArchive(archive) && <DiagnosticArchiveExport key={`${archive.status}:${archive.recordId}:${archive.submittedDigest}:${archive.errorDigest}`} archive={archive} event={event} usageId={log.id} />}
      </section>}
      {attemptBadges}
      {actions}
      {webErrorCode && <DetailSection title="ChatGPT Web 生图失败">
        <div className="space-y-2">
          <DetailRow label="失败码" value={webErrorCode} mono />
          {log.error_message && <DetailRow label="网关错误摘要" value={log.error_message} />}
          <DetailRow label="最后确认阶段" value={event.last_confirmed_stage === 'submitted' ? '已提交上游 (submitted)' : text(event.last_confirmed_stage)} />
          <DetailRow label="记录的图片资产数" value={text(event.asset_count)} mono />
          <DetailRow label="执行 ID" value={text(event.execution_id)} mono />
          {webReplyText ? <DetailRow label={webReply?.truncated === true ? '上游回复（脱敏、已截断）' : '上游回复（脱敏）'} value={webReplyText} />
            : webErrorCode === 'upstream_text_reply' && <EmptyHint text={archive && isReadablePromptArchive(archive) && archive.errorDigest ? '此 Web 执行摘要未保存上游回复内容。' : '上游返回了文字，未交付图片。原文未保存在此 Web 执行摘要中，无法据此判断上游为何只返回文字。'} />}
        </div>
      </DetailSection>}
      <DispatchOverview log={log} event={event} />
      {busy && <section className="space-y-1 rounded-lg border border-border p-3 text-sm">
        <p className="font-semibold">网关 WS 连接等待超时</p>
        <p>超时时的占用来源：{busy.holder}{busy.connection && ` · 进程内连接 #${busy.connection}`}</p>
        <p>备用连接：{busy.overflow}</p>
      </section>}
      {log.account_id > 0 && <section className="space-y-1 rounded-lg border border-border p-3 text-sm">
        <p className="font-semibold">{selection ? t(`accounts.selectionReason.${selection}`) : t('accounts.selectionUnrecorded')}</p>
        <p>{log.attempt_index > 0 ? t('accounts.selectedAttempt', { index: log.attempt_index, id: log.account_id }) : t('opsErrors.accountReference', { id: log.account_id })}</p>
        {log.attempt_index > 1 && <p className="text-xs text-muted-foreground">{t('accounts.selectionCompare')}</p>}
      </section>}
      {promptCache && <DetailSection title="提示词缓存会话 / prompt cache session">
        <div className="space-y-2">
          <DetailRow label="会话标识来源" value={{ header: promptCache.headerName ? `请求头 ${promptCache.headerName}` : '请求头', body: '请求体 prompt_cache_key', gateway: '网关兜底（未解析到显式标识）' }[promptCache.source]} />
          {promptCache.inboundBodyKey !== undefined && <DetailRow label="入站请求体携带缓存键" value={promptCache.inboundBodyKey ? '是' : '否'} />}
          <DetailRow label="出站缓存键指纹" value={promptCache.fingerprint ?? (promptCache.observed ? '未见有效缓存键' : '未采集')} mono />
          <DetailRow label="上游返回缓存 token" value={log.cached_tokens} />
        </div>
      </DetailSection>}

      {(captureExplanation || attemptCaptureExplanation) ? (
        <div className="rounded-md border border-amber-500/25 bg-amber-500/5 p-2.5 text-xs leading-relaxed text-amber-800 dark:text-amber-200">
          {captureExplanation ? <div>{captureExplanation}</div> : null}
          {attemptCaptureExplanation ? <div className={captureExplanation ? 'mt-1' : ''}>出站请求采集：{attemptCaptureExplanation}</div> : null}
        </div>
      ) : null}

      <DetailSection title="事件概览与尝试记录 / event overview" description="记录的阶段、结果、重试与关联标识。" defaultOpen={false}>
        <div className="space-y-3">
          <div className="flex flex-wrap gap-1.5">
            <StatusPill label="采集 / capture" value={captureStatus} group="capture_status" />
            <StatusPill label="传输 / transport" value={attempt?.transport} group="transport" />
            <StatusPill label="出站请求采集 / request capture" value={scopes.requestCapture} group="request_capture" />
            <StatusPill label="协议 / protocol" value={attempt?.protocol} group="protocol" />
            <StatusPill label="流式 / stream" value={event.stream} />
            <StatusPill label="WebSocket" value={event.websocket} />
          </div>
          <div className="grid gap-2 sm:grid-cols-2">{overview.map(([label, value]) => <DetailRow key={label} label={label} value={value} mono />)}</div>
          <div className="grid gap-2 sm:grid-cols-2">{ids.map((item) => <DetailRow key={item.label} label={item.label} value={item.value} mono />)}</div>
          <div className="grid gap-2 sm:grid-cols-2">
            <DetailRow label="派发序号 / trace attempt" value={text(attempt?.index)} mono />
            <DetailRow label="尝试 HTTP status" value={text(attempt?.http_status)} mono />
            <DetailRow label="usage attempt" value={usageAttempt === undefined ? '—' : String(usageAttempt)} mono />
            <DetailRow label="请求线缆字节 / wire bytes" value={formatBytes(attempt?.request_bytes)} mono />
            <DetailRow label="压缩编码 / request encoding" value={text(attempt?.request_encoding)} mono />
          </div>
          <p className="text-[11px] leading-relaxed text-muted-foreground">压缩编码与线缆字节不表示 JSON 是否有效；出站形状须结合采集来源解读。</p>
        </div>
      </DetailSection>

      <RequestShapeSection title="入站请求形状 / ingress request shape" description="网关接收到的请求；不是实际提交到上游的请求。" shape={scopes.ingress} />
      <RequestShapeSection
        title={comparison.submitted.state === 'observed' ? '实发请求形状 / submitted upstream request shape' : '出站采集形状 / upstream attempt capture'}
        description={comparison.submitted.state === 'observed' ? '来自该次尝试的传输请求；不表示上游已收到或接受。' : requestEvidenceNotices[comparison.submitted.state]}
        shape={scopes.outbound}
      />
      <ErrorSection error={error} showOriginal={showOriginal} />

      <details className="rounded-lg border border-border bg-muted/10">
        <summary className="cursor-pointer px-3 py-2.5 text-xs font-semibold text-foreground">安全 JSON / safe JSON disclosure</summary>
        <div className="border-t border-border px-3 py-3">
          <p className="mb-2 text-[11px] leading-relaxed text-muted-foreground">后端供应的安全元数据原样展示，未知可选字段会保留在此 JSON 中。请勿将其误解为原始提示词或凭据。</p>
          <pre className="max-h-56 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-background p-2.5 font-geist-mono text-[11px] leading-relaxed text-foreground">{JSON.stringify(event, null, 2)}</pre>
        </div>
      </details>
      <div className="flex justify-end"><CopySafeJsonButton raw={parsed.raw} /></div>
    </div>
  )
}

function LegacyDiagnosticState() {
  return <DiagnosticStateNotice title="历史记录未采集诊断上下文 / legacy record">此历史记录创建时未保存诊断上下文，无法重建原始请求或补回当时的上游错误内容。缺少此详情不表示上游从未提供任何内容。</DiagnosticStateNotice>
}

function DiagnosticStateNotice({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="rounded-lg border border-amber-500/30 bg-amber-500/5 p-4">
      <div className="flex gap-2">
        <ShieldAlert className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-300" />
        <div>
          <div className="font-semibold text-foreground">{title}</div>
          <div className="mt-1 text-sm leading-relaxed text-muted-foreground">{children}</div>
        </div>
      </div>
    </div>
  )
}

export function DiagnosticDetailsButton({ log, className, size = 'xs', variant = 'outline', trigger, onSearchRequest }: {
  log: UsageLog
  className?: string
  size?: 'xs' | 'sm'
  variant?: 'outline' | 'ghost'
  trigger?: ReactElement
  onSearchRequest?: (id: string) => void
}) {
  const errorPanel = useRef<HTMLElement>(null)
  const [session, setSession] = useState<AbortController | null>(null)
  const open = session !== null
  const [detailed, setDetailed] = useState(false)
  function setOpen(next: boolean) {
    if (next) setDetailed(false)
    else session?.abort()
    setSession(next ? new AbortController() : null)
  }
  const parsed = open ? parseDiagnosticContext(log.diagnostic_context) : undefined
  const event = parsed?.state === 'valid' ? parsed.event : undefined
  const archive = parsed && usageDiagnosticStatus(log, parsed).failed ? getDiagnosticPromptArchive(parsed) : undefined
  const requestId = diagnosticString(event?.request_id) ?? log.request_id
  const scopeKey = `${log.id}:${requestId ?? ''}`
  const failure = event && archive ? getDiagnosticFailureEvidence(event) : undefined
  const hasOriginal = archive && isReadablePromptArchive(archive) && Boolean(archive.errorDigest)
  const httpStatus = diagnosticNumber(event?.downstream_http_status) ?? log.status_code
  const internalAttempt = diagnosticNumber(event?.downstream_http_status) === undefined && (log.internal_reason === 'dispatch_terminal_diagnostic' || event?.event === 'internal_probe' || httpStatus === 598)
  const outcomeStatus = diagnosticNumber(event?.outcome_status)
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        {trigger ?? <Button type="button" variant={variant} size={size} className={className}>
          <Network className="size-3.5" />
          诊断详情
        </Button>}
      </DialogTrigger>
      <DiagnosticArchiveLifetime.Provider value={session?.signal}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] text-left motion-reduce:animate-none sm:max-w-3xl">
        <DialogHeader className="pr-5 text-left">
          <DialogTitle>诊断详情</DialogTitle>
          <DialogDescription>{internalAttempt ? '记录状态' : 'HTTP'} {httpStatus}{outcomeStatus && outcomeStatus !== httpStatus ? ` · 业务终态 ${outcomeStatus}` : ''}</DialogDescription>
        </DialogHeader>
        <div role="group" aria-label="诊断视图" className="flex w-fit gap-1 rounded-md border p-1">
          {([false, true] as const).map(value => <Button key={String(value)} type="button" size="sm" variant={detailed === value ? 'secondary' : 'ghost'} aria-pressed={detailed === value} onClick={() => setDetailed(value)}>{value ? '详细版' : '简单版'}</Button>)}
        </div>
        {failure && event && archive && <section key={`error:${scopeKey}`} ref={errorPanel} tabIndex={-1} aria-label="已记录的错误" className="space-y-2 text-left">
          <DiagnosticArchiveError archive={archive} source={diagnosticString(getDiagnosticError(event)?.source)} detailed={detailed} />
          {!hasOriginal && <p className="break-words text-sm">日志摘要：{failure.summary}</p>}
          <p className="text-xs text-muted-foreground">来源：{failure.sourceLabel}</p>
        </section>}
        {!detailed && !failure && parsed && <p className="text-sm">{archive ? `日志摘要：${log.error_message || '没有可读取的错误消息。'}` : '这条记录未标为失败。'}</p>}
        {archive && <DiagnosticArchiveInput key={`input:${scopeKey}`} archive={archive} detailed={detailed} />}
        {detailed && parsed && <DiagnosticDetailsContent key={scopeKey} log={log} parsed={parsed} archive={archive} showOriginal={hasOriginal ? () => { errorPanel.current?.focus(); errorPanel.current?.scrollIntoView({ block: 'start' }) } : undefined} actions={
          <DiagnosticActions key={requestId} requestId={requestId} keyId={log.api_key_id} onSearchRequest={onSearchRequest ? (id) => { setOpen(false); onSearchRequest(id) } : undefined} />
        } />}
      </DialogContent>
      </DiagnosticArchiveLifetime.Provider>
    </Dialog>
  )
}
