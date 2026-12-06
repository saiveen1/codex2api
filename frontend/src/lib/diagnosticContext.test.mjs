import assert from 'node:assert/strict'
import test from 'node:test'

import {
  DIAGNOSTIC_CONTEXT_MAX_BYTES,
  candidateCounts,
  candidateSamples,
  getDispatchDecision,
  usageDiagnosticStatus,
  diagnosticErrorNotes,
  getDiagnosticError,
  readArchivedErrorFields,
  getDiagnosticFailureEvidence,
  getDiagnosticPromptArchive,
  getDiagnosticRequestComparison,
  getDiagnosticRequestScopes,
  getErrorAttempt,
  getPromptCacheDiagnostic,
  parseDiagnosticContext,
  getUsageResponseTiming,
  getSelectionReason,
  getWSBusyEvidence,
  diagnosticContextSummary,
  diagnosticEventSummary,
  usageUserAgentEvidence,
} from './diagnosticContext.ts'

test('WS busy evidence is attempt-scoped; old or ordinary failures do not imply a detector', () => {
  const log = { status_code: 598, upstream_error_kind: 'ws_busy_acquire' }
  assert.equal(usageDiagnosticStatus(log).label, '网关 WS 连接等待超时')
  assert.notEqual(usageDiagnosticStatus({ ...log, upstream_error_kind: 'transport' }).label, '网关 WS 连接等待超时')
  assert.equal(getWSBusyEvidence({ selection_reason: 'affinity' }), undefined)
  assert.deepEqual(getWSBusyEvidence({ attempt: { ws_busy: { connection_id: '7', holder: 'intelligence_check', overflow: 'binding_protected' } } }),
    { connection: '7', holder: '降智巡检', overflow: '备用连接保留给续接请求' })
  assert.deepEqual(getWSBusyEvidence({ attempt: { ws_busy: { connection_id: 'private/key', holder: 'private', overflow: 'toString' } } }),
    { connection: undefined, holder: '未知', overflow: '未知' })
})

test('diagnostic context safely distinguishes historical, invalid, and oversized values', () => {
  assert.deepEqual(parseDiagnosticContext(), { state: 'legacy' })
  assert.deepEqual(parseDiagnosticContext('not json'), { state: 'invalid', reason: 'invalid_json' })
  assert.deepEqual(parseDiagnosticContext('[]'), { state: 'invalid', reason: 'unexpected_shape' })

  const oversized = parseDiagnosticContext(`{"summary":"${'x'.repeat(DIAGNOSTIC_CONTEXT_MAX_BYTES)}"}`)
  assert.equal(oversized.state, 'oversize')
  if (oversized.state === 'oversize') {
    assert.ok(oversized.bytes > oversized.maxBytes)
  }
})

const retryContext = (fields) => JSON.stringify({ schema: 2, event: 'attempt_outcome', outcome: 'failure', ...fields })

test('first failure can schedule a retry; final failure still displays its actual attempt number', () => {
  assert.deepEqual(getErrorAttempt({
    attempt_index: 1, is_retry_attempt: true,
    diagnostic_context: retryContext({ usage_attempt: 1, retry_scheduled: true }),
  }), { attemptIndex: 1, retryScheduled: true })
  assert.deepEqual(getErrorAttempt({
    attempt_index: 3, is_retry_attempt: false,
    diagnostic_context: retryContext({ usage_attempt: 3, attempt: { index: 5 }, retry_scheduled: false }),
  }), { attemptIndex: 3, retryScheduled: false })
})

test('history preserves only recorded attempt numbers and positive retry flags', () => {
  assert.deepEqual(getErrorAttempt({ attempt_index: 2, is_retry_attempt: false }), { attemptIndex: 2, retryScheduled: undefined })
  for (const attempt_index of [undefined, 0, -1, 1.5, '1']) {
    assert.deepEqual(getErrorAttempt({ attempt_index, is_retry_attempt: true }), { attemptIndex: undefined, retryScheduled: true })
  }
  assert.deepEqual(getErrorAttempt({
    attempt_index: 0, is_retry_attempt: false, diagnostic_context: retryContext({ attempt: { index: 1 } }),
  }), { attemptIndex: undefined, retryScheduled: undefined })
})

