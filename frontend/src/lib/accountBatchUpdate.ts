import type { BatchUpdateAccountsRequest, CodexFingerprintMode } from "../types";

import { autoPauseThresholdPercentToRatio, isAutoPauseThresholdPercentInvalid } from "./autoPauseThreshold.ts";

export type BatchMode = "keep" | "set" | "clear";
export type BatchQuotaDraft = Partial<Record<`auto_pause_${"5h" | "7d"}_threshold`, string> & Record<`auto_pause_${"5h" | "7d"}_disabled`, boolean>>;

export function buildBatchQuotaPatch(draft: BatchQuotaDraft) {
  const patch: Pick<BatchUpdateAccountsRequest, keyof BatchQuotaDraft> = {};
  for (const window of ["5h", "7d"] as const) {
    const threshold = `auto_pause_${window}_threshold` as const;
    const disabled = `auto_pause_${window}_disabled` as const;
    const input = draft[threshold];
    if (input !== undefined) {
      if (isAutoPauseThresholdPercentInvalid(input)) return null;
      patch[threshold] = autoPauseThresholdPercentToRatio(input);
    }
    if (draft[disabled] !== undefined) patch[disabled] = draft[disabled];
  }
  return patch;
}

export function buildBatchAccessPatch(proxy: BatchMode, url: string, keys: BatchMode, ids: number[]) {
  const patch: { proxy_url?: string; allowed_api_key_ids?: number[] } = {};
  if ((proxy === "set" && !url.trim()) || (keys === "set" && !ids.length)) return null;
  if (proxy !== "keep") patch.proxy_url = proxy === "clear" ? "" : url.trim();
  if (keys !== "keep") patch.allowed_api_key_ids = keys === "clear" ? [] : [...ids];
  return patch;
}

export interface BuildBatchMetadataUpdateOptions {
  ids: number[];
  updateTags: boolean;
  tagsMode?: BatchUpdateAccountsRequest["tags_mode"];
  tags: string[];
  updateGroups: boolean;
  groupIds: number[];
  updateScoreBias: boolean;
  scoreBias: number | null;
  updateBaseConcurrency: boolean;
  baseConcurrency: number | null;
  updateKeepConcurrency?: boolean;
  keepConcurrency?: boolean;
  updateSchedulerPriority: boolean;
  schedulerPriority: number | null;
  updateCodexFingerprintMode?: boolean;
  codexFingerprintMode?: CodexFingerprintMode;
  updateTimezone?: boolean;
  timezone?: string;
}

export function buildBatchMetadataUpdate({
  ids,
  updateTags,
  tagsMode = "replace",
  tags,
  updateGroups,
  groupIds,
  updateScoreBias,
  scoreBias,
  updateBaseConcurrency,
  baseConcurrency,
  updateKeepConcurrency,
  keepConcurrency,
  updateSchedulerPriority,
  schedulerPriority,
  updateCodexFingerprintMode,
  codexFingerprintMode,
  updateTimezone,
  timezone,
}: BuildBatchMetadataUpdateOptions): BatchUpdateAccountsRequest {
  const payload: BatchUpdateAccountsRequest = { ids: [...ids] };
  if (updateTags) {
    payload.tags = [...tags];
    if (tagsMode !== "replace") payload.tags_mode = tagsMode;
  }
  if (updateGroups) payload.group_ids = [...groupIds];
  if (updateScoreBias) payload.score_bias_override = scoreBias;
  if (updateBaseConcurrency)
    payload.base_concurrency_override = baseConcurrency;
  if (updateKeepConcurrency)
    payload.keep_concurrency_on_degrade = keepConcurrency ?? false;
  if (updateSchedulerPriority) payload.scheduler_priority = schedulerPriority;
  if (updateCodexFingerprintMode)
    payload.codex_fingerprint_mode = codexFingerprintMode ?? "off";
  if (updateTimezone) payload.timezone = (timezone ?? "").trim();
  return payload;
}
