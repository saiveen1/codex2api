import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { canOptOutAccountTraining, isNativeTrainingOptOutAccount, isTrainingOptOutPending, optOutAccountTraining, subscribeTrainingOptOut } from './accountTrainingOptOut.ts'

const account = { id: 42, account_type: 'oauth', status: 'active', enabled: true }

test('only native Codex OAuth, not deleted or other providers', () => {
  assert.equal(canOptOutAccountTraining(account), true)
  for (const override of [
    { account_type: 'relay' }, { account_type: 'api_key' }, { account_type: undefined },
    { status: 'deleted' }, { status: 'cooldown' }, { status: 'unauthorized' },
    { enabled: false }, { locked: true }, { deleted_at: '2026-01-01' }, { agent_identity: true },
    ...['openai_responses_api', 'grok_api', 'claude_api', 'kiro_api', 'opencode_api', 'antigravity_api'].map(key => ({ [key]: true })),
  ]) assert.equal(canOptOutAccountTraining({ ...account, ...override }), false, JSON.stringify(override))
  assert.equal(isNativeTrainingOptOutAccount({ ...account, enabled: false, locked: true }), true)
  assert.equal(isNativeTrainingOptOutAccount({ ...account, openai_responses_api: true }), false)
})

test('confirmation gates the POST; duplicate requests are blocked and outcomes stay distinct', async t => {
  for (const [key, value] of Object.entries({ localStorage: { getItem: () => 'test-key' }, window: new EventTarget() })) {
    const original = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { configurable: true, value })
    t.after(() => original ? Object.defineProperty(globalThis, key, original) : delete globalThis[key])
  }
  const calls = []
  let response = Response.json({ status: 'confirmed' })
  t.mock.method(globalThis, 'fetch', async (url, init) => { calls.push([url, init]); return response })
  const changes = []
  const unsubscribe = subscribeTrainingOptOut(() => changes.push(isTrainingOptOutPending(42)))
  t.after(unsubscribe)
  assert.equal(calls.length, 0)
  assert.equal(await optOutAccountTraining(42, async () => false), 'cancelled')
  assert.equal(calls.length, 0)
  let decide
  const first = optOutAccountTraining(42, () => new Promise(resolve => { decide = resolve }))
  assert.equal(isTrainingOptOutPending(42), true)
  assert.equal(await optOutAccountTraining(42, async () => { throw new Error('duplicate confirm') }), 'busy')
  assert.equal(calls.length, 0)
  decide(true)
  assert.equal(await first, 'confirmed')
  assert.equal(calls[0][0], '/api/admin/accounts/42/training-opt-out')
  assert.equal(calls[0][1].method, 'POST')
  assert.deepEqual(JSON.parse(calls[0][1].body), { confirmed: true })
  assert.equal(calls[0][1].headers.get('Content-Type'), 'application/json')
  assert.equal(calls[0][1].headers.get('X-Admin-Key'), 'test-key')
  response = Response.json({ status: 'submitted' })
  assert.equal(await optOutAccountTraining(42, async () => true), 'submitted')
  response = Response.json({ error: 'upstream refused' }, { status: 502 })
  await assert.rejects(optOutAccountTraining(42, async () => true), /upstream refused/)
  response = Response.json({ status: 'unknown' })
  await assert.rejects(optOutAccountTraining(42, async () => true), /Unexpected response/)
  response = Response.json({ error: 'failed' })
  await assert.rejects(optOutAccountTraining(42, async () => true), /Unexpected response/)
  let finishRequest
  t.mock.method(globalThis, 'fetch', async () => new Promise(resolve => { finishRequest = resolve }))
  const inFlight = optOutAccountTraining(42, async () => true)
  await Promise.resolve()
  assert.equal(isTrainingOptOutPending(42), true)
  assert.equal(await optOutAccountTraining(42, async () => true), 'busy')
  finishRequest(Response.json({ status: 'submitted' }))
  assert.equal(await inFlight, 'submitted')
  assert.equal(isTrainingOptOutPending(42), false)
  assert.deepEqual(changes, [true, false, true, false, true, false, true, false, true, false, true, false, true, false])
})

test('row actions use the privacy icon and detail only displays the receipt', async () => {
  const page = await readFile(new URL('../pages/Accounts.tsx', import.meta.url), 'utf8')
  const badge = await readFile(new URL('../components/AccountTrainingOptOutBadge.tsx', import.meta.url), 'utf8')
  assert.match(page, /canOptOutAccountTraining\(account\)[\s\S]*?key: "training-opt-out",[\s\S]*?icon: <EyeOff[^>]+\/>[\s\S]*?onSelect: onTrainingOptOut/)
  assert.match(page, /providerSlot=\{detailAccount \? <AccountTrainingOptOutBadge account=\{detailAccount\}/)
  assert.match(page, /if \(status === "confirmed"\) showToast\(text.confirmed\)/)
  assert.match(page, /if \(status === "submitted"\) showToast\(text.submitted, "info"/)
  assert.match(page, /void refreshAccountRow\(account.id\)/)
  assert.match(badge, /status === 'confirmed' \? text.confirmedBadge : status === 'submitted' \? text.submittedBadge : text.unknownBadge/)
  assert.doesNotMatch(badge, /<button|<Button/)
  for (const phrase of ['曾确认关闭', '关闭待确认', '训练共享：未知', '数据控制', '資料控制', 'Data Controls', '不会删除历史数据', '不會刪除歷史資料', 'does not delete historical data']) assert.ok(badge.includes(phrase), phrase)
})