test('a retry decision must be a boolean on a matching attempt outcome, not a request-end default', () => {
  for (const context of [
    'invalid JSON', 'x'.repeat(DIAGNOSTIC_CONTEXT_MAX_BYTES + 1),
    retryContext({ event: 'request_end', attempt: { index: 2 }, retry_scheduled: false }),
    retryContext({ schema: 1, usage_attempt: 2, retry_scheduled: false }),
    retryContext({ usage_attempt: 2, retry_scheduled: 'false' }),
    retryContext({ usage_attempt: 1, retry_scheduled: false }),
  ]) {
    assert.deepEqual(getErrorAttempt({ attempt_index: 2, is_retry_attempt: false, diagnostic_context: context }), {
      attemptIndex: 2, retryScheduled: undefined,
    })
  }
})

test('contradictory positive and negative evidence is unknown, but a default false flag is not negative evidence', () => {
  const row = { attempt_index: 2, is_retry_attempt: true }
  assert.deepEqual(getErrorAttempt({
    attempt_index: 0, is_retry_attempt: false, diagnostic_context: retryContext({ retry_scheduled: false }),
  }), { attemptIndex: undefined, retryScheduled: false })
  assert.deepEqual(getErrorAttempt({ ...row, diagnostic_context: retryContext({ usage_attempt: 2, retry_scheduled: false }) }), {
    attemptIndex: 2, retryScheduled: undefined,
  })
  assert.deepEqual(getErrorAttempt({ ...row, diagnostic_context: retryContext({ usage_attempt: 1, retry_scheduled: false }) }), {
    attemptIndex: 2, retryScheduled: true,
  })
  assert.deepEqual(getErrorAttempt({ ...row, is_retry_attempt: false, diagnostic_context: retryContext({ usage_attempt: 2, retry_scheduled: true }) }), {
    attemptIndex: 2, retryScheduled: true,
  })
})

test('usage response timings preserve two samples and never invent historical or missing output', () => {
  const timing = (response_timing) => getUsageResponseTiming(JSON.stringify({ schema: 2, response_timing }))
  assert.deepEqual(timing({ first_frame_ms: 120, first_effective_ms: 360 }), { firstFrameMs: 120, firstEffectiveMs: 360 })
  assert.deepEqual(timing({ first_frame_ms: 1, first_effective_ms: 1 }), { firstFrameMs: 1, firstEffectiveMs: 1 })
  assert.deepEqual(timing({ first_frame_ms: 3 }), { firstFrameMs: 3, firstEffectiveMs: undefined })
  assert.deepEqual(timing({ first_frame_ms: 3, first_effective_ms: 1 }), { firstFrameMs: 3, firstEffectiveMs: undefined })
  assert.equal(timing({ first_frame_ms: '3', first_effective_ms: 5 }), undefined)
  assert.equal(getUsageResponseTiming('{"first_token_ms":20}'), undefined)
  assert.equal(getUsageResponseTiming('malformed'), undefined)
  assert.deepEqual(usageDiagnosticStatus({ status_code: 200, diagnostic_context: '{"schema":2,"response_timing":{"first_frame_ms":1}}' }), { failed: false })
})

test('only observed account selection is displayed, independently of attempt and failure', () => {
  for (const reason of ['fresh', 'affinity', 'continuation', 'overflow', 'pinned', 'retained_http_fallback']) {
    const event = { schema: 2, selection_reason: reason, attempt: { index: 2 } }
    assert.equal(getSelectionReason(event), reason)
    const context = JSON.stringify(event)
    assert.deepEqual(usageDiagnosticStatus({ status_code: 200, diagnostic_context: context }), { failed: false, hasSelection: true })
    assert.equal(usageDiagnosticStatus({ status_code: 503, diagnostic_context: context }).failed, true)
  }
  for (const event of [{ attempt_index: 2 }, { decision: { reason: 'affinity' } }, { selection_reason: 'unknown' }]) {
    assert.equal(getSelectionReason(event), undefined)
    assert.deepEqual(usageDiagnosticStatus({ status_code: 200, diagnostic_context: JSON.stringify(event) }), { failed: false })
  }
});

