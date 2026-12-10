import test from 'node:test';
import assert from 'node:assert/strict';
import { supportsChatGPTLive, supportsForceFast } from './apiKeyLive.ts';

test('ASB offers Force Fast without exposing Live', () => {
  assert.equal(supportsForceFast('aeon'), true);
  assert.equal(supportsChatGPTLive('aeon'), false);
  for (const channel of ['auto', 'codex']) assert.equal(supportsForceFast(channel), true);
  for (const channel of ['chatgpt_web', 'grok', 'kiro', 'opencode']) assert.equal(supportsForceFast(channel), false);
});
