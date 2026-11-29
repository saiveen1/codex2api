import { api } from '../api.ts'
import type { AccountRow } from '../types'

export function canOptOutAccountTraining(account: AccountRow & { deleted_at?: string | null }): boolean {
  return account.account_type === 'oauth' && account.status === 'active' && account.enabled === true && !account.locked && !account.deleted_at &&
    !account.openai_responses_api && !account.grok_api && !account.claude_api && !account.kiro_api &&
    !account.opencode_api && !account.antigravity_api && !account.agent_identity
}

const pending = new Set<number>()
const listeners = new Set<() => void>()
export const isTrainingOptOutPending = (id: number) => pending.has(id)
export function subscribeTrainingOptOut(listener: () => void) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}
function notify() { listeners.forEach(listener => listener()) }

export async function optOutAccountTraining(id: number, confirm: () => Promise<boolean>) {
  if (pending.has(id)) return 'busy' as const
  pending.add(id)
  notify()
  try {
    if (!await confirm()) return 'cancelled' as const
    const response = await api.optOutAccountTraining(id)
    if (response?.status !== 'confirmed' && response?.status !== 'submitted') throw new Error('Unexpected response')
    return response.status
  } finally {
    pending.delete(id)
    notify()
  }
}
