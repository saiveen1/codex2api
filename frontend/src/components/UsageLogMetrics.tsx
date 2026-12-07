import { createLucideIcon, DatabaseZap } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { getUsageResponseTiming } from '../lib/diagnosticContext'
import { cn } from '../lib/utils'
import { getUsageTokenBreakdown } from '../lib/usageTokenDisplay'
import { formatUsageNumber as formatTokens } from '../lib/usageFormat'
import { computeOutputTokensPerSec, durationTone, firstTokenTone, formatLatencyMs, formatTokensPerSec, hasMeasuredDuration } from '../lib/usageTiming'
import { Badge } from './ui/badge'
import UsageTimingBadge from './UsageTimingBadge'

type UsageMetricLog = {
  channel?: string
  status_code: number
  input_tokens: number
  output_tokens: number
  completion_tokens?: number
  cached_tokens: number
  cache_write_5m_tokens?: number
  cache_write_1h_tokens?: number
  duration_ms: number
  first_token_ms: number
  upstream_round_duration_ms?: number
  upstream_first_content_ms?: number
  upstream_round_index?: number
  hidden_continuation_round?: boolean
  diagnostic_context?: string
  upstream_connect_ms?: number
  upstream_sent_ms?: number
  upstream_header_ms?: number
  upstream_first_token_ms?: number
}

type TimingPhase = { key: string; ms: number }

/**
 * 把上游 HTTP 分段时间点（相对发出请求的累计毫秒，0=未观测）换算成首字前的各段耗时。
 * 四个时间点同一起点、同一轮请求；不能拿 first_token_ms 去减，它的起点更早，
 * 续想时还可能来自另一轮。没有响应头时间点（WS、旧数据、未走 HTTP）时返回空数组。
 */
function upstreamTimingPhases(log: UsageMetricLog): TimingPhase[] {
  const connect = log.upstream_connect_ms || 0
  const sent = log.upstream_sent_ms || 0
  const header = log.upstream_header_ms || 0
  const firstToken = log.upstream_first_token_ms || 0
  if (header <= 0) return []
  const phases: TimingPhase[] = []
  if (connect > 0) phases.push({ key: 'usage.timingPhaseConnect', ms: connect })
  // 没观测到建连时（uTLS 传输不触发），建连耗时混在这一段里，标签要说清楚。
  if (sent > 0) {
    phases.push({
      key: connect > 0 ? 'usage.timingPhaseUpload' : 'usage.timingPhaseConnectUpload',
      ms: Math.max(sent - connect, 0),
    })
  }
  phases.push({ key: 'usage.timingPhaseWaitHeader', ms: Math.max(header - Math.max(sent, connect), 0) })
  if (firstToken >= header) phases.push({ key: 'usage.timingPhaseUpstream', ms: firstToken - header })
  return phases
}

const usageTableNumClass = 'font-sans text-[12.5px] font-medium tabular-nums tracking-[-0.01em]'

// 缓存写入图标:取 Lucide (ISC) 的 database-plus,与读取用的 DatabaseZap 成对。
// 锁定的 lucide-react 1.0.1 还没收录它,升级前在这里按同一路径注册。
const DatabasePlus = createLucideIcon('database-plus', [
  ['path', { d: 'M19 16v6', key: 'tddt3s' }],
  ['path', { d: 'M21 12.536V5', key: 'zeza6i' }],
  ['path', { d: 'M22 19h-6', key: 'vcuq98' }],
  ['path', { d: 'M3 12A9 3 0 0 0 15.1824 14.8061', key: 'ukc3b1' }],
  ['path', { d: 'M3 5V19A9 3 0 0 0 13.318 21.968', key: '1lyu4j' }],
  ['ellipse', { cx: '12', cy: '5', rx: '9', ry: '3', key: 'msslwz' }],
])

export function UsageInputTokenCount({ log }: { log: UsageMetricLog }) {
  const { t } = useTranslation()
  const tokens = getUsageTokenBreakdown(log)
  const title = tokens.isClaude
    ? t('usage.claudeInputTooltip', {
      input: formatTokens(tokens.inputTokens, true),
      total: formatTokens(tokens.totalInputTokens, true),
      read: formatTokens(tokens.cacheReadTokens, true),
      write: formatTokens(tokens.cacheWriteTokens, true),
    })
    : `${t('usage.inputTokens')}: ${formatTokens(tokens.inputTokens, true)}`

  return (
    <span className="inline-flex items-baseline gap-0.5 text-sky-600 dark:text-sky-400" title={title}>
      <span className="text-[11px] opacity-65">↓</span>
      <span>{formatTokens(tokens.inputTokens, true)}</span>
    </span>
  )
}

