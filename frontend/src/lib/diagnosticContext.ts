export type DiagnosticRecord = Record<string, unknown>

export type DiagnosticContextParseResult =
  | { state: 'legacy' }
  | { state: 'oversize'; bytes: number; maxBytes: number }
  | { state: 'invalid'; reason: 'invalid_json' | 'unexpected_shape' }
  | { state: 'valid'; event: DiagnosticRecord; raw: string; bytes: number }

export type DiagnosticRequestScopes = {
  /** The request accepted by the gateway, before outbound adaptation. */
  ingress?: DiagnosticRecord
  /** Attempt-local shape; the capture marker determines whether it represents the transport. */
  outbound?: DiagnosticRecord
  requestCapture?: string
}

export const DIAGNOSTIC_CONTEXT_MAX_BYTES = 24 * 1024

export function isDiagnosticRecord(value: unknown): value is DiagnosticRecord {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function diagnosticString(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined
}

export function diagnosticNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined
}

export function diagnosticBoolean(value: unknown): boolean | undefined {
  return typeof value === 'boolean' ? value : undefined
}

export function diagnosticRecord(value: unknown): DiagnosticRecord | undefined {
  return isDiagnosticRecord(value) ? value : undefined
}

export function diagnosticArray(value: unknown): unknown[] {
  return Array.isArray(value) ? value : []
}

export function diagnosticStringArray(value: unknown): string[] {
  return diagnosticArray(value).filter((item): item is string => typeof item === 'string')
}

export function diagnosticByteLength(value: string): number {
  if (typeof TextEncoder !== 'undefined') {
    return new TextEncoder().encode(value).byteLength
  }
  return unescape(encodeURIComponent(value)).length
}

/**
 * The backend persists a bounded JSON string. Treat it as untrusted at the UI
 * boundary anyway: old rows have no value, deployment mismatches can return
 * malformed text, and a corrupt oversized value must not destabilize the page.
 */
export function parseDiagnosticContext(
  value?: string | null,
  maxBytes = DIAGNOSTIC_CONTEXT_MAX_BYTES,
): DiagnosticContextParseResult {
  if (typeof value !== 'string' || !value.trim()) {
    return { state: 'legacy' }
  }

  const bytes = diagnosticByteLength(value)
  if (bytes > maxBytes) {
    return { state: 'oversize', bytes, maxBytes }
  }

  try {
    const parsed: unknown = JSON.parse(value)
    if (!isDiagnosticRecord(parsed)) {
      return { state: 'invalid', reason: 'unexpected_shape' }
    }
    return { state: 'valid', event: parsed, raw: value, bytes }
  } catch {
    return { state: 'invalid', reason: 'invalid_json' }
  }
}

export function getErrorAttempt(
  log: { attempt_index?: number | null; is_retry_attempt?: boolean | null; diagnostic_context?: string | null },
  parsed = parseDiagnosticContext(log.diagnostic_context),
) {
  const index = diagnosticNumber(log.attempt_index)
  const attemptIndex = index !== undefined && Number.isSafeInteger(index) && index > 0 ? index : undefined
  const event = parsed.state === 'valid' ? parsed.event : undefined
  // Other event types can serialize retry_scheduled with its default false, without a retry decision.
  const recordedRetry = event?.schema === 2 && event.event === 'attempt_outcome'
    && (event.usage_attempt === undefined || event.usage_attempt === attemptIndex)
    ? diagnosticBoolean(event.retry_scheduled) : undefined
  // A legacy false can be a column default; true is positive evidence unless a matching outcome contradicts it.
  const retryMarked = log.is_retry_attempt === true
  return {
    attemptIndex,
    retryScheduled: retryMarked ? (recordedRetry === false ? undefined : true) : recordedRetry,
  }
}

export function getUsageResponseTiming(value?: string | null) {
  const parsed = parseDiagnosticContext(value)
  const timing = parsed.state === 'valid' ? diagnosticRecord(parsed.event.response_timing) : undefined
  const firstFrameMs = diagnosticNumber(timing?.first_frame_ms)
  if (firstFrameMs == null || !Number.isSafeInteger(firstFrameMs) || firstFrameMs <= 0) return undefined
  const firstEffectiveMs = diagnosticNumber(timing?.first_effective_ms)
  return {
    firstFrameMs,
    firstEffectiveMs: firstEffectiveMs != null && Number.isSafeInteger(firstEffectiveMs) && firstEffectiveMs >= firstFrameMs
      ? firstEffectiveMs : undefined,
  }
}

