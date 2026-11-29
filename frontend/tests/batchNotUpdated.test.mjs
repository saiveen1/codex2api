import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import vm from 'node:vm';
import ts from 'typescript';

function load(file, modules) {
  const source = readFileSync(new URL(file, import.meta.url), 'utf8');
  const code = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX, esModuleInterop: true } }).outputText;
  const exports = {};
  vm.runInNewContext(code, { exports, require: id => {
    if (!(id in modules)) throw new Error(`Unexpected import: ${id}`);
    return modules[id];
  }});
  return exports.default;
}

const jsx = { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }), Fragment: 'fragment' };
const named = (name) => ({ __esModule: true, default: name });
function descendants(node, type) {
  if (!node || typeof node !== 'object') return [];
  const children = node.props?.children;
  return [...(node.type === type ? [node] : []), ...[children, node.props?.footer].flat().flatMap(child => descendants(child, type))];
}

function groupFixture(result, channel) {
  const state = [];
  let cursor = 0, writes = 0, saved = 0;
  const toasts = [];
  const props = { show: true, ids: [11, 22], channel, groups: [], onClose() { props.show = false; }, onSaved() { saved++; props.show = false; props.ids = []; } };
  const component = load('../src/components/BatchAccountGroupModal.tsx', {
    'react/jsx-runtime': jsx,
    react: { useState(initial) { const i = cursor++; if (!(i in state)) state[i] = initial; return [state[i], value => { state[i] = value; }]; }, useEffect() {}, useCallback: fn => fn },
    'react-i18next': { useTranslation: () => ({ t: key => key }) },
    '../api': { api: { async batchUpdateAccounts(payload) { writes++; assert.deepEqual(JSON.parse(JSON.stringify(payload)), { ids: [11, 22], group_ids: [] }); if (result instanceof Error) throw result; return result; } } },
    '../hooks/useToast': { useToast: () => ({ showToast: (...args) => toasts.push(args) }) },
    '../utils/error': { getErrorMessage: e => e.message },
    './AccountGroupMultiSelect': named('select'), './AccountGroupManagerModal': { ACCOUNT_GROUP_COLORS: [] },
    './Modal': named('modal'), './BatchNotUpdatedModal': named('result'), '@/components/ui/button': { Button: 'button' },
  });
  const render = () => { cursor = 0; return component(props); };
  return { props, render, toasts, counts: () => ({ writes, saved }) };
}

test('five channels retain partial IDs after parent closes and clear selection, without another write', async () => {
  for (const channel of ['claude', 'grok', 'kiro', 'antigravity', 'opencode']) {
    const f = groupFixture({ success: 1, failed: 1, not_updated_ids: [22] }, channel);
    await descendants(f.render(), 'button')[1].props.onClick();
    // onClick intentionally discards the promise; flush the async save and callback.
    await new Promise(resolve => setImmediate(resolve));
    const tree = f.render();
    assert.equal(descendants(tree, 'modal')[0].props.show, false);
    assert.deepEqual(Array.from(descendants(tree, 'result')[0].props.ids), [22]);
    assert.deepEqual(f.counts(), { writes: 1, saved: 1 });
    descendants(tree, 'result')[0].props.onClose();
    assert.equal(descendants(f.render(), 'result')[0].props.ids.length, 0);
  }
});

test('complete success, complete failure, and rejected request do not open a list', async () => {
  for (const result of [{ success: 2, failed: 0 }, { success: 0, failed: 2, not_updated_ids: [11, 22] }, new Error('request failed')]) {
    const f = groupFixture(result, 'claude');
    descendants(f.render(), 'button')[1].props.onClick();
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(descendants(f.render(), 'result')[0].props.ids.length, 0);
    assert.deepEqual(f.counts(), { writes: 1, saved: result instanceof Error ? 0 : 1 });
  }
});

test('shared result exposes selectable IDs and preserves them when copying fails', async () => {
  const toasts = [], copied = [];
  let fail = true, closed = 0;
  const component = load('../src/components/BatchNotUpdatedModal.tsx', {
    'react/jsx-runtime': jsx,
    'react-i18next': { useTranslation: () => ({ t: key => key }) },
    '../hooks/useToast': { useToast: () => ({ showToast: (...args) => toasts.push(args) }) },
    '../utils/copyTextToClipboard': { copyTextToClipboard: async text => { copied.push(text); if (fail) throw new Error('denied'); } },
    '@/components/ui/button': { Button: 'button' }, './Modal': named('modal'),
  });
  const tree = component({ ids: [11, 22], onClose: () => closed++ });
  const area = descendants(tree, 'textarea')[0];
  assert.equal(area.props.value, '11\n22');
  assert.equal(area.props.readOnly, true);
  await descendants(tree, 'button')[0].props.onClick();
  assert.deepEqual(toasts[0], ['common.copyFailed', 'error']);
  assert.equal(area.props.value, '11\n22');
  assert.equal(closed, 0);
  fail = false;
  await descendants(tree, 'button')[0].props.onClick();
  assert.deepEqual(copied, ['11\n22', '11\n22']);
  assert.deepEqual(toasts[1], ['common.copied']);
  descendants(tree, 'button')[1].props.onClick();
  assert.equal(closed, 1);
});

test('account pages keep the batch modal mounted, and Codex keeps results outside its page StateShell', () => {
  for (const page of ['ClaudeAccounts', 'GrokAccounts', 'KiroAccounts', 'AntigravityAccounts', 'OpenCodeAccounts']) {
    const source = readFileSync(new URL(`../src/pages/${page}.tsx`, import.meta.url), 'utf8');
    assert.match(source, /<BatchAccountGroupModal\s+show=\{/);
    assert.match(source, /onSaved=\{(?:async )?\(\) => \{\s*set(?:BatchGroupOpen|ShowBatchGroupModal)\(false\)/);
  }
  const codex = readFileSync(new URL('../src/pages/Accounts.tsx', import.meta.url), 'utf8');
  assert.match(codex, /<\/StateShell>\s*<BatchNotUpdatedModal ids=\{notUpdatedIds\}/);
  assert.equal((codex.match(/setNotUpdatedIds\(result\.success > 0 \? result\.not_updated_ids \?\? \[\] : \[\]\)/g) || []).length, 4);
});