test('prompt cache diagnostics open for successful requests and reject raw identifiers', () => {
  const fingerprint = 'ab'.repeat(12)
  const cache = { source: 'header', header_name: 'X-Session-Id', inbound_body_key: false, outbound_observed: true, outbound_key_fingerprint: fingerprint }
  assert.deepEqual(getPromptCacheDiagnostic({ prompt_cache: cache }), { source: 'header', headerName: 'X-Session-Id', inboundBodyKey: false, observed: true, fingerprint })
  assert.deepEqual(getPromptCacheDiagnostic({ attempt: { prompt_cache: { ...cache, source: 'body' } } }), { source: 'body', headerName: undefined, inboundBodyKey: false, observed: true, fingerprint })
  assert.deepEqual(getPromptCacheDiagnostic({ prompt_cache: { ...cache, header_name: undefined, outbound_observed: false } }), { source: 'header', headerName: undefined, inboundBodyKey: false, observed: false, fingerprint: undefined })
  assert.equal(getPromptCacheDiagnostic({ prompt_cache: { ...cache, header_name: 'Authorization' } }).headerName, undefined)
  assert.equal(getPromptCacheDiagnostic({ prompt_cache: { ...cache, header_name: 'raw-session-id' } }).headerName, undefined)
  assert.equal(getPromptCacheDiagnostic({ prompt_cache: { ...cache, outbound_key_fingerprint: 'raw-session-id' } }).fingerprint, undefined)
  assert.equal(getPromptCacheDiagnostic({ prompt_cache: { ...cache, source: 'unknown' } }), undefined)
  assert.deepEqual(usageDiagnosticStatus({ status_code: 200, diagnostic_context: JSON.stringify({ prompt_cache: cache }) }), { failed: false, hasPromptCache: true })
})

test('reads actual message, param and code from archived envelopes, never from echoed input', () => {
  const error = { message: '  Unsupported MIME type.\nUse a supported type.  ', param: 'input[0].content[1].file_data', code: 'invalid_value' }
  for (const envelope of [{ response: { error } }, { error }, { response: { status_details: { error } } }, { detail: [{ msg: error.message, param: error.param, code: error.code }] }]) {
    assert.deepEqual(readArchivedErrorFields(JSON.stringify(envelope)), error)
  }
  for (const raw of ['not JSON', '{', 'null', JSON.stringify({ input: [error] })]) assert.equal(readArchivedErrorFields(raw), undefined)
})

test('generic, omitted, and unavailable evidence retain their distinct meanings', () => {
  assert.match(
    diagnosticErrorNotes({ detail: 'generic' }).join('\n'),
    /具体根因当前不可得.*不能仅凭 HTTP 状态码判断/,
  )
  assert.match(
    diagnosticErrorNotes({ source: 'upstream_http', detail: 'generic', message_present: true, message_class: 'message_omitted' }).join('\n'),
    /上游曾提供错误消息.*索引摘要/,
  )
  assert.match(
    diagnosticErrorNotes({ detail: 'unavailable' }).join('\n'),
    /不表示上游一定没有提供任何内容/,
  )
  assert.match(
    diagnosticErrorNotes({ code_redacted: true }).join('\n'),
    /code 未写入索引摘要/,
  )
})

test('diagnostic request scopes preserve ingress and outbound distinction', () => {
  const event = {
    request: { fingerprint: 'ingress-fingerprint', messages: 2 },
    attempt: {
      request_capture: 'captured',
      request: { fingerprint: 'outbound-fingerprint', messages: 1, bytes: 128 },
    },
  }
  const scopes = getDiagnosticRequestScopes(event)
  assert.equal(scopes.ingress?.fingerprint, 'ingress-fingerprint')
  assert.equal(scopes.outbound?.fingerprint, 'outbound-fingerprint')
  assert.notEqual(scopes.ingress, scopes.outbound)
  assert.equal(scopes.requestCapture, 'captured')
})