/** Keep ingress and outbound shapes separate: request rewriting/compression can make them differ. */
export function getDiagnosticRequestScopes(event: DiagnosticRecord): DiagnosticRequestScopes {
  const attempt = diagnosticRecord(event.attempt)
  return {
    ingress: diagnosticRecord(event.request),
    outbound: diagnosticRecord(attempt?.request),
    requestCapture: diagnosticString(attempt?.request_capture),
  }
}

type ArchiveEvidence = { submittedDigest?: string; errorDigest?: string; submittedStatus?: string; errorStatus?: string }
export type ReadablePromptArchive = ArchiveEvidence & (
  | { status: 'recorded'; recordId: number }
  | { status: 'failure_only'; recordId: string }
)
export type PromptArchiveState = ReadablePromptArchive
  | { status: 'legacy' | 'invalid_record_id' | 'invalid_capture_id' | 'diagnostics_off' | 'inspection_off' | 'scope_limited' | 'key_excluded' | 'write_failed' | 'body_unavailable' | 'not_reached' | 'unavailable' }

export function isDiagnosticCaptureId(value: unknown): value is string {
  return typeof value === 'string' && value.length === 36 && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value)
}

export function isReadablePromptArchive(archive: PromptArchiveState): archive is ReadablePromptArchive {
  return archive.status === 'recorded' || archive.status === 'failure_only'
}

function diagnosticArchiveDigest(value: unknown): string | undefined {
  return typeof value === 'string' && value.length === 64 && !/[^a-f0-9]/.test(value) ? value : undefined
}

export function getDiagnosticPromptArchive(parsed: DiagnosticContextParseResult): PromptArchiveState {
  if (parsed.state === 'legacy') return { status: 'legacy' }
  if (parsed.state !== 'valid') return { status: 'unavailable' }
  if (parsed.event.prompt_archive === undefined) return { status: 'legacy' }

  const archive = diagnosticRecord(parsed.event.prompt_archive)
  const status = archive?.status
  switch (status) {
    case 'recorded':
    case 'failure_only': {
      const [numericId] = diagnosticIDs([archive?.record_id])
      if (status === 'recorded' && numericId === undefined) return { status: 'invalid_record_id' }
      if (status === 'failure_only' && !isDiagnosticCaptureId(archive?.capture_id)) return { status: 'invalid_capture_id' }
      const identity = status === 'recorded'
        ? { status, recordId: numericId! } as const
        : { status, recordId: archive!.capture_id as string } as const
      return {
        ...identity,
        submittedDigest: diagnosticArchiveDigest(archive?.submitted_digest),
        errorDigest: diagnosticArchiveDigest(archive?.error_digest),
        ...(typeof archive?.submitted_status === 'string' && { submittedStatus: archive.submitted_status }),
        ...(typeof archive?.error_status === 'string' && { errorStatus: archive.error_status }),
      }
    }
    case 'diagnostics_off':
    case 'inspection_off':
    case 'scope_limited':
    case 'key_excluded':
    case 'write_failed':
    case 'body_unavailable':
    case 'not_reached':
    case 'unavailable':
      return { status }
    default:
      return { status: 'unavailable' }
  }
}

type RequestShapeEvidence =
  | { state: 'observed'; reasoningEffort?: string; toolTypes: [string, number][] }
  | { state: 'absent' | 'incomplete' | 'adapter_input' }

function describeRequestShape(shape?: DiagnosticRecord): RequestShapeEvidence {
  if (!shape) return { state: 'absent' }
  if (shape.inspection !== 'complete') return { state: 'incomplete' }
  return {
    state: 'observed',
    reasoningEffort: diagnosticString(shape.reasoning_effort),
    toolTypes: Object.entries(diagnosticRecord(shape.tool_types) ?? {}).filter(
      (entry): entry is [string, number] => typeof entry[1] === 'number' && Number.isSafeInteger(entry[1]) && entry[1] > 0,
    ),
  }
}

/** Compare observations, not samples, adapter input, or values copied from ingress. */
export function getDiagnosticRequestComparison({ ingress, outbound, requestCapture }: DiagnosticRequestScopes): {
  ingress: RequestShapeEvidence; submitted: RequestShapeEvidence
} {
  let submitted: RequestShapeEvidence
  if (requestCapture === 'adapter_input') submitted = { state: 'adapter_input' }
  else if ((requestCapture === 'decoded_transport' || requestCapture === 'websocket_frame') && outbound) submitted = describeRequestShape(outbound)
  else if (requestCapture === undefined && !outbound) submitted = { state: 'absent' }
  else submitted = { state: 'incomplete' }
  return { ingress: describeRequestShape(ingress), submitted }
}

