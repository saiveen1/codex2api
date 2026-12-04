const recoveryFields = ["recognized", "enabled", "queued", "already_enabled", "skipped", "failed"] as const;
type RecoveryField = typeof recoveryFields[number];
export type RecoverySummary = Record<RecoveryField, number> & { missing: number; unverified: number };

export function createRecoverySummary(): RecoverySummary {
  return { recognized: 0, enabled: 0, queued: 0, already_enabled: 0, skipped: 0, failed: 0, missing: 0, unverified: 0 };
}

export function appendImportRecovery(form: FormData, format: string, enabled = true): void {
  if (format === "json" || format === "json_at") {
    form.append("enable_auto_recovery", String(enabled));
  }
}

export function accumulateRecoverySummary(summary: RecoverySummary, value: unknown): void {
  if (!value || typeof value !== "object" || recoveryFields.some((field) => {
    const count = (value as Record<string, unknown>)[field];
    return typeof count !== "number" || !Number.isSafeInteger(count) || count < 0;
  })) {
    summary.missing++;
    return;
  }
  const counts = value as Record<RecoveryField, number> & { unverified?: unknown };
  for (const field of recoveryFields) summary[field] += counts[field];
  if (typeof counts.unverified === "number" && Number.isSafeInteger(counts.unverified) && counts.unverified >= 0) {
    summary.unverified += counts.unverified;
  }
}