test('prompt archive lookup requires explicit recorded status and a positive safe integer ID', () => {
  const archive = (prompt_archive) => getDiagnosticPromptArchive(parseDiagnosticContext(JSON.stringify({ schema: 2, prompt_archive })))
  assert.deepEqual(getDiagnosticPromptArchive(parseDiagnosticContext()), { status: 'legacy' })
  assert.deepEqual(getDiagnosticPromptArchive(parseDiagnosticContext('invalid')), { status: 'unavailable' })
  assert.deepEqual(archive(undefined), { status: 'legacy' })
  for (const invalid of [null, {}, { status: 'constructor', record_id: 7 }]) {
    assert.deepEqual(archive(invalid), { status: 'unavailable' })
  }
  for (const status of ['inspection_off', 'scope_limited', 'key_excluded', 'write_failed', 'body_unavailable', 'not_reached', 'unavailable']) {
    assert.deepEqual(archive({ status, record_id: 7 }), { status })
  }
  for (const record_id of [undefined, null, 0, -1, 1.5, '7', Number.MAX_SAFE_INTEGER + 1]) {
    assert.deepEqual(archive({ status: 'recorded', record_id }), { status: 'invalid_record_id' })
  }
  assert.deepEqual(archive({ status: 'recorded', record_id: 7 }), { status: 'recorded', recordId: 7, submittedDigest: undefined, errorDigest: undefined })
})

test('failure-only receipts require a canonical UUID and preserve attempt evidence', () => {
  const capture_id = '12345678-1234-4abc-8def-123456789abc'
  const digest = 'a'.repeat(64)
  const archive = prompt_archive => getDiagnosticPromptArchive(parseDiagnosticContext(JSON.stringify({ prompt_archive })))
  assert.deepEqual(archive({ status: 'failure_only', capture_id, submitted_digest: digest, error_digest: digest, submitted_status: 'partial', error_status: 'transport_prefix' }), {
    status: 'failure_only', recordId: capture_id, submittedDigest: digest, errorDigest: digest, submittedStatus: 'partial', errorStatus: 'transport_prefix',
  })
  for (const invalid of [undefined, 123, '', capture_id.toUpperCase(), `${capture_id}\n`, ` ${capture_id}`, `${capture_id}/../41`, '41']) {
    assert.deepEqual(archive({ status: 'failure_only', capture_id: invalid, record_id: 41 }), { status: 'invalid_capture_id' })
  }
  assert.deepEqual(archive({ status: 'diagnostics_off', record_id: 41, capture_id }), { status: 'diagnostics_off' })
  assert.deepEqual(archive({ status: 'recorded', record_id: 41, capture_id }), { status: 'recorded', recordId: 41, submittedDigest: undefined, errorDigest: undefined })
})

test('only exact SHA-256 digests from the archive identify submitted and error originals', () => {
  const submitted_digest = 'ab01'.repeat(16)
  const error_digest = 'dea0'.repeat(16)
  const archive = (fields) => getDiagnosticPromptArchive(parseDiagnosticContext(JSON.stringify({
    schema: 2, error: { fingerprint: error_digest }, attempt: { request: { fingerprint: submitted_digest } },
    prompt_archive: { status: 'recorded', record_id: 7, ...fields },
  })))
  assert.deepEqual(archive({ submitted_digest, error_digest }), {
    status: 'recorded', recordId: 7, submittedDigest: submitted_digest, errorDigest: error_digest,
  })
  for (const invalid of [undefined, submitted_digest.toUpperCase(), `${submitted_digest}\n`, `${submitted_digest.slice(1)}\n`, 'g'.repeat(64), 123]) {
    assert.deepEqual(archive({ submitted_digest: invalid, error_digest: invalid }), {
      status: 'recorded', recordId: 7, submittedDigest: undefined, errorDigest: undefined,
    })
  }
})