/** The finalized event can include local/fallback evidence absent from the attempt. */
export function getDiagnosticError(event: DiagnosticRecord): DiagnosticRecord | undefined {
  return diagnosticRecord(event.error) ?? diagnosticRecord(diagnosticRecord(event.attempt)?.error)
}

const messageClassLabels: Record<string, string> = {
  generic_bad_request: '通用错误说明，具体原因未知',
  web_search_requires_higher_reasoning_effort: 'web_search 不能与 reasoning.effort=minimal 同用',
  image_complexity_unsupported: '图像模型不支持该复杂度参数',
  tool_choice_not_declared: '指定的工具选择未在工具列表中声明',
  encrypted_content_rejected: '加密内容无法解密或解码',
  context_length_exceeded: '上下文长度超限',
  previous_response_not_found: '未找到前一响应',
  unsupported_parameter: '参数不受支持',
  missing_required_parameter: '缺少必填参数',
  invalid_json: 'JSON 格式无效',
  rate_limited: '请求受到速率限制',
  insufficient_quota: '额度不足',
  invalid_api_key: 'API Key 无效',
  overloaded: '服务过载',
  timeout: '请求超时',
}

export function diagnosticMessageClassLabel(value: unknown): string | undefined {
  const key = diagnosticString(value)
  return key && Object.prototype.hasOwnProperty.call(messageClassLabels, key) ? messageClassLabels[key] : undefined
}

const transportLabels: Record<string, string> = {
  timeout: '连接超时', canceled: '连接已取消', dns: 'DNS 解析失败', tls: 'TLS 连接失败',
  transport: '连接错误', eof: '连接意外断流', ws_busy_acquire: '网关 WS 连接等待超时',
}

function recordedErrorCode(error?: DiagnosticRecord): string | undefined {
  const code = error?.code_redacted === true ? undefined : diagnosticString(error?.code)
  return code === 'other' ? undefined : code
}

export function diagnosticEventSummary(event: DiagnosticRecord): string | undefined {
  if (event.provider === 'chatgpt_web' && event.error_code === 'upstream_text_reply') return '上游返回文字，未交付图片。'
  const decision = getDispatchDecision(event)
  if (decision) return `${decision.dispatch}：${decision.summary}`
  if (event.stage === 'route_not_found') return `网关未匹配到路由：${[diagnosticString(event.method), diagnosticString(event.route_shape)].filter(Boolean).join(' ') || '路径未采集'}`
  const error = getDiagnosticError(event)
  const message = diagnosticMessageClassLabel(error?.message_class)
  if (message) return `已记录的错误类型：${message}。`
  const code = recordedErrorCode(error)
  if (code) return `已记录的错误代码：${code}。`
  const transport = diagnosticString(diagnosticRecord(event.attempt)?.transport)
  if (transport && Object.prototype.hasOwnProperty.call(transportLabels, transport)) return `${transportLabels[transport]}；不能据此推断上游原因。`
  if (event.schema === 2 && diagnosticString(event.summary)) return diagnosticString(event.summary)
  switch (error?.detail) {
    case 'generic': return '返回了通用错误说明，具体根因未知。'
    case 'size_limit': return '错误详情受大小限制，仅保留安全元数据。'
    case 'unstructured_omitted': return '非结构化错误内容已省略。'
    case 'unavailable': return '没有可用错误详情；不能据此判断上游未提供内容。'
    default: return undefined
  }
}

const errorSourceLabels = new Map([
  ['upstream_http', '上游 HTTP 响应'],
  ['upstream_stream', '上游流'],
  ['upstream_handshake', '上游握手'],
  ['downstream_response', '网关响应'],
  ['websocket_gateway', '网关 WebSocket 响应'],
  ['usage_fallback', '用量日志（不是上游原文）'],
])