export function UsageCacheBadges({ log, align = 'end' }: { log: UsageMetricLog; align?: 'start' | 'end' }) {
  const { t } = useTranslation()
  const tokens = getUsageTokenBreakdown(log)
  if (tokens.cacheReadTokens === 0 && tokens.cacheWriteTokens === 0) {
    return <span className={`${usageTableNumClass} text-muted-foreground/45`}>—</span>
  }
  const readTitle = t('usage.cacheReadTooltip', { tokens: formatTokens(tokens.cacheReadTokens, true) })
  const writeTitle = t('usage.cacheCreateTooltip', {
    tokens: formatTokens(tokens.cacheWriteTokens, true),
    m5: formatTokens(tokens.cacheWrite5mTokens, true),
    h1: formatTokens(tokens.cacheWrite1hTokens, true),
  })

  // 读/写两枚徽章横排(空间不够再换行),不再竖着堆叠把整行撑高
  return (
    <div className={cn('flex flex-wrap items-center gap-1', align === 'start' ? 'justify-start' : 'justify-end')}>
      {tokens.cacheReadTokens > 0 && (
        <span
          title={readTitle}
          aria-label={readTitle}
          className="inline-flex h-[22px] items-center gap-1 rounded-md bg-violet-500/[0.08] px-1.5 font-sans text-[11.5px] font-medium tabular-nums text-violet-700 ring-1 ring-inset ring-violet-500/15 dark:bg-violet-500/15 dark:text-violet-300 dark:ring-violet-400/20"
        >
          <DatabaseZap className="size-3 shrink-0 opacity-80" aria-hidden="true" />
          {formatTokens(tokens.cacheReadTokens, true)}
        </span>
      )}
      {tokens.cacheWriteTokens > 0 && (
        <span
          title={writeTitle}
          aria-label={writeTitle}
          className="inline-flex h-[22px] items-center gap-1 rounded-md bg-amber-500/[0.09] px-1.5 font-sans text-[11.5px] font-medium tabular-nums text-amber-700 ring-1 ring-inset ring-amber-500/20 dark:bg-amber-500/15 dark:text-amber-300 dark:ring-amber-400/20"
        >
          <DatabasePlus className="size-3 shrink-0 opacity-80" aria-hidden="true" />
          {formatTokens(tokens.cacheWriteTokens, true)}
        </span>
      )}
    </div>
  )
}

function tokensPerSecClassName(value: number): string {
  // Rough bands for visual scan; absolute numbers vary by model.
  if (value >= 80) return 'text-emerald-600 dark:text-emerald-400'
  if (value >= 30) return 'text-foreground'
  if (value >= 10) return 'text-amber-600 dark:text-amber-400'
  return 'text-rose-600 dark:text-rose-400'
}

export function TokensPerSecCell({ log }: { log: UsageMetricLog }) {
  const { t } = useTranslation()
  const value = computeOutputTokensPerSec(log)
  const roundMs = log.upstream_round_duration_ms
  const firstMs = log.upstream_first_content_ms
  const title = [
    value == null ? t(hasMeasuredDuration(roundMs) ? 'usage.roundThroughputUnavailable' : 'usage.roundTimingNotRecorded') : `${value.toFixed(2)} tok/s`,
    hasMeasuredDuration(roundMs) ? `${t('usage.upstreamRoundDuration')}: ${roundMs} ms` : null,
    hasMeasuredDuration(firstMs) ? `${t('usage.upstreamFirstContent')}: ${firstMs} ms` : null,
  ].filter(Boolean).join(' · ')
  const roundIndex = log.upstream_round_index
  const hiddenLabel = log.hidden_continuation_round
    ? (typeof roundIndex === 'number' && Number.isInteger(roundIndex) && roundIndex > 0
      ? t('usage.hiddenContinuationRound', { count: roundIndex })
      : t('usage.hiddenContinuation'))
    : null
  return (
    <span className="inline-flex flex-wrap items-center gap-1" title={title}>
      <span className={`${usageTableNumClass} ${value == null ? 'text-muted-foreground/45' : tokensPerSecClassName(value)}`}>
        {value == null ? '—' : <>{formatTokensPerSec(value)}<span className="ml-0.5 text-[10.5px] font-normal text-muted-foreground/75">tok/s</span></>}
      </span>
      {hiddenLabel && <Badge variant="outline" className="text-[11px]">{hiddenLabel}</Badge>}
    </span>
  )
}

/** Same-round response timings in compact badges; legacy first token stays distinct. */
export function TimingCell({ log }: { log: UsageMetricLog }) {
  const { t } = useTranslation()
  const firstMs = log.first_token_ms || 0
  const durationMs = log.duration_ms || 0
  const responseTiming = getUsageResponseTiming(log.diagnostic_context)
  const phases = upstreamTimingPhases(log)
  if (!responseTiming && firstMs <= 0 && durationMs <= 0 && phases.length === 0) {
    return <span className={`${usageTableNumClass} text-muted-foreground/45`}>—</span>
  }

  const legacyLabel = t('usage.timingFirst')
  const durationLabel = t('usage.timingDuration')
  const firstSamples = responseTiming ? [
    { label: t('usage.timingFirstFrame', { defaultValue: 'First frame' }), ms: responseTiming.firstFrameMs },
    { label: t('usage.timingFirstEffective', { defaultValue: 'First output' }), ms: responseTiming.firstEffectiveMs ?? 0 },
  ].filter(({ ms }) => ms > 0) : [{ label: legacyLabel, ms: firstMs }]
  const summary = [
    ...firstSamples.filter(({ ms }) => ms > 0).map(({ label, ms }) => `${label}: ${ms} ms`),
    responseTiming && firstMs > 0 ? `${legacyLabel}: ${firstMs} ms` : null,
    durationMs > 0 ? `${durationLabel}: ${formatLatencyMs(durationMs)}` : null,
  ].filter(Boolean).join(' · ')
  const phaseLines = phases.map((phase) => `  ${t(phase.key)}: ${phase.ms > 0 ? formatLatencyMs(phase.ms) : '<1ms'}`)
  const title = [summary, ...phaseLines].filter(Boolean).join('\n')

  return (
    <div className="inline-flex flex-wrap items-center gap-1" title={title || undefined}>
      {firstSamples.map(({ label, ms }) => (
        <UsageTimingBadge key={label} kind="first" label={label} value={formatLatencyMs(ms)} tone={firstTokenTone(ms)} />
      ))}
      <UsageTimingBadge
        kind="duration"
        label={durationLabel}
        value={formatLatencyMs(durationMs)}
        tone={durationTone(durationMs)}
      />
    </div>
  )
}
