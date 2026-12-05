// Group only a complete, unambiguous retry chain within the retrieved page.
// Request IDs can be supplied by callers, so every row sharing the key/ID
// participates in ambiguity checks, even when that row cannot be grouped.
export interface AttemptGroupRow {
  id: number
  request_id?: string | null
  api_key_id: number
  attempt_index: number
  is_retry_attempt: boolean
  internal_reason?: string | null
  model?: string | null
  endpoint?: string | null
  inbound_endpoint?: string | null
}

export interface UsageAttemptGroup<T> {
  primary: T
  rows: T[]
  key: string
}

export function groupUsageAttempts<T extends AttemptGroupRow>(rows: T[], requestIdDrilldown = false): UsageAttemptGroup<T>[] {
  const singleton = (row: T): UsageAttemptGroup<T> => ({ primary: row, rows: [row], key: `row:${row.id}` })
  if (requestIdDrilldown) return rows.map(singleton)

  const buckets = new Map<string, T[]>()
  for (const row of rows) {
    if (!row.request_id?.trim() || !Number.isSafeInteger(row.api_key_id) || row.api_key_id <= 0) continue
    // Preserve the exact ID; trimming is only used to reject empty IDs.
    const key = JSON.stringify([row.api_key_id, row.request_id])
    const bucket = buckets.get(key) ?? []
    bucket.push(row)
    buckets.set(key, bucket)
  }

  const grouped = new Map<T, UsageAttemptGroup<T>>()
  for (const bucket of buckets.values()) {
    if (bucket.length < 2) continue
    const ordered = [...bucket].sort((a, b) => a.attempt_index - b.attempt_index)
    const first = ordered[0]
    const endpoint = first.inbound_endpoint || first.endpoint || ''
    if (!endpoint || !first.model || new Set(bucket.map((row) => row.id)).size !== bucket.length) continue
    const valid = ordered.every((row, index) =>
      Number.isSafeInteger(row.attempt_index) && row.attempt_index === index + 1 &&
      row.is_retry_attempt === (index < ordered.length - 1) &&
      (!row.internal_reason || row.internal_reason === 'dispatch_terminal_diagnostic') &&
      row.model === first.model && (row.inbound_endpoint || row.endpoint || '') === endpoint,
    )
    if (!valid) continue
    const primary = ordered[ordered.length - 1]
    const group = { primary, rows: bucket, key: `group:${JSON.stringify(bucket.map((row) => row.id).sort((a, b) => a - b))}` }
    for (const row of bucket) grouped.set(row, group)
  }

  const emitted = new Set<UsageAttemptGroup<T>>()
  return rows.flatMap((row) => {
    const group = grouped.get(row)
    if (!group) return [singleton(row)]
    if (emitted.has(group)) return []
    emitted.add(group)
    return [group]
  })
}