export function getDiagnosticFailureEvidence(event: DiagnosticRecord) {
  if (event.provider === 'chatgpt_web' && event.error_code === 'upstream_text_reply') {
    return { summary: '上游返回文字，未交付图片。', sourceLabel: 'ChatGPT Web 上游回复' }
  }
  const error = getDiagnosticError(event)
  const sourceLabel = errorSourceLabels.get(diagnosticString(error?.source) ?? '')
  const classified = diagnosticMessageClassLabel(error?.message_class)
    ?? (error?.message_present === true && error.message_class === 'message_omitted' ? '已记录错误消息；安全摘要不含原文' : undefined)
  const code = recordedErrorCode(error)
  if (classified || code) return { summary: classified ?? `已记录的错误代码：${code}。`, sourceLabel: sourceLabel ?? '未记录' }

  const transport = diagnosticString(diagnosticRecord(event.attempt)?.transport)
  if (transport && Object.prototype.hasOwnProperty.call(transportLabels, transport)) {
    return { summary: transportLabels[transport], sourceLabel: sourceLabel ?? (transport === 'ws_busy_acquire' ? '网关' : '网关到上游的传输') }
  }
  const decision = getDispatchDecision(event)
  if (decision) return { summary: decision.label, sourceLabel: '网关调度' }
  return {
    summary: diagnosticEventSummary(event) ?? '未记录可定位的错误详情',
    sourceLabel: sourceLabel ?? (event.stage === 'route_not_found' || event.stage === 'panic' ? '网关' : '未记录'),
  }
}

export function diagnosticContextSummary(value?: string | null, fallback?: string | null): string {
  const parsed = parseDiagnosticContext(value)
  if (parsed.state === 'oversize') return '诊断上下文超过前端安全读取限制，未展开。'
  if (parsed.state === 'invalid') return '诊断上下文格式无效，无法安全解析。'
  if (parsed.state === 'legacy') return fallback?.trim() ? `${fallback.trim()} · 历史诊断证据未采集` : '历史诊断证据未采集。'
  const summary = diagnosticEventSummary(parsed.event)
  if (summary) return summary
  return fallback?.trim() ? `${fallback.trim()} · 此记录未采集完整诊断证据` : '此记录未采集诊断错误证据。'
}

export function usageUserAgentEvidence(log: { client_user_agent?: string | null; upstream_user_agent?: string | null; upstream_ua_state?: string | null; user_agent_overridden?: boolean; diagnostic_context?: string | null }) {
  const client = log.client_user_agent?.trim() || ''
  const upstream = log.upstream_user_agent?.trim() || ''
  const parsed = parseDiagnosticContext(log.diagnostic_context)
  const state = log.upstream_ua_state ?? (parsed.state === 'valid' ? parsed.event.upstream_ua_state : undefined)
  const upstreamLabel = state === 'explicit_empty' ? '明确无上游 UA'
    : state === 'not_observed' ? '未观测上游 UA'
    : upstream || (state === 'observed' ? '已观测，上游 UA 值未记录' : '历史未采集上游 UA')
  const comparable = Boolean(client && upstream && state !== 'explicit_empty' && state !== 'not_observed')
  return { client, clientLabel: client || '未记录客户端 UA（无法判断是否发送）', upstream, upstreamLabel, comparable, same: comparable && client === upstream, overridden: comparable && log.user_agent_overridden === true }
}

// Only called on the authenticated archive response, never on a usage-list row.
export function readArchivedErrorFields(raw: string) {
  let root: DiagnosticRecord | undefined
  try { root = diagnosticRecord(JSON.parse(raw)) } catch { return undefined }
  if (!root) return undefined
  const response = diagnosticRecord(root.response)
  const error = [response?.error, diagnosticRecord(response?.status_details)?.error, root.error,
    Array.isArray(root.detail) ? root.detail[0] : root.detail, Array.isArray(root.errors) ? root.errors[0] : undefined,
  ].map(diagnosticRecord).find(Boolean) ?? root
  const message = [error.message, error.error_description, error.errorMessage, error.msg, error.detail, error.error, error.title]
    .find((v): v is string => typeof v === 'string' && v.trim() !== '')
  if (!message) return undefined
  return { message, param: diagnosticString(error.param), code: diagnosticString(error.code) }
}

