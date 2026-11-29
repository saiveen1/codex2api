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