test('reasoning and tools comparison uses observed ingress and this attempt’s complete wire shape only', () => {
  const request = { inspection: 'complete', reasoning_effort: 'minimal', tool_types: { web_search: 1 } }
  const outbound = { inspection: 'complete', reasoning_effort: 'high', tool_types: { function: 2 }, samples_truncated: true }
  const compare = (attempt, ingress = request) => getDiagnosticRequestComparison(getDiagnosticRequestScopes({ request: ingress, attempt }))
  for (const request_capture of ['decoded_transport', 'websocket_frame']) {
    assert.deepEqual(compare({ request_capture, request: outbound }), {
      ingress: { state: 'observed', reasoningEffort: 'minimal', toolTypes: [['web_search', 1]] },
      submitted: { state: 'observed', reasoningEffort: 'high', toolTypes: [['function', 2]] },
    })
  }
  assert.deepEqual(compare({ request_capture: 'adapter_input', request: outbound }).submitted, { state: 'adapter_input' })
  for (const attempt of [
    { request: outbound }, { request_capture: 'captured', request: outbound }, { request_capture: 'read_error' },
    { request_capture: 'websocket_frame' }, { request_capture: 'decoded_transport', request: { ...outbound, inspection: 'item_limit' } },
  ]) {
    assert.deepEqual(compare(attempt).submitted, { state: 'incomplete' })
  }
  assert.deepEqual(compare(undefined).submitted, { state: 'absent' })
  assert.deepEqual(compare(undefined, { inspection: 'invalid_json' }).ingress, { state: 'incomplete' })
  assert.deepEqual(compare({ request_capture: 'decoded_transport', request: { inspection: 'complete' } }).submitted, {
    state: 'observed', reasoningEffort: undefined, toolTypes: [],
  })
})

test('primary error labels the source of recorded evidence without guessing the upstream cause', () => {
  const error = { source: 'upstream_stream', message_class: 'web_search_requires_higher_reasoning_effort' }
  assert.deepEqual(getDiagnosticFailureEvidence({ error, decision: { reason: 'upstream_pool_exhausted' } }), {
    summary: 'web_search 不能与 reasoning.effort=minimal 同用', sourceLabel: '上游流',
  })
  assert.deepEqual(getDiagnosticFailureEvidence({ error: { source: 'usage_fallback', detail: 'generic' }, stage: 'upstream_stream' }), {
    summary: '返回了通用错误说明，具体根因未知。', sourceLabel: '用量日志（不是上游原文）',
  })
  const omitted = { message_present: true, message_class: 'message_omitted' }
  assert.equal(getDiagnosticFailureEvidence({ error: omitted, stage: 'upstream_stream' }).sourceLabel, '未记录')
  assert.match(diagnosticErrorNotes(omitted).join('\n'), /来源未记录/)
})

test('final event evidence wins over incomplete attempt evidence', () => {
  const event = {
    attempt: { error: { detail: 'unavailable' } },
    error: { detail: 'structured', source: 'downstream_response', message_present: true, message_class: 'message_omitted' },
  }
  assert.equal(getDiagnosticError(event), event.error)
  assert.match(diagnosticErrorNotes(getDiagnosticError(event)).join('\n'), /网关曾提供错误消息/)
  assert.equal(getDiagnosticError({ attempt: event.attempt }), event.attempt.error)
})

test('dispatch evidence separates Team authorization from authentication and never guesses missing fields', () => {
  const decision = {
    reason: 'no_available_account', scoped: 29, has_candidate: false, attempted: false,
    counts: { unauthorized: 28, account_key_denied: 1, cooldown: -1, concurrency_saturated: '10' },
    samples: [{ account_id: 11, reason: 'unauthorized' }, { account_id: 99, reason: 'account_key_denied' }, { account_id: -3, reason: 'available' }],
  }
  const result = getDispatchDecision({ decision })
  assert.equal(result.summary, '28 个账号鉴权不可用，1 个账号未授权给此 Key')
  assert.equal(result.dispatch, '未派发')
  assert.equal(getDispatchDecision({ decision: { ...decision, counts: { ...decision.counts, group_mismatch: 300 } } }).summary, result.summary)
  assert.equal(result.decision.has_candidate, false)
  assert.deepEqual(candidateCounts(decision.counts).map(({ code }) => code), ['unauthorized', 'account_key_denied'])
  assert.deepEqual(candidateSamples(decision.samples).map(({ id }) => id), [99, 11])
  assert.equal(getDispatchDecision({ decision: { reason: 'constructor' } }).label, '未能细分调度原因')
  assert.equal(getDispatchDecision({ decision: {} }), undefined)
})