/** These notes describe only the summary, not whether a private archive exists. */
export function diagnosticErrorNotes(error?: DiagnosticRecord): string[] {
  if (!error) return ['未记录结构化错误证据；这不表示上游一定没有提供任何内容。']

  const notes: string[] = []
  const source = diagnosticString(error.source)
  const origin = source === 'downstream_response' || source === 'websocket_gateway' ? '网关'
    : source === 'usage_fallback' ? '用量记录'
      : source === 'upstream_http' || source === 'upstream_stream' || source === 'upstream_handshake' ? '上游' : ''
  const detail = diagnosticString(error.detail)
  const messagePresent = diagnosticBoolean(error.message_present)
  const messageClass = diagnosticString(error.message_class)
  const messageLabel = diagnosticMessageClassLabel(messageClass)
  if (messageLabel) notes.push(`已记录的错误类型：${messageLabel}。`)

  switch (detail) {
    case 'generic':
      notes.push(`${origin}错误说明为通用文本；具体根因当前不可得，不能仅凭 HTTP 状态码判断。`)
      break
    case 'empty':
      notes.push(`${origin}错误响应体为空；没有可供解析的正文。`)
      break
    case 'unavailable':
      notes.push('没有可用的错误详情；这不表示上游一定没有提供任何内容。')
      break
    case 'size_limit':
      notes.push('错误摘要达到大小限制；这不是原始错误体。')
      break
    case 'unstructured_omitted':
      notes.push(`${origin}返回了非结构化内容；此处只列摘要字段。`)
      break
    case 'invalid':
      notes.push('错误详情无法按预期结构解析；请结合安全证据和请求形状排查。')
      break
  }

  if (messagePresent && messageClass === 'message_omitted') {
    notes.push(origin
      ? `${origin}曾提供错误消息。此处是索引摘要，不含消息正文。`
      : '记录表明曾有错误消息（来源未记录），此摘要不含正文。')
  }
  if (diagnosticBoolean(error.code_redacted)) {
    notes.push(`${origin}错误 code 未写入索引摘要，不表示原文没有此字段。`)
  }
  if (diagnosticBoolean(error.type_redacted)) {
    notes.push(`${origin}错误 type 未写入索引摘要，不表示原文没有此字段。`)
  }
  if (diagnosticBoolean(error.param_redacted)) {
    notes.push(`${origin}错误 param 未写入索引摘要，不表示原文没有此字段。`)
  }

  return notes.length > 0 ? notes : ['已记录安全错误元数据；未从该记录推断未保存的上游内容。']
}

export function diagnosticCaptureExplanation(captureStatus?: string): string | undefined {
  switch (captureStatus) {
    case 'partial':
      return '诊断为部分采集；请查看具体缺失、裁剪或不可用标记。'
    case 'adapter_input':
      return '此处仅记录适配器输入，未确认它与最终发送帧一致。'
    case 'body_unavailable':
      return '无法取得独立的请求体读取器，未采集实际出站结构。'
    case 'unsupported_encoding':
      return '请求编码暂不支持结构检查；不代表请求 JSON 无效。'
    case 'decode_error':
      return '诊断读取器无法解码传输内容；不能据此断言客户端 JSON 无效。'
    case 'read_error':
      return '诊断读取未完成，请求结构证据不完整。'
    case 'unavailable':
      return '诊断采集不可用；无法从此记录重建原始请求。'
    case 'size_limit':
      return '诊断因大小限制被截断或省略；仅显示已保存的安全元数据。'
    case 'unstructured_omitted':
      return '非结构化上游内容已省略；这不表示上游没有返回内容。'
    case 'invalid':
      return '已保存的诊断上下文不完整或无效，部分字段可能不可用。'
    default:
      return undefined
  }
}

const candidateLabels: Record<string, string> = {
  group_mismatch: '不在有效分组', channel_mismatch: '渠道不匹配', plan_mismatch: '套餐不匹配',
  account_key_denied: '未授权给此 Key', unauthorized: '鉴权不可用', account_error: '账号异常',
  account_disabled: '账号已停用', dispatch_paused: '已暂停调度', intelligence_paused: '降智保护暂停',
  credential_missing: '缺少凭据', quota_exhausted: '额度耗尽', cooldown: '冷却中',
  egress_unavailable: '出口不可用', concurrency_saturated: '并发已满', request_filter: '请求条件排除',
  model_not_supported: '不支持实际选路模型',
  retry_excluded: '本次重试排除', available: '通过当前检查', unclassified: '未能细分',
}

export function candidateReasonLabel(reason: string): string {
  return Object.prototype.hasOwnProperty.call(candidateLabels, reason) ? candidateLabels[reason] : '未能细分'
}

