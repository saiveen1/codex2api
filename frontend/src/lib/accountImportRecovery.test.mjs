import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { accumulateRecoverySummary, appendImportRecovery, createRecoverySummary } from './accountImportRecovery.ts';

test('JSON formats send explicit default and disabled options; TXT formats omit them', () => {
  for (const format of ['json', 'json_at']) {
    const enabled = new FormData();
    appendImportRecovery(enabled, format);
    assert.equal(enabled.get('enable_auto_recovery'), 'true');
    const disabled = new FormData();
    appendImportRecovery(disabled, format, false);
    assert.equal(disabled.get('enable_auto_recovery'), 'false');
  }
  for (const format of ['txt', 'at_txt']) {
    const form = new FormData();
    appendImportRecovery(form, format, true);
    assert.equal(form.has('enable_auto_recovery'), false);
  }
});

test('counts accumulate across batches and missing or malformed results remain unknown', () => {
  const summary = createRecoverySummary();
  const counts = { recognized: 3, enabled: 2, queued: 1, already_enabled: 1, skipped: 2, failed: 1 };
  accumulateRecoverySummary(summary, counts); // old server has no unverified field
  accumulateRecoverySummary(summary, { ...counts, unverified: 2 });
  accumulateRecoverySummary(summary, undefined);
  accumulateRecoverySummary(summary, { ...counts, failed: undefined });
  assert.deepEqual(summary, { recognized: 6, enabled: 4, queued: 2, already_enabled: 2, skipped: 4, failed: 2, missing: 2, unverified: 2 });
});

test('Accounts connects the option and both response paths', () => {
  const source = readFileSync(new URL('../pages/Accounts.tsx', import.meta.url), 'utf8');
  assert.match(source, /\[importAutoRecovery, setImportAutoRecovery\] = useState\(true\)/);
  assert.match(source, /appendImportRecovery\(formData, format, importAutoRecovery\)/);
  assert.match(source, /event\.type === "complete" && !complete && recoverySummary/);
  assert.match(source, /accumulateRecoverySummary\(recoverySummary, event\.auto_recovery\)/);
  assert.match(source, /accumulateRecoverySummary\(recoverySummary, data\.auto_recovery\)/);
  assert.match(source, /accounts\.importRecoveryUnknown/);
  assert.match(source, /checked=\{importAutoRecovery\}\s+disabled=\{importing\}/);
});
