import assert from 'node:assert/strict'
import test from 'node:test'
import { getAccountFailure } from './accountDiagnosis.ts'

test('distinguishes known upstream rejections from a bare 401', () => {
  assert.deepEqual(getAccountFailure({ status: 'unauthorized', error_message: '上游返回 401: Unauthorized' }), { code: 'authorization_unknown' })
  assert.equal(getAccountFailure({ status: 'unauthorized', error_message: '上游返回 401: account_deactivated' }).code, 'account_deactivated')
  assert.equal(getAccountFailure({ status: 'unauthorized', error_message: '上游返回 401: token_expired' }).code, 'token_expired')
  assert.equal(getAccountFailure({ status: 'error', error_message: '上游返回 403: deactivated_workspace' }).code, 'deactivated_workspace')
  assert.deepEqual(getAccountFailure({ status: 'rate_limited', cooldown_reason: 'rate_limited_7d', error_message: 'old 401' }), { code: 'rate_limited_7d' })
  assert.deepEqual(getAccountFailure({ status: 'quota_paused', quota_pause_window: '5h' }), { code: 'rate_limited_5h' })
  assert.equal(getAccountFailure({ status: 'active', error_message: 'old failure' }), null)
})

test('legacy account error displays a workspace badge and keeps the useful tooltip evidence', () => {
  const error_message = '上游返回 402: {"error":{"code":"deactivated_workspace","message":"Payment Required","param":null,"type":null,"status":402}}'
  assert.deepEqual(getAccountFailure({ status: 'error', error_message }), {
    code: 'deactivated_workspace',
    badgeKey: 'workspace_deactivated',
    detail: 'HTTP 402\ndeactivated_workspace\nPayment Required',
  })
  const linked = getAccountFailure({ status: 'error', error_message: '上游返回: deactivated_workspace（工作区联动，由账号 42 触发）' })
  assert.equal(linked.badgeKey, 'workspace_deactivated')
  assert.match(linked.detail, /由账号 42 触发/)
  const probe = getAccountFailure({ status: 'error', error_message: 'WHAM 用量探针返回 402: {"detail":{"code":"workspace_deactivated"}}' })
  assert.equal(probe.badgeKey, 'workspace_deactivated')
})

test('only explicit evidence gets a specific badge', () => {
  for (const error_message of ['上游返回 402: Payment Required', '上游返回 402: {"error":{"message":"deactivated_workspace"}}', '上游返回 401: {"error":']) {
    assert.equal(getAccountFailure({ status: 'error', error_message }).badgeKey, undefined)
  }
  const tokenError = getAccountFailure({ status: 'unauthorized', error_message: '上游返回 401: token_expired' })
  assert.equal(tokenError.badgeKey, 'token_expired')
})