const dispatchReasons: Record<string, [label: string, action: string]> = {
  no_available_account: ['没有符合条件的可用账号', '结合候选计数，检查账号鉴权、调度状态和账号侧 Key 授权。'],
  queue_full: ['等待队列已满', '检查队列容量和当前负载。'],
  queue_timeout: ['等待可用账号超时', '检查队列等待时间与可用账号并发。'],
  queue_rejected: ['请求被队列拒绝', '检查调度队列状态和准入限制。'],
  quota_exhausted: ['额度耗尽', '检查账号和 Key 的额度以及恢复时间。'],
  scope_budget: ['作用域配额受限', '检查 Key 在有效分组或渠道的配额。'],
  concurrency_saturated: ['可用账号并发已满', '检查账号并发上限和当前负载。'],
  model_not_supported: ['找不到支持实际选路模型的账号', '核对请求模型、实际选路模型和 Key 的本地目录。'],
  response_context_unavailable: ['响应上下文不可用', '检查关联请求记录与续接上下文。'],
  pinned_account_unavailable: ['续接指定的账号不可用', '检查指定账号的状态、授权和路由。'],
  proxy_unavailable: ['代理出口不可用', '检查账号所用代理的状态与连通性。'],
  upstream_pool_exhausted: ['上游候选已用尽', '按请求 ID 查看已记录的尝试，核对上游 HTTP、连接或流错误。'],
}

export function diagnosticIDs(value: unknown): number[] {
  return diagnosticArray(value).filter((id): id is number => typeof id === 'number' && Number.isSafeInteger(id) && id > 0)
}

export function candidateCounts(value: unknown): { code: string; label: string; count: number }[] {
  return Object.entries(diagnosticRecord(value) ?? {}).flatMap(([code, count]) =>
    typeof count === 'number' && Number.isSafeInteger(count) && count > 0
      ? [{ code, label: candidateReasonLabel(code), count }]
      : [],
  ).sort((a, b) => b.count - a.count)
}

export function candidateSamples(value: unknown): { id: number; reason: string }[] {
  return diagnosticArray(value).flatMap((item) => {
    const sample = diagnosticRecord(item)
    const [id] = diagnosticIDs([sample?.account_id])
    const reason = diagnosticString(sample?.reason)
    return id !== undefined && reason ? [{ id, reason }] : []
  }).sort((a, b) => Number(b.reason === 'account_key_denied') - Number(a.reason === 'account_key_denied'))
}

const overflowLabels = new Map<string, string>([
  ['disabled', '未启用'], ['not_attempted', '未尝试'], ['slots_busy', '备用连接也在使用中'],
  ['binding_protected', '备用连接保留给续接请求'], ['capacity', '无可用容量'],
  ['dial_failed', '新建连接失败'], ['lease_failed', '取得读租约失败'],
  ['mixed', '多个槽位受不同原因阻塞'], ['overflow_lane', '已在备用槽，不再扩展'],
])

export function getWSBusyEvidence(event: DiagnosticRecord) {
  const evidence = diagnosticRecord(diagnosticRecord(event.attempt)?.ws_busy)
  if (!evidence) return undefined
  const id = diagnosticString(evidence.connection_id)
  return {
    connection: id && /^[1-9]\d{0,19}$/.test(id) ? id : undefined,
    holder: evidence.holder === 'intelligence_check' ? '降智巡检' : evidence.holder === 'business' ? '业务请求' : '未知',
    overflow: overflowLabels.get(diagnosticString(evidence.overflow) ?? '') ?? '未知',
  }
}

const promptCacheSessionHeaders = new Set(['Session-Id', 'Session_id', 'Conversation-Id', 'Conversation_id', 'Idempotency-Key', 'X-Session-Id', 'X-Session-Affinity'])

export function getPromptCacheDiagnostic(event: DiagnosticRecord) {
  const cache = diagnosticRecord(event.prompt_cache) ?? diagnosticRecord(diagnosticRecord(event.attempt)?.prompt_cache)
  const source = cache?.source
  if (source !== 'header' && source !== 'body' && source !== 'gateway') return undefined
  const header = cache?.header_name
  const fingerprint = cache?.outbound_key_fingerprint
  const observed = cache?.outbound_observed === true
  return {
    source,
    headerName: source === 'header' && typeof header === 'string' && promptCacheSessionHeaders.has(header) ? header : undefined,
    inboundBodyKey: diagnosticBoolean(cache?.inbound_body_key),
    observed,
    fingerprint: observed && typeof fingerprint === 'string' && /^[0-9a-f]{24}$/.test(fingerprint) ? fingerprint : undefined,
  }
}

