import assert from "node:assert/strict";
import test from "node:test";

import { saveAccountScheduler, schedulerAPIKeyOptions } from "./accountScheduler.ts";

const priorityPatch = { scheduler_priority: 12 };
const originalKeyIDs = [3, 7];

function editorOptions(overrides = {}) {
  const writes = [];
  return {
    writes,
    options: {
      payload: priorityPatch,
      originalKeyIDs,
      keyDraft: null,
      apiKeysReady: true,
      confirmClear: async () => assert.fail("unexpected clear confirmation"),
      save: async (changes) => { writes.push(changes); },
      ...overrides,
    },
  };
}

test("a failed key directory cannot clear restrictions on a priority-only save", async () => {
  const { options, writes } = editorOptions({ apiKeysReady: false });
  assert.equal(await saveAccountScheduler(options), true);
  assert.deepEqual(writes, [priorityPatch]);
});

test("a late key directory reveals saved IDs without changing a priority-only save", async () => {
  const { options, writes } = editorOptions({ apiKeysReady: false });
  assert.equal(await saveAccountScheduler(options), true);

  const loadedKey = { id: 7, name: "Seven", key: "sk-fixture-seven" };
  assert.deepEqual(schedulerAPIKeyOptions([], originalKeyIDs), [{ id: 3 }, { id: 7 }]);
  assert.deepEqual(schedulerAPIKeyOptions([loadedKey], originalKeyIDs), [loadedKey, { id: 3 }]);
  assert.equal(await saveAccountScheduler({ ...options, apiKeysReady: true }), true);
  assert.deepEqual(writes, [priorityPatch, priorityPatch]);
});

test("a limited allowlist edit saves without confirmation and preserves unlisted selections", async () => {
  const { options, writes } = editorOptions({ keyDraft: [3, 11] });
  assert.equal(await saveAccountScheduler(options), true);
  assert.deepEqual(writes, [{ ...priorityPatch, allowed_api_key_ids: [3, 11] }]);
});

test("restoring the original selection or opening a fresh draft omits the allowlist", async () => {
  const { options, writes } = editorOptions({ keyDraft: [7, 3] });
  await saveAccountScheduler(options);
  await saveAccountScheduler({ ...options, keyDraft: null });
  await saveAccountScheduler({ ...options, keyDraft: null, originalKeyIDs: [21] });
  await saveAccountScheduler({ ...options, keyDraft: [], originalKeyIDs: undefined });
  assert.deepEqual(writes, Array(4).fill(priorityPatch));
});

test("clearing a restricted account waits for confirmation; cancel writes nothing and preserves the draft", async () => {
  const { promise, resolve } = Promise.withResolvers();
  let confirms = 0;
  const draft = [];
  const { options, writes } = editorOptions({
    keyDraft: draft,
    confirmClear: () => { confirms++; return promise; },
  });
  const pendingSave = saveAccountScheduler(options);
  assert.equal(confirms, 1);
  assert.deepEqual(writes, []);
  resolve(false);
  assert.equal(await pendingSave, false);
  assert.deepEqual(writes, []);
  assert.deepEqual(draft, []);

  const accepted = await saveAccountScheduler({
    ...options,
    confirmClear: async () => { confirms++; return true; },
  });
  assert.equal(accepted, true);
  assert.equal(confirms, 2);
  assert.deepEqual(writes, [{ ...priorityPatch, allowed_api_key_ids: [] }]);
});

test("an unavailable directory suppresses a stale allowlist draft without blocking other changes", async () => {
  const { options, writes } = editorOptions({ apiKeysReady: false, keyDraft: [] });
  assert.equal(await saveAccountScheduler(options), true);
  assert.deepEqual(writes, [priorityPatch]);
});
