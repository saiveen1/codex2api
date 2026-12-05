import assert from 'node:assert/strict'
import test from 'node:test'
import { groupUsageAttempts } from './usageAttemptGroups.ts'

const attempt = (id, index, retry, overrides = {}) => ({
  id, request_id: 'client-id', api_key_id: 7, attempt_index: index,
  is_retry_attempt: retry, model: 'model', endpoint: '/v1/responses', ...overrides,
})

const ids = (groups) => groups.map((group) => group.rows.map((row) => row.id))

test('groups a complete retry chain at its first page position, retaining the terminal outcome', () => {
  const end = attempt(3, 3, false)
  const middle = attempt(2, 2, true, { internal_reason: 'dispatch_terminal_diagnostic' })
  const start = attempt(1, 1, true)
  const other = attempt(9, 1, false, { request_id: 'other' })
  const rows = [end, other, middle, start]
  const groups = groupUsageAttempts(rows)
  assert.deepEqual(ids(groups), [[3, 2, 1], [9]])
  assert.equal(groups[0].primary, end)
  assert.deepEqual(rows, [end, other, middle, start])
  assert.equal(new Set(groups.flatMap((group) => group.rows)).size, rows.length)
})

test('request ID drilldown returns every original row in order', () => {
  const rows = [attempt(2, 2, false), attempt(1, 1, true)]
  assert.deepEqual(ids(groupUsageAttempts(rows, true)), [[2], [1]])
})

test('keys and exact request IDs partition identities; absent identity is not grouped', () => {
  const rows = [attempt(1, 1, true), attempt(2, 2, false),
    attempt(3, 1, true, { api_key_id: 8 }), attempt(4, 2, false, { api_key_id: 8 }),
    attempt(5, 1, true, { api_key_id: 0 }), attempt(6, 2, false, { api_key_id: 0 }),
    attempt(7, 1, true, { request_id: '' }), attempt(8, 2, false, { request_id: '' }),
    attempt(9, 1, true, { request_id: ' client-id' }), attempt(10, 2, false, { request_id: ' client-id' })]
  assert.deepEqual(ids(groupUsageAttempts(rows)), [[1, 2], [3, 4], [5], [6], [7], [8], [9, 10]])
})

test('duplicate ordinals, unrelated successes and malformed rows invalidate the entire identity bucket', () => {
  const valid = [attempt(1, 1, true), attempt(2, 2, false)]
  for (const extra of [
    attempt(3, 1, false), attempt(3, 2, false), attempt(3, 0, false),
    attempt(3, 3, false), attempt(3, 3, true), attempt(1, 3, false),
  ]) {
    assert.deepEqual(ids(groupUsageAttempts([...valid, extra])), [[1], [2], [extra.id]])
  }
})

test('partial, mismatched or non-retry rows remain separate', () => {
  for (const rows of [
    [attempt(2, 2, true), attempt(3, 3, false)],
    [attempt(1, 1, true), attempt(3, 3, false)],
    [attempt(1, 1, false), attempt(2, 2, false)],
    [attempt(1, 1, true), attempt(2, 2, true)],
    [attempt(1, 1, true), attempt(2, 2, false, { model: 'different' })],
    [attempt(1, 1, true), attempt(2, 2, false, { endpoint: '/other' })],
    [attempt(1, 1, true), attempt(2, 2, false, { internal_reason: 'connection_test' })],
    [attempt(1, 1, true, { model: '' }), attempt(2, 2, false, { model: '' })],
  ]) assert.deepEqual(ids(groupUsageAttempts(rows)), rows.map((row) => [row.id]))
})