export function getSelectionReason(event: DiagnosticRecord) {
  const reason = event.selection_reason
  return reason === 'fresh' || reason === 'affinity' || reason === 'continuation' || reason === 'overflow' || reason === 'pinned' || reason === 'retained_http_fallback' ? reason : undefined
}

export function getDispatchDecision(event: DiagnosticRecord) {
  const decision = diagnosticRecord(event.decision)
  const reason = diagnosticString(decision?.reason)
  if (!decision || !reason) return undefined
  const [label, action] = Object.prototype.hasOwnProperty.call(dispatchReasons, reason) ? dispatchReasons[reason] : ['未能细分调度原因', '查看已保存的候选和尝试记录。']
  const attempted = diagnosticBoolean(decision.attempted)
  const counts = candidateCounts(decision.counts)
  const dispatch = attempted === false ? '未派发' : attempted === true ? '已尝试上游' : '未记录是否派发'
  const blockers = counts.filter(({ code }) => code !== 'available')
  const inScope = blockers.filter(({ code }) => !['group_mismatch', 'channel_mismatch', 'plan_mismatch'].includes(code))
  const highlights = inScope.length > 0 ? inScope : blockers
  return {
    decision, attempted, counts, action, dispatch, label,
    summary: reason === 'no_available_account' && highlights.length > 0
      ? highlights.slice(0, 2).map(({ count, label }) => `${count} 个账号${label}`).join('，')
      : label,
  }
}

export function usageDiagnosticStatus(
  log: { status_code: number; diagnostic_context?: string | null; error_message?: string; upstream_error_kind?: string },
  parsed = parseDiagnosticContext(log.diagnostic_context),
) {
  const event = parsed.state === 'valid' ? parsed.event : undefined
  const outcomeStatus = diagnosticNumber(event?.outcome_status)
  const failed = log.status_code >= 400 || (outcomeStatus ?? 0) >= 400
    || event?.outcome === 'failure' || event?.outcome === 'error'
    || Boolean(log.error_message?.trim() || log.upstream_error_kind?.trim())
  if (!failed) {
    if (event && getPromptCacheDiagnostic(event)) return { failed: false as const, hasPromptCache: true as const }
    if (event && getSelectionReason(event)) return { failed: false as const, hasSelection: true as const }
    return { failed: false as const }
  }
  const failure = (label: string) => ({ failed: true as const, label, httpStatus: diagnosticNumber(event?.downstream_http_status) ?? log.status_code })
  if (log.upstream_error_kind === 'ws_busy_acquire' || diagnosticRecord(event?.attempt)?.transport === 'ws_busy_acquire') return failure('网关 WS 连接等待超时')
  if (!event) return failure(parsed.state === 'legacy' ? '历史未采集' : '诊断详情不可读')
  if (event.provider === 'chatgpt_web' && diagnosticString(event.error_code)) return failure('Web 生图失败')
  if (event.stage === 'route_not_found') return failure('网关未匹配到路由')
  if (event.stage === 'panic') return failure('网关内部异常')
  const error = getDiagnosticError(event)
  const decision = getDispatchDecision(event)
  if (decision) return failure(`${decision.dispatch} · ${decision.decision.reason === 'no_available_account' && decision.counts.some(({ code }) => code === 'account_key_denied') ? '无符合授权的可用账号' : decision.label}`)
  const messageLabel = diagnosticMessageClassLabel(error?.message_class)
  if (messageLabel) return failure(messageLabel)
  const transport = diagnosticString(diagnosticRecord(event.attempt)?.transport)
  if (transport && Object.prototype.hasOwnProperty.call(transportLabels, transport)) return failure(transportLabels[transport])
  const stage = diagnosticString(event.stage)
  const source = diagnosticString(error?.source)
  const upstream = stage?.startsWith('upstream') || source?.startsWith('upstream')
  if (upstream) return failure(error?.detail === 'generic' ? '上游未提供可定位原因' : '上游请求失败')
  if (stage === 'dispatch') return failure('调度原因未采集')
  if (source === 'downstream_response' || source === 'websocket_gateway' || stage === 'local' || stage === 'local_or_gateway' || stage === 'websocket_local_or_gateway' || stage === 'authentication') {
    return failure('网关返回错误')
  }
  return failure(stage ? '已记录失败阶段，详见诊断' : '历史诊断证据未采集')
}