test('status reasons distinguish gateway decisions, generic upstream failures, SSE HTTP 200 and history', () => {
  const row = (status_code, event) => ({ status_code, diagnostic_context: JSON.stringify(event) })
  assert.deepEqual(usageDiagnosticStatus(row(503)), { failed: true, label: '历史未采集', httpStatus: 503 })
  assert.equal(usageDiagnosticStatus(row(503, { stage: 'dispatch', decision: { reason: 'queue_full', attempted: false } })).label, '未派发 · 等待队列已满')
  assert.equal(usageDiagnosticStatus(row(429, { stage: 'dispatch', decision: { reason: 'quota_exhausted', attempted: false } })).label, '未派发 · 额度耗尽')
  assert.deepEqual(usageDiagnosticStatus(row(200, { stage: 'upstream_stream', downstream_http_status: 200, outcome_status: 503, error: { source: 'upstream_stream', detail: 'generic' } })), { failed: true, label: '上游未提供可定位原因', httpStatus: 200 })
  assert.deepEqual(usageDiagnosticStatus(row(200, { outcome: 'success' })), { failed: false })
})

test('safe summaries prefer known evidence and identify selection-only history', () => {
  const historical = JSON.stringify({ selection_reason: 'affinity' })
  assert.match(diagnosticContextSummary(historical), /未采集/)
  assert.match(diagnosticContextSummary(historical, 'legacy error'), /legacy error.*未采集/)
  assert.match(usageDiagnosticStatus({ status_code: 500, diagnostic_context: historical }).label, /未采集/)
  const event = { schema: 2, stage: 'upstream_http', summary: 'safe summary', error: { detail: 'structured', message_class: 'context_length_exceeded' } }
  assert.match(diagnosticContextSummary(JSON.stringify(event), 'unsafe fallback'), /上下文长度超限/)
  assert.match(diagnosticErrorNotes(event.error).join(' '), /上下文长度超限/)
  assert.equal(usageDiagnosticStatus({ status_code: 400, diagnostic_context: JSON.stringify(event) }).label, '上下文长度超限')
  assert.match(diagnosticEventSummary({ schema: 2, stage: 'upstream_transport', attempt: { transport: 'tls' } }), /TLS/)
  assert.equal(diagnosticContextSummary(JSON.stringify({ schema: 2, summary: 'safe summary' }), 'fallback'), 'safe summary')
  assert.match(diagnosticContextSummary('invalid'), /无效/)
  assert.match(diagnosticEventSummary({ schema: 2, error: { code: 'invalid_request_error', message_class: 'web_search_requires_higher_reasoning_effort' } }), /web_search.*minimal/)
  assert.match(diagnosticEventSummary({ schema: 2, stage: 'route_not_found', method: 'GET', route_shape: '/v1/usage' }), /GET \/v1\/usage/)
})

test('UA display distinguishes client empty, explicit upstream empty, unobserved and history', () => {
  const base = { client_user_agent: '', upstream_user_agent: '' }
  assert.match(usageUserAgentEvidence(base).clientLabel, /无法判断是否发送/)
  assert.match(usageUserAgentEvidence({}).clientLabel, /无法判断是否发送/)
  assert.equal(usageUserAgentEvidence(base).upstreamLabel, '历史未采集上游 UA')
  assert.equal(usageUserAgentEvidence({ ...base, upstream_ua_state: 'explicit_empty' }).upstreamLabel, '明确无上游 UA')
  assert.equal(usageUserAgentEvidence({ ...base, upstream_ua_state: 'not_observed' }).upstreamLabel, '未观测上游 UA')
  assert.equal(usageUserAgentEvidence({ ...base, upstream_ua_state: 'observed' }).upstreamLabel, '已观测，上游 UA 值未记录')
  assert.equal(usageUserAgentEvidence({ client_user_agent: 'C', upstream_user_agent: '', user_agent_overridden: true }).overridden, false)
  assert.equal(usageUserAgentEvidence({ client_user_agent: 'C', upstream_user_agent: 'C' }).same, true)
  assert.equal(usageUserAgentEvidence({ client_user_agent: 'C', upstream_user_agent: 'U', upstream_ua_state: 'not_observed' }).comparable, false)
  assert.equal(usageUserAgentEvidence({ ...base, diagnostic_context: JSON.stringify({ upstream_ua_state: 'explicit_empty' }) }).upstreamLabel, '明确无上游 UA')
})
