export type Problem = { code?: string; message?: string; source?: string; action?: string; retryable?: boolean; retry_after?: number; uncertain?: boolean }
export type Account = { identifier: string; password: string; totp_secret: string; proxy?: string | Record<string, unknown>; runtime_proxy?: string }
export type GatewayInput = { source_text?: string; accounts?: Account[]; options: Record<string, string>; group_ids: number[]; save_credentials: boolean; pause_auto_detection: boolean; runtime_proxy?: string; request_id?: string; recovery_account_id?: number; retry_of?: { job_id: string; line: number } }
export function parseMaterial(source: string, format: 'txt' | 'json'): Account[] {
  if (new TextEncoder().encode(source).length > 1048576) throw new Error('Input exceeds 1 MiB')
  const text = source.replace(/^\uFEFF/, '')
  let accounts: Account[]
  if (format === 'json') {
    let value: unknown
    try { value = JSON.parse(text) } catch { throw new Error('Invalid JSON account array') }
    if (!Array.isArray(value)) throw new Error('JSON must be an account array')
    accounts = value.map((a: unknown, i: number) => {
      if (!a || typeof a !== 'object') throw new Error(`Invalid account ${i + 1}`)
      const row = a as Record<string, unknown>
      if (Object.keys(row).some(key => !['identifier', 'password', 'totp_secret', 'proxy', 'runtime_proxy'].includes(key))) throw new Error(`Unknown field in account ${i + 1}`)
      const proxy = row.proxy
      if (typeof row.identifier !== 'string' || typeof row.password !== 'string' || typeof row.totp_secret !== 'string' || (row.runtime_proxy !== undefined && typeof row.runtime_proxy !== 'string') || (proxy != null && typeof proxy !== 'string' && (typeof proxy !== 'object' || Array.isArray(proxy)))) throw new Error(`Invalid account ${i + 1}`)
      return { identifier: row.identifier, password: row.password, totp_secret: row.totp_secret, ...(proxy ? { proxy: proxy as Account['proxy'] } : {}), ...(row.runtime_proxy ? { runtime_proxy: row.runtime_proxy as string } : {}) }
    })
  } else {
    accounts = text.split(/\r?\n/).filter(line => line.trim() !== '').map((line, i) => {
      const parts = line.split('----')
      if (parts.length !== 3) throw new Error(`Invalid line ${i + 1}; use JSON if the password contains ----`)
      return { identifier: parts[0], password: parts[1], totp_secret: parts[2] }
    })
  }
  if (!accounts.length || accounts.length > 100) throw new Error('Provide 1–100 accounts')
  return accounts
}
// Select from the original material, not parsed accounts that omit empty fields.
export function filterMaterial(source: string, format: 'txt' | 'json', keep: (identifier: string) => boolean): string {
  const accounts = parseMaterial(source, format)
  const text = source.replace(/^\uFEFF/, '')
  if (format === 'json') {
    const rows = (JSON.parse(text) as unknown[]).filter((_, i) => keep(accounts[i].identifier.trim().toLowerCase()))
    return rows.length ? JSON.stringify(rows, null, 2) : ''
  }
  return text.split(/(?<=\n)/).filter(line => line.trim() && keep(line.split('----')[0].trim().toLowerCase())).join('')
}

export function previewMatches(preview: { revision: number } | null, revision: number): boolean {
  return preview !== null && preview.revision === revision
}
export function createSubmission(input: GatewayInput, id: string): GatewayInput {
  return { ...input, request_id: id }
}

// Key selections by normalized identity so reordering rows cannot move a proxy.
export function withAccountRuntimeProxies(accounts: Account[], overrides: Record<string, string>, repairing = false): Account[] {
  return accounts.map(({ runtime_proxy, ...account }) => {
    const key = account.identifier.trim().toLowerCase()
    const selected = repairing ? '' : Object.prototype.hasOwnProperty.call(overrides, key) ? overrides[key] : runtime_proxy ?? ''
    return { ...account, ...(selected ? { runtime_proxy: selected } : {}) }
  })
}

export const pendingRequestStorageKey = 'codex2api:oauth-gateway:pending-request'
// Only the opaque local request ID survives navigation; never the login material.
export function readPendingRequest(): string | null {
  try {
    const id = sessionStorage.getItem(pendingRequestStorageKey)
    return id && /^[A-Za-z0-9_.:-]{1,64}$/.test(id) && id !== '.' && id !== '..' ? id : null
  } catch { return null }
}
export function rememberPendingRequest(id: string): void {
  sessionStorage.setItem(pendingRequestStorageKey, id)
}
export function forgetPendingRequest(): void {
  // A cleanup failure must not turn a confirmed acceptance into a new submission.
  try { sessionStorage.removeItem(pendingRequestStorageKey) } catch { /* A stale ID can still be reconciled on return. */ }
}
