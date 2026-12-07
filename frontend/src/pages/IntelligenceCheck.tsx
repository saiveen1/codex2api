import {
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useSearchParams } from "react-router-dom";
import { Tabs } from "radix-ui";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";
import {
  Activity,
  AlertTriangle,
  ArrowDown,
  ArrowRight,
  ArrowUp,
  BookOpenCheck,
  CheckCircle2,
  ChevronRight,
  ChevronUp,
  Clock3,
  Copy,
  FlaskConical,
  Gauge,
  Info,
  Layers,
  Loader2,
  PauseCircle,
  Pencil,
  Plus,
  RotateCcw,
  Save,
  Search,
  ShieldAlert,
  ShieldCheck,
  SlidersHorizontal,
  Sparkles,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { api } from "../api";
import PageHeader from "../components/PageHeader";
import StateShell from "../components/StateShell";
import ChannelLogo from "../components/ChannelLogo";
import AccountIntelligenceHistoryDialog from "../components/AccountIntelligenceHistoryDialog";
import IntelligenceRunDialog from "../components/IntelligenceRunDialog";
import { IntelligenceBatch, IntelligenceHistory } from "../components/IntelligenceOperations";
import IntelligenceRules from "../components/IntelligenceRules";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Switch } from "../components/ui/switch";
import { Select } from "../components/ui/select";
import { ValuePill } from "../components/ui/beautiful";
import { useToast } from "../hooks/useToast";
import { getErrorMessage } from "../utils/error";
import { refreshIntelligenceBars } from "../hooks/useIntelligenceBars";
import { createUUID } from "../lib/uuid";
import { cn } from "../lib/utils";
import {
  intelligenceActionMovesGroups,
  formatIntelligenceDuration,
  formatIntelligenceDurationMs,
  intelligenceRuleError,
  normalizeIntelligenceModels,
  normalizeIntelligenceRule,
  intelligenceTargetConflict,
  previewIntelligenceAnswerMatch,
  type IntelligenceChannel,
  type IntelligenceQuestion,
  type IntelligenceGroup,
  type IntelligenceSettings,
  type IntelligenceTargetConflict,
} from "../lib/intelligenceCheck";
import "./intelligence-check.css";

type ChannelMeta = {
  channel: IntelligenceChannel;
  label: string;
  modelKey:
    | "gpt_model"
    | "claude_model"
    | "grok_model"
    | "antigravity_model"
    | "kiro_model"
    | "opencode_model";
  defaultModel: string;
  defaultEnabled: boolean;
  noteKey?: "codex" | "grok" | "antigravity";
};

const CHANNELS: readonly ChannelMeta[] = [
  {
    channel: "codex",
    label: "GPT / Codex",
    modelKey: "gpt_model",
    defaultModel: "gpt-6-astra",
    defaultEnabled: true,
    noteKey: "codex",
  },
  {
    channel: "claude",
    label: "Claude",
    modelKey: "claude_model",
    defaultModel: "claude-sonnet-4-6",
    defaultEnabled: true,
  },
  {
    channel: "grok",
    label: "Grok",
    modelKey: "grok_model",
    defaultModel: "grok-4.5",
    defaultEnabled: false,
    noteKey: "grok",
  },
  {
    channel: "antigravity",
    label: "Antigravity",
    modelKey: "antigravity_model",
    defaultModel: "gemini-3.8-flash-medium",
    defaultEnabled: false,
    noteKey: "antigravity",
  },
  {
    channel: "kiro",
    label: "Kiro",
    modelKey: "kiro_model",
    defaultModel: "claude-sonnet-4.6",
    defaultEnabled: false,
  },
  {
    channel: "opencode",
    label: "OpenCode",
    modelKey: "opencode_model",
    defaultModel: "glm-5.3",
    defaultEnabled: false,
  },
];

const CHANNEL_DISPLAY_NAMES: Record<string, string> = {
  codex: "Codex",
  claude: "Claude",
  grok: "Grok",
  antigravity: "Antigravity",
  kiro: "Kiro",
  opencode: "OpenCode",
};

const REASONING_VALUES = [
  "",
  "none",
  "minimal",
  "low",
  "medium",
  "high",
  "xhigh",
  "max",
  "ultra",
] as const;

const DURATION_PRESETS_MS = [10000, 20000, 30000, 60000] as const;

type NumericSettingKey =
  | "pause_initial_seconds"
  | "pause_max_seconds"
  | "recovery_initial_seconds"
  | "recovery_min_seconds"
  | "interval_seconds"
  | "retry_seconds"
  | "timeout_seconds"
  | "concurrency"
  | "retention"
  | "degrade_threshold"
  | "recover_threshold";

function Field({
  id,
  label,
  meta,
  hint,
  error,
  children,
  className,
}: {
  id: string;
  label: string;
  meta?: ReactNode;
  hint?: string;
  error?: string;
  children: ReactNode;
  className?: string;
}) {
  return (
    <div className={cn("ic-field", className)}>
      <div className="ic-field-head">
        <label htmlFor={id} className="ic-field-label">
          {label}
        </label>
        {meta}
      </div>
      {children}
      {error ? (
        <span role="alert" className="text-xs text-destructive">
          {error}
        </span>
      ) : hint ? (
        <span className="ic-field-hint">{hint}</span>
      ) : null}
    </div>
  );
}

function isChannelEnabled(
  settings: IntelligenceSettings,
  channel: IntelligenceChannel,
  defaultEnabled: boolean,
): boolean {
  const explicit = settings.channels?.[channel];
  return explicit !== undefined ? explicit : defaultEnabled;
}

function summarizeChangedSections(
  current: IntelligenceSettings | null,
  saved: IntelligenceSettings | null,
  t: TFunction,
): string[] {
  if (!current || !saved) return [];
  const parts: string[] = [];
  if (
    current.rules_only !== saved.rules_only ||
    current.enabled !== saved.enabled ||
    current.new_accounts_enabled !== saved.new_accounts_enabled ||
    current.gpt_model !== saved.gpt_model ||
    current.claude_model !== saved.claude_model ||
    current.grok_model !== saved.grok_model ||
    current.antigravity_model !== saved.antigravity_model ||
    current.kiro_model !== saved.kiro_model ||
    current.opencode_model !== saved.opencode_model ||
    current.reasoning_effort !== saved.reasoning_effort ||
    current.judge_mode !== saved.judge_mode ||
    JSON.stringify(current.channels ?? null) !==
      JSON.stringify(saved.channels ?? null)
  ) {
    parts.push(t("intelligenceCheck.modelsCard.title"));
  }
  if (
    current.interval_seconds !== saved.interval_seconds ||
    current.retry_seconds !== saved.retry_seconds ||
    current.timeout_seconds !== saved.timeout_seconds ||
    current.concurrency !== saved.concurrency ||
    current.retention !== saved.retention ||
    current.adaptive_enabled !== saved.adaptive_enabled ||
    current.pause_initial_seconds !== saved.pause_initial_seconds ||
    current.pause_max_seconds !== saved.pause_max_seconds ||
    current.recovery_initial_seconds !== saved.recovery_initial_seconds ||
    current.recovery_min_seconds !== saved.recovery_min_seconds
  ) {
    parts.push(t("intelligenceCheck.scheduleCard.title"));
  }
  if (
    current.action !== saved.action ||
    current.degrade_threshold !== saved.degrade_threshold ||
    current.recover_threshold !== saved.recover_threshold ||
    current.target_group_id !== saved.target_group_id
  ) {
    parts.push(t("intelligenceCheck.policyCard.title"));
  }
  if (JSON.stringify(current.rules ?? []) !== JSON.stringify(saved.rules ?? [])) {
    parts.push(t("intelligenceCheck.tabs.policies", { defaultValue: "独立策略" }));
  }
  if (JSON.stringify(current.questions) !== JSON.stringify(saved.questions)) {
    parts.push(t("intelligenceCheck.questionsSection.title"));
  }
  return parts;
}

export default function IntelligenceCheck() {
  const { t } = useTranslation();
  const baseId = useId();
  const modelHintId = `${baseId}-model-hint`;
  const [params, setParams] = useSearchParams();
  const accountID = Number(params.get("account_id")) || undefined;
  const runID = Number(params.get("run")) || null;
  const [tab, setTab] = useState("config");
  const [settings, setSettings] = useState<IntelligenceSettings | null>(null);
  const [saved, setSaved] = useState<IntelligenceSettings | null>(null);
  const [groups, setGroups] = useState<IntelligenceGroup[]>([]);
  const [targetConflict, setTargetConflict] =
    useState<IntelligenceTargetConflict | null>(null);
  const conflictPanel = useRef<HTMLDivElement>(null);
  const [configError, setConfigError] = useState("");
  const [groupsError, setGroupsError] = useState("");
  const [loading, setLoading] = useState(true);
  const [reloadToken, setReloadToken] = useState(0);
  const [groupsReloadToken, setGroupsReloadToken] = useState(0);
  const [busy, setBusy] = useState(false);
  const [editor, setEditor] = useState<string | null>(null);
  const [questionQuery, setQuestionQuery] = useState("");
  const [onlyEnabledQuestions, setOnlyEnabledQuestions] = useState(false);
  const [sampleOutput, setSampleOutput] = useState("");
  const { showToast } = useToast();
  const canEditSettings = tab === "config" || tab === "policies";
  const tabs = [
    ["config", t("intelligenceCheck.tabs.config", { defaultValue: "配置" })],
    ["policies", t("intelligenceCheck.tabs.policies", { defaultValue: "独立策略" })],
    ["history", t("intelligenceCheck.tabs.history", { defaultValue: "检测历史" })],
    ["batch", t("intelligenceCheck.tabs.batch", { defaultValue: "批量操作" })],
  ] as const;

  const dirty =
    !!settings && JSON.stringify(settings) !== JSON.stringify(saved);

  const changedSections = useMemo(
    () => summarizeChangedSections(settings, saved, t),
    [settings, saved, t],
  );

  const reasoningOptions = useMemo(
    () =>
      REASONING_VALUES.map((value) => ({
        value,
        label:
          value === ""
            ? t("intelligenceCheck.modelsCard.reasoningDefault")
            : value,
      })),
    [t],
  );

  const judgeModeOptions = useMemo(
    () =>
      [
        {
          value: "answer" as const,
          title: t("intelligenceCheck.judgeMode.answer"),
          desc: t("intelligenceCheck.judgeMode.answerDesc"),
        },
        {
          value: "latency" as const,
          title: t("intelligenceCheck.judgeMode.latency"),
          desc: t("intelligenceCheck.judgeMode.latencyDesc"),
        },
        {
          value: "both" as const,
          title: t("intelligenceCheck.judgeMode.both"),
          desc: t("intelligenceCheck.judgeMode.bothDesc"),
        },
      ] as const,
    [t],
  );

  const actionOptions = useMemo(
    () =>
      [
        {
          value: "none" as const,
          title: t("intelligenceCheck.action.none"),
          desc: t("intelligenceCheck.action.noneDesc"),
        },
        {
          value: "pause" as const,
          title: t("intelligenceCheck.action.pause"),
          desc: t("intelligenceCheck.action.pauseDesc"),
        },
        {
          value: "switch_group" as const,
          title: t("intelligenceCheck.action.switch_group"),
          desc: t("intelligenceCheck.action.switch_groupDesc"),
        },
        {
          value: "pause_and_switch_group" as const,
          title: t("intelligenceCheck.action.pause_and_switch_group", {
            defaultValue: "禁用业务调度并转移分组",
          }),
          desc: t("intelligenceCheck.action.pause_and_switch_groupDesc", {
            defaultValue: "同时禁用业务调度与转移分组，恢复后解除禁用并还原原分组。",
          }),
        },
      ] as const,
    [t],
  );
  const actionTitle = actionOptions.find(
    (option) => option.value === settings?.action,
  )?.title;

  const matchModeOptions = useMemo(
    () => [
      { value: "exact", label: t("intelligenceCheck.matchMode.exactOption") },
      {
        value: "contains",
        label: t("intelligenceCheck.matchMode.containsOption"),
      },
      { value: "regex", label: t("intelligenceCheck.matchMode.regexOption") },
    ],
    [t],
  );

  useEffect(() => {
    if (tab === "config" && targetConflict) {
      conflictPanel.current?.scrollIntoView({
        behavior: "smooth",
        block: "center",
      });
    }
  }, [tab, targetConflict]);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    void api.getIntelligenceSettings(controller.signal)
      .then((config) => {
        if (controller.signal.aborted) return;
        setSettings(config);
        setSaved(config);
        setConfigError("");
      })
      .catch((e) => {
        if (!controller.signal.aborted) setConfigError(getErrorMessage(e));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [reloadToken]);

  useEffect(() => {
    let cancelled = false;
    void api.listAccountGroups()
      .then((result) => {
        if (cancelled) return;
        setGroups(result.groups ?? []);
        setGroupsError("");
      })
      .catch((e) => {
        if (!cancelled) setGroupsError(getErrorMessage(e));
      });
    return () => {
      cancelled = true;
    };
  }, [groupsReloadToken]);

  useEffect(() => {
    if (!dirty) return;
    const handler = (event: BeforeUnloadEvent) => {
      event.preventDefault();
    };
    window.addEventListener("beforeunload", handler);
    return () => window.removeEventListener("beforeunload", handler);
  }, [dirty]);

  const change = useCallback(
    <K extends keyof IntelligenceSettings>(
      key: K,
      value: IntelligenceSettings[K],
    ) => {
      if (
        key === "action" || key === "target_group_id" ||
        key === "rules" || key === "rules_only"
      ) {
        setTargetConflict(null);
      }
      setSettings((s) => (s ? { ...s, [key]: value } : s));
    },
    [],
  );

  const toggleChannel = useCallback(
    (channel: IntelligenceChannel, value: boolean) => {
      setSettings((s) => {
        if (!s) return s;
        return {
          ...s,
          channels: {
            ...(s.channels ?? {}),
            codex: s.channels?.codex ?? true,
            claude: s.channels?.claude ?? true,
            grok: s.channels?.grok ?? false,
            antigravity: s.channels?.antigravity ?? false,
            [channel]: value,
          },
        };
      });
    },
    [],
  );

  const mutate = useCallback(
    async (fn: () => Promise<unknown>, message: string) => {
      setBusy(true);
      try {
        await fn();
        showToast(message);
      } catch (e) {
        const conflict = intelligenceTargetConflict(e);
        if (conflict) {
          setTargetConflict(conflict);
          setTab("config");
        }
        showToast(
          conflict
            ? t("intelligenceCheck.toast.conflict", {
                count: conflict.conflict_count,
              })
            : getErrorMessage(e),
          "error",
        );
      } finally {
        setBusy(false);
      }
    },
    [showToast, t],
  );

  const save = useCallback(
    () =>
      mutate(async () => {
        if (!settings) return;
        const rules = settings.rules?.map(normalizeIntelligenceRule);
        for (const rule of rules ?? []) {
          const error = intelligenceRuleError(rule, settings.questions, groups);
          if (error) {
            setTab("policies");
            const name = rule.name || t("intelligenceCheck.policies.unnamedRule", {
              defaultValue: "未命名规则",
            });
            throw new Error(`${name}：${error}`);
          }
        }
        const next = await api.saveIntelligenceSettings({
          ...settings,
          rules,
          gpt_model: normalizeIntelligenceModels(settings.gpt_model),
          claude_model: normalizeIntelligenceModels(settings.claude_model),
          grok_model: settings.grok_model == null ? undefined : normalizeIntelligenceModels(settings.grok_model),
          antigravity_model: settings.antigravity_model == null ? undefined : normalizeIntelligenceModels(settings.antigravity_model),
          kiro_model: settings.kiro_model == null ? undefined : normalizeIntelligenceModels(settings.kiro_model),
          opencode_model: settings.opencode_model == null ? undefined : normalizeIntelligenceModels(settings.opencode_model),
        });
        setSettings(next);
        setSaved(next);
        refreshIntelligenceBars();
        setTargetConflict(null);
      }, t("intelligenceCheck.toast.savedWithRules", {
        defaultValue: "检测配置、规则和题库已保存",
      })),
    [groups, mutate, settings, t],
  );

  const discardChanges = useCallback(() => {
    if (!saved) return;
    setSettings(saved);
    setTargetConflict(null);
    setEditor((prev) =>
      prev && saved.questions.some((q) => q.id === prev) ? prev : null,
    );
    showToast(t("intelligenceCheck.toast.discarded"));
  }, [saved, showToast, t]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.isComposing) return;
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "s") {
        if (!canEditSettings || !dirty || busy || !settings) return;
        event.preventDefault();
        void save();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [canEditSettings, dirty, busy, settings, save]);

  const disableConflicts = () =>
    mutate(async () => {
      if (!targetConflict) return;
      await api.setIntelligenceAccounts(
        targetConflict.conflicts.map((a) => a.account_id),
        false,
      );
      refreshIntelligenceBars();
      setTargetConflict(null);
    }, t("intelligenceCheck.toast.conflictsDisabled"));

  const question = settings?.questions.find((q) => q.id === editor);
  const editQuestion = (patch: Partial<IntelligenceQuestion>) => {
    if (settings) {
      change(
        "questions",
        settings.questions.map((q) =>
          q.id === editor ? { ...q, ...patch } : q,
        ),
      );
    }
  };

  const reorder = (index: number, direction: number) => {
    if (!settings) return;
    const questions = [...settings.questions];
    [questions[index], questions[index + direction]] = [
      questions[index + direction],
      questions[index],
    ];
    change("questions", questions);
  };

  const duplicateQuestion = (source: IntelligenceQuestion) => {
    if (!settings) return;
    const id = createUUID();
    const copy: IntelligenceQuestion = {
      ...source,
      id,
      name: `${source.name}${t("intelligenceCheck.questionsSection.copySuffix")}`,
      enabled: false,
    };
    const idx = settings.questions.findIndex((q) => q.id === source.id);
    const next = [...settings.questions];
    next.splice(idx >= 0 ? idx + 1 : next.length, 0, copy);
    change("questions", next);
    setEditor(id);
    setSampleOutput("");
  };

  const addQuestion = () => {
    if (!settings) return;
    const id = createUUID();
    change("questions", [
      ...settings.questions,
      {
        id,
        name: t("intelligenceCheck.questionsSection.newQuestionName"),
        prompt: "",
        expected_answer: "",
        match_mode: "exact",
        max_duration_ms: 20000,
        enabled: false,
      },
    ]);
    setQuestionQuery("");
    setOnlyEnabledQuestions(false);
    setEditor(id);
    setSampleOutput("");
  };

  const scrollToSection = (elementId: string) => {
    const el = document.getElementById(elementId);
    el?.scrollIntoView({ behavior: "smooth", block: "start" });
  };

  const savedQuestionMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const q of saved?.questions ?? []) {
      map.set(q.id, JSON.stringify(q));
    }
    return map;
  }, [saved]);

  const enabledChannels = useMemo(() => {
    if (!settings) return [];
    return CHANNELS.filter((item) =>
      isChannelEnabled(settings, item.channel, item.defaultEnabled),
    );
  }, [settings]);

  const enabledQuestionCount = useMemo(
    () => (settings ? settings.questions.filter((q) => q.enabled).length : 0),
    [settings],
  );

  const visibleQuestions = useMemo(() => {
    if (!settings) return [];
    const query = questionQuery.trim().toLowerCase();
    return settings.questions
      .map((item, index) => ({ item, index }))
      .filter(({ item }) => {
        if (onlyEnabledQuestions && !item.enabled) return false;
        if (!query) return true;
        return (
          item.name.toLowerCase().includes(query) ||
          item.prompt.toLowerCase().includes(query) ||
          item.expected_answer.toLowerCase().includes(query)
        );
      });
  }, [settings, questionQuery, onlyEnabledQuestions]);

  const adaptiveBoundsError = useMemo(() => {
    if (!settings?.adaptive_enabled) return "";
    if (settings.pause_max_seconds < settings.pause_initial_seconds) {
      return t("intelligenceCheck.scheduleCard.boundsErrorPauseMax");
    }
    if (settings.recovery_min_seconds > settings.recovery_initial_seconds) {
      return t("intelligenceCheck.scheduleCard.boundsErrorRecoveryMin");
    }
    if (settings.recovery_initial_seconds > settings.pause_initial_seconds) {
      return t("intelligenceCheck.scheduleCard.boundsErrorRecoveryInitial");
    }
    return "";
  }, [settings, t]);

  const targetGroupName = useMemo(() => {
    if (!settings?.target_group_id) return "";
    return (
      groups.find((g) => g.id === settings.target_group_id)?.name ||
      `#${settings.target_group_id}`
    );
  }, [groups, settings?.target_group_id]);

  const eligibleGroups = useMemo(
    () =>
      groups.filter(
        (g) =>
          !g.channel ||
          [
            "codex",
            "claude",
            "grok",
            "antigravity",
            "kiro",
            "opencode",
          ].includes(g.channel),
      ),
    [groups],
  );

  const regexIssue = useMemo(() => {
    if (!question || question.match_mode !== "regex") return "";
    if (!question.expected_answer) {
      return t("intelligenceCheck.questionsSection.regexEmpty");
    }
    try {
      new RegExp(question.expected_answer);
      return "";
    } catch (e) {
      return e instanceof Error
        ? e.message
        : t("intelligenceCheck.questionsSection.regexInvalid");
    }
  }, [question, t]);

  const matchPreview = useMemo(() => {
    if (!question || !sampleOutput.trim()) return null;
    return previewIntelligenceAnswerMatch(question, sampleOutput, t);
  }, [question, sampleOutput, t]);

  const renderNumericField = (
    key: NumericSettingKey,
    label: string,
    min: number,
    max: number,
    options?: { duration?: boolean; unitLabel?: string; hint?: string },
  ) => {
    const id = `${baseId}-${key}`;
    const value = settings?.[key];
    const metaText = options?.duration
      ? formatIntelligenceDuration(value, t)
      : options?.unitLabel;
    return (
      <Field
        id={id}
        label={label}
        meta={metaText ? <span className="ic-field-meta">{metaText}</span> : null}
        hint={options?.hint}
      >
        <Input
          id={id}
          type="number"
          inputMode="numeric"
          min={min}
          max={max}
          value={value ?? ""}
          onChange={(e) => change(key, Number(e.target.value))}
          className="font-mono tabular-nums"
        />
      </Field>
    );
  };

  return (
    <div className="intelligence-page">
      <PageHeader
        title={t("intelligenceCheck.title")}
        description={t("intelligenceCheck.description")}
        titleAdornment={
          settings ? (
            <div className="flex flex-wrap items-center gap-1.5">
              <ValuePill
                tone={settings.enabled ? "success" : "neutral"}
                dot
                pulse={settings.enabled}
              >
                {settings.enabled
                  ? t("intelligenceCheck.header.autoEnabledBadge")
                  : t("intelligenceCheck.header.manualOnlyBadge")}
              </ValuePill>
              <span className="rounded-full border border-border/75 bg-muted/45 px-2 py-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
                rev.{settings.revision}
              </span>
            </div>
          ) : null
        }
        actions={
          <div className="flex flex-wrap items-center gap-2">
            {dirty && (
              <>
                <ValuePill tone="warning" dot>
                  {t("intelligenceCheck.header.unsavedBadge")}
                </ValuePill>
                {canEditSettings && (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={busy}
                    onClick={discardChanges}
                  >
                    <RotateCcw className="size-3.5" />
                    {t("intelligenceCheck.header.discardChanges")}
                  </Button>
                )}
              </>
            )}
            {canEditSettings && (
              <Button
                type="button"
                onClick={() => void save()}
                disabled={!settings || busy || !dirty}
              >
                {busy ? (
                  <Loader2 className="size-4 animate-spin" />
                ) : (
                  <Save className="size-4" />
                )}
                {t("intelligenceCheck.header.saveConfig")}
              </Button>
            )}
          </div>
        }
      />
      {groupsError && (
        <div role="alert" className="mb-4 flex flex-wrap items-center gap-2 text-sm text-destructive">
          <span>{t("intelligenceCheck.loading.groupsError", {
            error: groupsError,
            defaultValue: "分组加载失败：{{error}}。请重试。",
          })}</span>
          <Button type="button" variant="outline" size="sm" onClick={() => setGroupsReloadToken((n) => n + 1)}>
            {t("intelligenceCheck.loading.retry")}
          </Button>
        </div>
      )}
      <Tabs.Root value={tab} onValueChange={setTab}>
        <Tabs.List
          aria-label={t("intelligenceCheck.tabs.ariaLabel", { defaultValue: "降智检测页面" })}
          className="mb-5 inline-flex max-w-full flex-wrap gap-1 rounded-xl border border-border/60 bg-muted/40 p-1"
        >
          {tabs.map(([value, label]) => (
            <Tabs.Trigger key={value} value={value} asChild>
              <Button variant="ghost" size="sm" className="min-w-0 px-2 text-muted-foreground data-[state=active]:bg-background data-[state=active]:text-foreground data-[state=active]:shadow-sm">
                {label}
              </Button>
            </Tabs.Trigger>
          ))}
        </Tabs.List>
      {canEditSettings && (<>
      {configError && !settings ? (
        <StateShell
          variant="page"
          error={t("intelligenceCheck.loading.errorBanner", {
            error: configError,
          })}
          errorTitle={t("intelligenceCheck.loading.errorTitle")}
          onRetry={() => setReloadToken((n) => n + 1)}
        >
          {null}
        </StateShell>
      ) : loading && !settings ? (
        <StateShell
          variant="page"
          loading
          loadingTitle={t("intelligenceCheck.loading.title")}
          loadingDescription={t("intelligenceCheck.loading.description")}
        >
          {null}
        </StateShell>
      ) : null}

      {configError && settings && (
        <div
          role="alert"
          className="mb-4 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-destructive/40 bg-destructive/8 px-4 py-3 text-sm text-destructive"
        >
          <span>
            {t("intelligenceCheck.loading.errorBanner", { error: configError })}
          </span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setReloadToken((n) => n + 1)}
          >
            {t("intelligenceCheck.loading.retry")}
          </Button>
        </div>
      )}
      </>)}

      <Tabs.Content value="config">

      {settings && (
        <>
          {/* ===== Top At-a-Glance Strategy Overview ===== */}
          <div
            className="ic-overview-grid"
            aria-label={t("intelligenceCheck.overview.ariaLabel")}
          >
            <button
              type="button"
              className="ic-kpi-card"
              data-tone={settings.enabled ? "active" : "neutral"}
              onClick={() => scrollToSection("ic-card-models")}
            >
              <div className="ic-kpi-top">
                <span className="ic-kpi-label">
                  {t("intelligenceCheck.overview.autoStatusLabel")}
                </span>
                <span className="ic-kpi-icon">
                  <FlaskConical className="size-4" />
                </span>
              </div>
              <div className="ic-kpi-value">
                <span>
                  {settings.enabled
                    ? t("intelligenceCheck.overview.running")
                    : t("intelligenceCheck.overview.closed")}
                </span>
              </div>
              <div className="ic-kpi-sub">
                <span className="truncate">
                  {settings.new_accounts_enabled
                    ? t("intelligenceCheck.overview.newAccountsOn")
                    : t("intelligenceCheck.overview.newAccountsOff")}
                </span>
              </div>
            </button>

            <button
              type="button"
              className="ic-kpi-card"
              data-tone={enabledChannels.length > 0 ? "primary" : "warning"}
              onClick={() => scrollToSection("ic-card-sources")}
            >
              <div className="ic-kpi-top">
                <span className="ic-kpi-label">
                  {t("intelligenceCheck.overview.activeSourcesLabel")}
                </span>
                <span className="ic-kpi-icon">
                  <Layers className="size-4" />
                </span>
              </div>
              <div className="ic-kpi-value">
                <span>{enabledChannels.length}</span>
                <span className="text-sm font-normal text-muted-foreground">
                  / {CHANNELS.length}
                </span>
              </div>
              <div className="ic-kpi-sub">
                {enabledChannels.length > 0 ? (
                  <span className="inline-flex items-center gap-1.5 truncate">
                    <span className="inline-flex items-center gap-1">
                      {enabledChannels.slice(0, 4).map((ch) => (
                        <ChannelLogo
                          key={ch.channel}
                          channel={ch.channel}
                          size={13}
                        />
                      ))}
                    </span>
                    <span className="truncate">
                      {enabledChannels
                        .map((c) => CHANNEL_DISPLAY_NAMES[c.channel] ?? c.label)
                        .join(" · ")}
                    </span>
                  </span>
                ) : (
                  <span>{t("intelligenceCheck.overview.noActiveSources")}</span>
                )}
              </div>
            </button>

            <button
              type="button"
              className="ic-kpi-card"
              data-tone={settings.adaptive_enabled ? "primary" : "neutral"}
              onClick={() => scrollToSection("ic-card-schedule")}
            >
              <div className="ic-kpi-top">
                <span className="ic-kpi-label">
                  {t("intelligenceCheck.overview.scheduleLabel")}
                </span>
                <span className="ic-kpi-icon">
                  <Gauge className="size-4" />
                </span>
              </div>
              <div className="ic-kpi-value">
                <span>
                  {formatIntelligenceDuration(settings.interval_seconds, t)}
                </span>
              </div>
              <div className="ic-kpi-sub">
                <span className="truncate">
                  {t("intelligenceCheck.overview.scheduleSub", {
                    concurrency: settings.concurrency,
                    mode: settings.adaptive_enabled
                      ? t("intelligenceCheck.overview.adaptiveOn")
                      : t("intelligenceCheck.overview.fixedInterval"),
                  })}
                </span>
              </div>
            </button>

            <button
              type="button"
              className="ic-kpi-card"
              data-tone={
                settings.enabled && enabledQuestionCount === 0
                  ? "warning"
                  : settings.action !== "none"
                    ? "primary"
                    : "neutral"
              }
              onClick={() => scrollToSection("intelligence-questions-title")}
            >
              <div className="ic-kpi-top">
                <span className="ic-kpi-label">
                  {t("intelligenceCheck.overview.questionsActionLabel")}
                </span>
                <span className="ic-kpi-icon">
                  <BookOpenCheck className="size-4" />
                </span>
              </div>
              <div className="ic-kpi-value">
                <span>{enabledQuestionCount}</span>
                <span className="text-sm font-normal text-muted-foreground">
                  {t("intelligenceCheck.overview.questionsUnit", {
                    total: settings.questions.length,
                  })}
                </span>
              </div>
              <div className="ic-kpi-sub">
                <span className="truncate">
                  {settings.enabled && enabledQuestionCount === 0
                    ? t("intelligenceCheck.overview.needEnabledQuestion")
                    : settings.action === "none"
                      ? t("intelligenceCheck.overview.recordOnly")
                      : t("intelligenceCheck.overview.actionSummary", {
                          threshold: settings.degrade_threshold,
                          action: actionTitle,
                        })}
                </span>
              </div>
            </button>
          </div>

          {/* ===== Main Two-Column Workspace ===== */}
          <div className="ic-workspace">
            {/* Left Column: Detection Configuration */}
            <section
              aria-labelledby="intelligence-settings-title"
              className="min-w-0 space-y-4"
            >
              <div className="space-y-1.5">
                <div className="ic-section-head">
                  <div className="ic-section-title-group">
                    <h2
                      id="intelligence-settings-title"
                      className="ic-section-title"
                    >
                      {t("intelligenceCheck.configSection.title")}
                    </h2>
                  </div>
                </div>
                <p className="ic-section-caption flex items-start gap-1.5">
                  <Info className="mt-0.5 size-3.5 shrink-0" />
                  <span>{t("intelligenceCheck.configSection.proxyNote")}</span>
                </p>
              </div>

              {/* Card 1: Models, Sources & Judge Rules */}
              <div id="ic-card-models" className="ic-card">
                <div className="ic-card-header">
                  <div className="ic-card-heading">
                    <span className="ic-card-icon">
                      <SlidersHorizontal className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold leading-tight text-foreground">
                        {t("intelligenceCheck.modelsCard.title")}
                      </h3>
                      <p className="mt-0.5 text-xs text-muted-foreground">
                        {t("intelligenceCheck.modelsCard.subtitle")}
                      </p>
                    </div>
                  </div>
                  <ValuePill
                    tone={settings.enabled ? "success" : "neutral"}
                    dot
                  >
                    {settings.enabled
                      ? t("intelligenceCheck.modelsCard.autoOnPill")
                      : t("intelligenceCheck.modelsCard.manualPill")}
                  </ValuePill>
                </div>

                <div className="ic-card-body space-y-5">
                  {/* Master Switch Deck */}
                  <div className="ic-toggle-deck">
                    <div
                      className="ic-toggle-tile"
                      data-active={settings.enabled}
                      data-tone="success"
                    >
                      <div className="min-w-0 space-y-1">
                        <div className="flex items-center gap-2 text-sm font-medium text-foreground">
                          <span>
                            {t("intelligenceCheck.modelsCard.masterSwitch")}
                          </span>
                        </div>
                        <p className="text-xs leading-relaxed text-muted-foreground">
                          {t("intelligenceCheck.modelsCard.masterSwitchDesc")}{" "}
                          {t("intelligenceCheck.modelsCard.masterScopeDesc", {
                            defaultValue: "总开关同时管控独立策略和恢复检测。",
                          })}
                        </p>
                      </div>
                      <Switch
                        aria-label={t(
                          "intelligenceCheck.modelsCard.masterSwitch",
                        )}
                        checked={settings.enabled}
                        onCheckedChange={(v) => change("enabled", v)}
                      />
                    </div>

                    <div
                      className="ic-toggle-tile"
                      data-active={settings.new_accounts_enabled}
                    >
                      <div className="min-w-0 space-y-1">
                        <div className="text-sm font-medium text-foreground">
                          {t("intelligenceCheck.modelsCard.newAccountsSwitch")}
                        </div>
                        <p className="text-xs leading-relaxed text-muted-foreground">
                          {t(
                            "intelligenceCheck.modelsCard.newAccountsSwitchDesc",
                          )}
                        </p>
                      </div>
                      <Switch
                        aria-label={t(
                          "intelligenceCheck.modelsCard.newAccountsSwitch",
                        )}
                        checked={settings.new_accounts_enabled}
                        onCheckedChange={(v) =>
                          change("new_accounts_enabled", v)
                        }
                      />
                    </div>
                  </div>

                  <Field
                    id={`${baseId}-automatic-scope`}
                    label={t("intelligenceCheck.modelsCard.automaticScope", {
                      defaultValue: "自动检测范围",
                    })}
                  >
                    <Select
                      id={`${baseId}-automatic-scope`}
                      aria-describedby={`${baseId}-automatic-scope-hint`}
                      value={settings.rules_only ? "rules" : "global"}
                      options={[
                        { value: "rules", label: t("intelligenceCheck.modelsCard.scopeRules", { defaultValue: "仅命中独立策略" }) },
                        { value: "global", label: t("intelligenceCheck.modelsCard.scopeGlobal", { defaultValue: "未命中账号也按全局配置检测" }) },
                      ]}
                      disabled={busy}
                      onValueChange={(value) => change("rules_only", value === "rules")}
                    />
                    <p id={`${baseId}-automatic-scope-hint`} className="ic-field-hint">
                      {settings.rules_only
                        ? t("intelligenceCheck.modelsCard.scopeRulesHint", { defaultValue: "只测命中且允许自动检测的账号；已有处置的账号仍可检测恢复。" })
                        : t("intelligenceCheck.modelsCard.scopeGlobalHint", { defaultValue: "开启总开关后，未匹配任何策略、但已启用检测的账号也会参加。只想测指定分组或套餐，请先选「仅命中独立策略」。" })}
                    </p>
                  </Field>

                  {/* Unified Source + Model Matrix */}
                  <div id="ic-card-sources" className="space-y-3">
                    <div className="flex flex-wrap items-start justify-between gap-2 sm:flex-nowrap">
                      <div className="min-w-0 flex-1">
                        <h4 className="text-sm font-semibold text-foreground">
                          {t("intelligenceCheck.modelsCard.sourcesTitle")}
                        </h4>
                        <p className="mt-0.5 text-xs leading-relaxed text-muted-foreground">
                          {t("intelligenceCheck.modelsCard.sourcesDesc")}
                        </p>
                      </div>
                      <ValuePill
                        tone="primary"
                        count={`${enabledChannels.length}/${CHANNELS.length}`}
                        className="shrink-0"
                      >
                        {t("intelligenceCheck.modelsCard.enabledSourcesPill")}
                      </ValuePill>
                    </div>

                    <p id={modelHintId} className="ic-field-hint">
                      {t("intelligenceCheck.modelsCard.orderedModelsHint", {
                        defaultValue: "每个来源可按优先顺序填写多个模型，用英文逗号、中文逗号或换行分隔；无匹配模型时跳过检测。单个模型仍可直接填写。",
                      })}
                    </p>
                    <div className="ic-channel-grid">
                      {CHANNELS.map((item) => {
                        const enabled = isChannelEnabled(
                          settings,
                          item.channel,
                          item.defaultEnabled,
                        );
                        const inputId = `${baseId}-model-${item.channel}`;
                        const value = settings[item.modelKey] ?? (
                          item.modelKey === "gpt_model" || item.modelKey === "claude_model"
                            ? ""
                            : item.defaultModel
                        );
                        return (
                          <div
                            key={item.channel}
                            className="ic-channel-card"
                            data-enabled={enabled}
                          >
                            <div className="ic-channel-head">
                              <div className="ic-channel-brand">
                                <span className="ic-channel-logo-box">
                                  <ChannelLogo
                                    channel={item.channel}
                                    size={16}
                                  />
                                </span>
                                <div className="min-w-0">
                                  <div className="truncate text-sm font-semibold text-foreground">
                                    {item.label}
                                  </div>
                                  <div className="text-[11px] text-muted-foreground">
                                    {enabled
                                      ? t(
                                          "intelligenceCheck.modelsCard.channelAutoOn",
                                        )
                                      : t(
                                          "intelligenceCheck.modelsCard.channelManualOnly",
                                        )}
                                  </div>
                                </div>
                              </div>
                              <Switch
                                aria-label={t(
                                  "intelligenceCheck.modelsCard.channelSwitchAria",
                                  { label: item.label },
                                )}
                                checked={enabled}
                                onCheckedChange={(val) =>
                                  toggleChannel(item.channel, val)
                                }
                              />
                            </div>

                            <details className="ic-details">
                              <summary>
                                <ChevronRight className="ic-details-chevron size-4" aria-hidden="true" />
                                <span>
                                  {t("intelligenceCheck.modelsCard.channelModelSettings", {
                                    label: item.label,
                                    defaultValue: "{{label}} 模型设置",
                                  })}
                                </span>
                              </summary>
                              <div className="ic-details-content">
                                <Field
                                  id={inputId}
                                  label={t(`intelligenceCheck.modelsCard.channelModels.${item.channel}`)}
                                  hint={item.noteKey ? t(`intelligenceCheck.modelsCard.channelNotes.${item.noteKey}`) : undefined}
                                >
                                  <textarea
                                    id={inputId}
                                    aria-describedby={modelHintId}
                                    rows={2}
                                    value={value}
                                    placeholder={item.defaultModel}
                                    autoCorrect="off"
                                    autoCapitalize="none"
                                    spellCheck={false}
                                    className="ic-textarea min-h-0! font-mono text-xs"
                                    onChange={(e) => change(item.modelKey, e.target.value)}
                                  />
                                </Field>
                              </div>
                            </details>
                          </div>
                        );
                      })}
                    </div>
                  </div>

                  {/* Judge Mode + Reasoning Effort */}
                  <div className="space-y-4 border-t border-border/70 pt-4">
                    <fieldset className="space-y-2.5">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <legend className="text-sm font-medium text-foreground">
                          {t("intelligenceCheck.modelsCard.judgeModeLabel")}
                        </legend>
                        <span className="text-xs text-muted-foreground">
                          {t("intelligenceCheck.modelsCard.judgeModeHint")}
                        </span>
                      </div>
                      <div className="ic-choice-grid">
                        {judgeModeOptions.map((opt) => {
                          const selected = settings.judge_mode === opt.value;
                          return (
                            <label
                              key={opt.value}
                              className="ic-choice-card"
                              data-selected={selected}
                            >
                              <input
                                type="radio"
                                name={`${baseId}-judge-mode`}
                                value={opt.value}
                                checked={selected}
                                onChange={() => change("judge_mode", opt.value)}
                                className="sr-only"
                              />
                              <span className="flex items-center justify-between gap-2 text-sm font-medium text-foreground">
                                <span>{opt.title}</span>
                                {selected && (
                                  <CheckCircle2 className="size-3.5 shrink-0 text-primary" />
                                )}
                              </span>
                              <span className="text-[11.5px] leading-relaxed text-muted-foreground">
                                {opt.desc}
                              </span>
                            </label>
                          );
                        })}
                      </div>
                    </fieldset>

                    <div className="flex flex-col gap-3 rounded-xl border border-border/75 bg-muted/25 px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <label
                            htmlFor={`${baseId}-reasoning-effort`}
                            className="ic-field-label"
                          >
                            {t(
                              "intelligenceCheck.modelsCard.reasoningEffortLabel",
                            )}
                          </label>
                          <span className="ic-field-meta">
                            {t(
                              "intelligenceCheck.modelsCard.reasoningEffortTag",
                            )}
                          </span>
                        </div>
                        <p className="ic-field-hint">
                          {t(
                            "intelligenceCheck.modelsCard.reasoningEffortHint",
                          )}
                        </p>
                      </div>
                      <div className="w-full shrink-0 sm:w-44">
                        <Select
                          id={`${baseId}-reasoning-effort`}
                          aria-label={t(
                            "intelligenceCheck.modelsCard.reasoningEffortLabel",
                          )}
                          value={settings.reasoning_effort}
                          onValueChange={(v) => change("reasoning_effort", v)}
                          options={reasoningOptions}
                        />
                      </div>
                    </div>
                  </div>
                </div>
              </div>

              {/* Card 2: Frequency, Concurrency & Adaptive Backoff */}
              <div id="ic-card-schedule" className="ic-card">
                <div className="ic-card-header">
                  <div className="ic-card-heading">
                    <span className="ic-card-icon">
                      <Clock3 className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold leading-tight text-foreground">
                        {t("intelligenceCheck.scheduleCard.title")}
                      </h3>
                      <p className="mt-0.5 text-xs text-muted-foreground">
                        {t("intelligenceCheck.scheduleCard.subtitle")}
                      </p>
                    </div>
                  </div>
                  <ValuePill
                    tone={settings.adaptive_enabled ? "info" : "neutral"}
                  >
                    {settings.adaptive_enabled
                      ? t("intelligenceCheck.scheduleCard.adaptiveBadge")
                      : t("intelligenceCheck.scheduleCard.fixedBadge")}
                  </ValuePill>
                </div>

                <div className="ic-card-body space-y-5">
                  <div className="grid gap-4 sm:grid-cols-3">
                    {renderNumericField(
                      "interval_seconds",
                      t("intelligenceCheck.scheduleCard.intervalSeconds"),
                      1,
                      86400,
                      { duration: true },
                    )}
                    {renderNumericField(
                      "retry_seconds",
                      t("intelligenceCheck.scheduleCard.retrySeconds"),
                      1,
                      86400,
                      { duration: true },
                    )}
                    {renderNumericField(
                      "timeout_seconds",
                      t("intelligenceCheck.scheduleCard.timeoutSeconds"),
                      1,
                      3600,
                      { duration: true },
                    )}
                  </div>

                  <div className="grid gap-4 sm:grid-cols-2">
                    {renderNumericField(
                      "concurrency",
                      t("intelligenceCheck.scheduleCard.concurrency"),
                      1,
                      100,
                      {
                        unitLabel: t(
                          "intelligenceCheck.scheduleCard.concurrencyUnit",
                        ),
                        hint: t("intelligenceCheck.scheduleCard.concurrencyHint", {
                          defaultValue: "手动和自动检测共享的同时运行上限。自动检测按各账号的到期时间发起，不会凑成一批。",
                        }),
                      },
                    )}
                    {renderNumericField(
                      "retention",
                      t("intelligenceCheck.scheduleCard.retention"),
                      1,
                      10000,
                      {
                        unitLabel: t(
                          "intelligenceCheck.scheduleCard.retentionUnit",
                        ),
                      },
                    )}
                  </div>

                  {/* Adaptive Probing Panel */}
                  <div
                    className="ic-adaptive-panel space-y-4"
                    data-active={settings.adaptive_enabled ?? false}
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex items-start gap-2.5">
                        <span className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-lg border border-border/75 bg-card text-primary">
                          <Activity className="size-3.5" />
                        </span>
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-sm font-semibold text-foreground">
                              {t(
                                "intelligenceCheck.scheduleCard.adaptiveTitle",
                              )}
                            </span>
                            {settings.adaptive_enabled && (
                              <ValuePill tone="primary">
                                {t(
                                  "intelligenceCheck.scheduleCard.adaptiveEnabledPill",
                                )}
                              </ValuePill>
                            )}
                          </div>
                          <p className="mt-0.5 text-xs leading-relaxed text-muted-foreground">
                            {t("intelligenceCheck.scheduleCard.adaptiveDesc")}
                          </p>
                        </div>
                      </div>
                      <Switch
                        aria-label={t(
                          "intelligenceCheck.scheduleCard.adaptiveTitle",
                        )}
                        checked={settings.adaptive_enabled ?? false}
                        onCheckedChange={(v) => change("adaptive_enabled", v)}
                      />
                    </div>

                    {settings.adaptive_enabled && (
                      <div className="space-y-4 border-t border-border/70 pt-4">
                        <div className="ic-flow-strip">
                          <span className="text-[11px] font-medium text-muted-foreground">
                            {t("intelligenceCheck.scheduleCard.flowBackoff")}
                          </span>
                          <span className="ic-flow-node">
                            {formatIntelligenceDuration(
                              settings.pause_initial_seconds,
                              t,
                            )}
                          </span>
                          <ArrowRight className="size-3 text-muted-foreground" />
                          <span className="text-[11px] text-muted-foreground">
                            {t("intelligenceCheck.scheduleCard.flowDouble")}
                          </span>
                          <ArrowRight className="size-3 text-muted-foreground" />
                          <span className="ic-flow-node">
                            {t("intelligenceCheck.scheduleCard.flowCap", {
                              duration: formatIntelligenceDuration(
                                settings.pause_max_seconds,
                                t,
                              ),
                            })}
                          </span>
                          <span className="mx-1 text-border">|</span>
                          <span className="text-[11px] font-medium text-muted-foreground">
                            {t("intelligenceCheck.scheduleCard.flowRecovery")}
                          </span>
                          <span className="ic-flow-node">
                            {formatIntelligenceDuration(
                              settings.recovery_initial_seconds,
                              t,
                            )}
                          </span>
                          <ArrowRight className="size-3 text-muted-foreground" />
                          <span className="ic-flow-node">
                            {t("intelligenceCheck.scheduleCard.flowMin", {
                              duration: formatIntelligenceDuration(
                                settings.recovery_min_seconds,
                                t,
                              ),
                            })}
                          </span>
                        </div>

                        {adaptiveBoundsError && (
                          <div
                            role="alert"
                            className="flex items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/8 px-3 py-2 text-xs text-destructive"
                          >
                            <AlertTriangle className="size-3.5 shrink-0" />
                            <span>{adaptiveBoundsError}</span>
                          </div>
                        )}

                        <div className="grid gap-4 sm:grid-cols-2">
                          {renderNumericField(
                            "pause_initial_seconds",
                            t(
                              "intelligenceCheck.scheduleCard.pauseInitialSeconds",
                            ),
                            1,
                            2592000,
                            { duration: true },
                          )}
                          {renderNumericField(
                            "pause_max_seconds",
                            t("intelligenceCheck.scheduleCard.pauseMaxSeconds"),
                            1,
                            2592000,
                            { duration: true },
                          )}
                          {renderNumericField(
                            "recovery_initial_seconds",
                            t(
                              "intelligenceCheck.scheduleCard.recoveryInitialSeconds",
                            ),
                            1,
                            2592000,
                            { duration: true },
                          )}
                          {renderNumericField(
                            "recovery_min_seconds",
                            t(
                              "intelligenceCheck.scheduleCard.recoveryMinSeconds",
                            ),
                            1,
                            2592000,
                            { duration: true },
                          )}
                        </div>

                        <p className="text-xs leading-relaxed text-muted-foreground">
                          {t("intelligenceCheck.scheduleCard.adaptiveNote")}
                        </p>
                      </div>
                    )}
                  </div>
                </div>
              </div>

              {/* Card 3: Auto Action Policy */}
              <div id="ic-card-policy" className="ic-card">
                <div className="ic-card-header">
                  <div className="ic-card-heading">
                    <span className="ic-card-icon">
                      <ShieldAlert className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold leading-tight text-foreground">
                        {t("intelligenceCheck.policyCard.title")}
                      </h3>
                      <p className="mt-0.5 text-xs text-muted-foreground">
                        {t("intelligenceCheck.policyCard.subtitle")}
                      </p>
                    </div>
                  </div>
                  <ValuePill
                    tone={settings.action === "none" ? "neutral" : "warning"}
                    dot
                  >
                    {actionTitle}
                  </ValuePill>
                </div>

                <div className="ic-card-body space-y-5">
                  <fieldset className="space-y-2.5">
                    <legend className="text-sm font-medium text-foreground">
                      {t("intelligenceCheck.policyCard.actionLegend")}
                    </legend>
                    <div className="ic-choice-grid">
                      {actionOptions.map((opt) => {
                        const selected = settings.action === opt.value;
                        return (
                          <label
                            key={opt.value}
                            className="ic-choice-card"
                            data-selected={selected}
                          >
                            <input
                              type="radio"
                              name={`${baseId}-action`}
                              value={opt.value}
                              aria-label={opt.title}
                              aria-describedby={`${baseId}-action-${opt.value}-desc`}
                              checked={selected}
                              onChange={() => change("action", opt.value)}
                              className="sr-only"
                            />
                            <span className="flex items-center justify-between gap-2 text-sm font-medium text-foreground">
                              <span>{opt.title}</span>
                              {selected && (
                                <CheckCircle2 className="size-3.5 shrink-0 text-primary" />
                              )}
                            </span>
                            <span id={`${baseId}-action-${opt.value}-desc`} className="text-[11.5px] leading-relaxed text-muted-foreground">
                              {opt.desc}
                            </span>
                          </label>
                        );
                      })}
                    </div>
                  </fieldset>

                  <div className="grid gap-4 sm:grid-cols-2">
                    {renderNumericField(
                      "degrade_threshold",
                      t("intelligenceCheck.policyCard.degradeThreshold"),
                      1,
                      1000,
                      {
                        unitLabel: t(
                          "intelligenceCheck.policyCard.degradeUnit",
                        ),
                      },
                    )}
                    {renderNumericField(
                      "recover_threshold",
                      t("intelligenceCheck.policyCard.recoverThreshold"),
                      1,
                      1000,
                      {
                        unitLabel: t(
                          "intelligenceCheck.policyCard.recoverUnit",
                        ),
                      },
                    )}
                    {intelligenceActionMovesGroups(settings.action) && (
                      <Field
                        id={`${baseId}-target-group`}
                        label={t("intelligenceCheck.policyCard.targetGroup")}
                        className="sm:col-span-2"
                        hint={t("intelligenceCheck.policyCard.targetGroupHint")}
                      >
                        <Select
                          id={`${baseId}-target-group`}
                          aria-label={t(
                            "intelligenceCheck.policyCard.targetGroup",
                          )}
                          value={String(settings.target_group_id || "")}
                          onValueChange={(v) =>
                            change("target_group_id", Number(v))
                          }
                          placeholder={t(
                            "intelligenceCheck.policyCard.targetGroupPlaceholder",
                          )}
                          options={eligibleGroups.map((g) => ({
                            value: String(g.id),
                            label: t(
                              "intelligenceCheck.policyCard.groupOptionLabel",
                              {
                                name: g.name,
                                channel:
                                  CHANNEL_DISPLAY_NAMES[g.channel ?? "codex"] ??
                                  g.channel ??
                                  "Codex",
                              },
                            ),
                          }))}
                        />
                      </Field>
                    )}
                  </div>

                  {/* Live Policy Flow Summary */}
                  {settings.action !== "none" && (
                    <div className="ic-flow-strip">
                      <span className="ic-flow-node text-destructive">
                        <XCircle className="size-3.5" />
                        {t("intelligenceCheck.policyCard.flowDegrade", {
                          count: settings.degrade_threshold,
                        })}
                      </span>
                      <ArrowRight className="size-3.5 text-muted-foreground" />
                      <span className="ic-flow-node text-amber-700 dark:text-amber-300">
                        <PauseCircle className="size-3.5" />
                        {settings.action === "pause"
                          ? t("intelligenceCheck.policyCard.flowPause")
                          : settings.action === "pause_and_switch_group"
                            ? t("intelligenceCheck.policyCard.flowPauseAndSwitchGroup", {
                                name: targetGroupName || t("intelligenceCheck.policyCard.targetGroup"),
                                defaultValue: "禁用业务调度并切入「{{name}}」",
                              })
                            : targetGroupName
                              ? t(
                                  "intelligenceCheck.policyCard.flowSwitchGroup",
                                  { name: targetGroupName },
                                )
                              : t(
                                  "intelligenceCheck.policyCard.flowSwitchGroupFallback",
                                )}
                      </span>
                      <ArrowRight className="size-3.5 text-muted-foreground" />
                      <span className="ic-flow-node text-emerald-700 dark:text-emerald-300">
                        <ShieldCheck className="size-3.5" />
                        {settings.action === "pause"
                          ? t("intelligenceCheck.policyCard.flowRecoverPause", {
                              count: settings.recover_threshold,
                            })
                          : settings.action === "pause_and_switch_group"
                            ? t("intelligenceCheck.policyCard.flowRecoverPauseAndGroup", {
                                count: settings.recover_threshold,
                                defaultValue: "连续 {{count}} 次正常后恢复调度并还原原分组",
                              })
                            : t("intelligenceCheck.policyCard.flowRecoverGroup", {
                                count: settings.recover_threshold,
                              })}
                      </span>
                    </div>
                  )}

                  {/* Target Group Channel Conflict Panel */}
                  {targetConflict && (
                    <div
                      ref={conflictPanel}
                      role="alert"
                      className="space-y-3 rounded-xl border border-destructive/45 bg-destructive/[0.06] p-4 text-sm"
                    >
                      <div className="flex items-start gap-2.5">
                        <AlertTriangle className="mt-0.5 size-4 shrink-0 text-destructive" />
                        <div className="min-w-0 space-y-1">
                          <p className="font-semibold text-foreground">
                            {t("intelligenceCheck.policyCard.conflictTitle", {
                              count: targetConflict.conflict_count,
                            })}
                          </p>
                          <p className="text-xs leading-relaxed text-muted-foreground">
                            {t("intelligenceCheck.policyCard.conflictDesc", {
                              group:
                                groups.find(
                                  (g) =>
                                    g.id === targetConflict.target_group_id,
                                )?.name || `#${targetConflict.target_group_id}`,
                              channel: targetConflict.target_group_channel,
                            })}
                          </p>
                        </div>
                      </div>

                      <ul className="max-h-60 space-y-2 overflow-y-auto overscroll-contain pr-1">
                        {targetConflict.conflicts.map((account) => (
                          <li
                            key={account.account_id}
                            className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border/75 bg-card px-3 py-2"
                          >
                            <span className="min-w-0 break-all text-xs font-medium text-foreground">
                              #{account.account_id} ·{" "}
                              {account.account_name ||
                                t(
                                  "intelligenceCheck.policyCard.unnamedAccount",
                                )}{" "}
                              · {account.channel}
                            </span>
                            <Button
                              type="button"
                              variant="outline"
                              size="xs"
                              disabled={busy}
                              onClick={() => {
                                const next = new URLSearchParams(params);
                                next.delete("run");
                                next.set(
                                  "account_id",
                                  String(account.account_id),
                                );
                                setParams(next);
                              }}
                            >
                              {t(
                                "intelligenceCheck.policyCard.viewAccountChecks",
                              )}
                            </Button>
                          </li>
                        ))}
                      </ul>

                      {targetConflict.conflict_count >
                        targetConflict.conflicts.length && (
                        <p className="text-xs text-muted-foreground">
                          {t("intelligenceCheck.policyCard.conflictMore", {
                            count: targetConflict.conflicts.length,
                          })}
                        </p>
                      )}

                      <div className="flex flex-wrap items-center gap-3 border-t border-destructive/20 pt-3">
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          disabled={busy}
                          onClick={() => void disableConflicts()}
                        >
                          {t("intelligenceCheck.policyCard.disableConflicts", {
                            count: targetConflict.conflicts.length,
                          })}
                        </Button>
                        <p className="text-xs text-muted-foreground">
                          {t(
                            "intelligenceCheck.policyCard.disableConflictsHint",
                          )}
                        </p>
                      </div>
                    </div>
                  )}

                  {/* Collapsible Policy Notes */}
                  <details className="ic-details">
                    <summary>
                      <ChevronRight className="ic-details-chevron size-4" />
                      <span>
                        {t("intelligenceCheck.policyCard.rulesSummary")}
                      </span>
                    </summary>
                    <div className="ic-details-content">
                      <ul className="list-disc space-y-1 pl-4">
                        <li>{t("intelligenceCheck.policyCard.rule1")}</li>
                        <li>{t("intelligenceCheck.policyCard.rule2")}</li>
                        <li>{t("intelligenceCheck.policyCard.rule3")}</li>
                        <li>{t("intelligenceCheck.policyCard.rule4")}</li>
                        <li>{t("intelligenceCheck.policyCard.ruleCombined", {
                          defaultValue: "业务禁用不改账号的人工启用状态；转移分组时保存原分组。组合处置达到恢复次数后解除禁用并还原分组。",
                        })}</li>
                      </ul>
                    </div>
                  </details>
                </div>
              </div>
            </section>

            {/* Right Column: Question Bank (Sticky on wide screens) */}
            <section
              aria-labelledby="intelligence-questions-title"
              className="ic-questions-col min-w-0 space-y-4"
            >
              <div className="space-y-1.5">
                <div className="ic-section-head">
                  <div className="ic-section-title-group">
                    <h2
                      id="intelligence-questions-title"
                      className="ic-section-title"
                    >
                      {t("intelligenceCheck.questionsSection.title")}
                    </h2>
                    <ValuePill
                      tone={
                        settings.enabled && enabledQuestionCount === 0
                          ? "warning"
                          : enabledQuestionCount > 0
                            ? "success"
                            : "neutral"
                      }
                    >
                      {t("intelligenceCheck.questionsSection.enabledRatio", {
                        enabled: enabledQuestionCount,
                        total: settings.questions.length,
                      })}
                    </ValuePill>
                  </div>
                </div>

                <p className="ic-section-caption">
                  {t("intelligenceCheck.questionsSection.caption")}
                </p>
              </div>

              <div className="ic-card">
                <div className="ic-card-header">
                  <div className="ic-card-heading">
                    <span className="ic-card-icon">
                      <BookOpenCheck className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold leading-tight text-foreground">
                        {t("intelligenceCheck.questionsSection.listTitle")}
                      </h3>
                      <p className="mt-0.5 text-xs text-muted-foreground">
                        {t("intelligenceCheck.questionsSection.listSummary", {
                          total: settings.questions.length,
                          enabled: enabledQuestionCount,
                        })}
                      </p>
                    </div>
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={addQuestion}
                  >
                    <Plus className="size-4" />
                    {t("intelligenceCheck.questionsSection.addQuestion")}
                  </Button>
                </div>

                <div className="ic-card-body space-y-3.5">
                  {/* Show search/filter bar once bank has 3+ questions */}
                  {settings.questions.length >= 3 && (
                    <search className="flex flex-wrap items-center gap-2">
                      <div className="relative min-w-0 flex-1">
                        <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
                        <Input
                          type="search"
                          value={questionQuery}
                          onChange={(e) => setQuestionQuery(e.target.value)}
                          placeholder={t(
                            "intelligenceCheck.questionsSection.searchPlaceholder",
                          )}
                          aria-label={t(
                            "intelligenceCheck.questionsSection.searchAria",
                          )}
                          className="h-8.5 pl-8 pr-8 text-xs"
                        />
                        {questionQuery && (
                          <button
                            type="button"
                            aria-label={t(
                              "intelligenceCheck.questionsSection.clearSearchAria",
                            )}
                            onClick={() => setQuestionQuery("")}
                            className="absolute top-1/2 right-2 -translate-y-1/2 rounded p-0.5 text-muted-foreground hover:text-foreground"
                          >
                            <X className="size-3.5" />
                          </button>
                        )}
                      </div>
                      <Button
                        type="button"
                        variant={onlyEnabledQuestions ? "secondary" : "outline"}
                        size="sm"
                        aria-pressed={onlyEnabledQuestions}
                        onClick={() => setOnlyEnabledQuestions((v) => !v)}
                        className="h-8.5 text-xs"
                      >
                        {t("intelligenceCheck.questionsSection.onlyEnabled")}
                      </Button>
                    </search>
                  )}

                  {visibleQuestions.length > 0 && (
                    <div className="space-y-3">
                      {visibleQuestions.map(({ item: q, index }) => {
                        const isEditing = question?.id === q.id;
                        const isQuestionDirty =
                          savedQuestionMap.get(q.id) !== JSON.stringify(q);
                        const expectedPreview = q.expected_answer
                          ? q.expected_answer.length > 36
                            ? `${q.expected_answer.slice(0, 36)}…`
                            : q.expected_answer
                          : t(
                              "intelligenceCheck.questionsSection.expectedEmpty",
                            );

                        return (
                          <article
                            key={q.id}
                            className="ic-question-card"
                            data-enabled={q.enabled}
                            data-editing={isEditing}
                          >
                            <div className="ic-question-body">
                              <div className="ic-question-head">
                                <div className="flex min-w-0 flex-1 items-center gap-2">
                                  <span
                                    className={cn(
                                      "inline-flex h-5.5 min-w-6 shrink-0 items-center justify-center rounded-md border px-1.5 font-mono text-[11px] font-semibold tabular-nums",
                                      q.enabled
                                        ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                                        : "border-border/80 bg-muted/60 text-muted-foreground",
                                    )}
                                    title={t(
                                      "intelligenceCheck.questionsSection.orderTitle",
                                      { index: index + 1 },
                                    )}
                                  >
                                    #{index + 1}
                                  </span>
                                  <span className="truncate text-sm font-semibold text-foreground">
                                    {q.name ||
                                      t(
                                        "intelligenceCheck.questionsSection.unnamedQuestion",
                                      )}
                                  </span>
                                  <span
                                    className={cn(
                                      "inline-flex shrink-0 items-center gap-1 rounded-full px-1.5 py-0.5 text-[10.5px] font-medium",
                                      q.enabled
                                        ? "bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                                        : "bg-muted text-muted-foreground",
                                    )}
                                  >
                                    <span
                                      className={cn(
                                        "size-1.5 rounded-full",
                                        q.enabled
                                          ? "bg-emerald-500"
                                          : "bg-muted-foreground/50",
                                      )}
                                    />
                                    {q.enabled
                                      ? t(
                                          "intelligenceCheck.questionsSection.enabledBadge",
                                        )
                                      : t(
                                          "intelligenceCheck.questionsSection.disabledBadge",
                                        )}
                                  </span>
                                  {isQuestionDirty && (
                                    <span className="inline-flex shrink-0 items-center rounded-full bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300">
                                      {t(
                                        "intelligenceCheck.questionsSection.unsavedBadge",
                                      )}
                                    </span>
                                  )}
                                </div>
                                <Switch
                                  aria-label={t(
                                    "intelligenceCheck.questionsSection.enableAria",
                                    { name: q.name },
                                  )}
                                  checked={q.enabled}
                                  onCheckedChange={(enabled) =>
                                    change(
                                      "questions",
                                      settings.questions.map((item) =>
                                        item.id === q.id
                                          ? { ...item, enabled }
                                          : item,
                                      ),
                                    )
                                  }
                                />
                              </div>

                              {!isEditing && (
                                <div className="ic-question-prompt-box">
                                  <p className="ic-question-prompt-text">
                                    {q.prompt.trim() ||
                                      t(
                                        "intelligenceCheck.questionsSection.emptyPromptHint",
                                      )}
                                  </p>
                                </div>
                              )}

                              <div className="ic-question-specs">
                                <span className="ic-question-spec font-medium">
                                  {t(
                                    `intelligenceCheck.matchMode.${q.match_mode}`,
                                  )}
                                </span>
                                <span
                                  className="ic-question-spec font-mono tabular-nums"
                                  title={`${q.max_duration_ms} ms`}
                                >
                                  <Clock3
                                    aria-hidden="true"
                                    className="size-3 shrink-0 opacity-75"
                                  />
                                  ≤{" "}
                                  {formatIntelligenceDurationMs(
                                    q.max_duration_ms,
                                    t,
                                  )}
                                </span>
                                <span className="ic-question-spec ic-question-spec-expected font-mono">
                                  <span className="font-sans text-[10.5px] opacity-80">
                                    {t(
                                      "intelligenceCheck.questionsSection.expectedLabel",
                                    )}
                                  </span>
                                  <span className="truncate">
                                    {expectedPreview}
                                  </span>
                                </span>
                              </div>
                            </div>

                            <div className="ic-question-footer">
                              <div className="flex items-center gap-0.5">
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={t(
                                    "intelligenceCheck.questionsSection.moveUpAria",
                                    { name: q.name },
                                  )}
                                  title={t(
                                    "intelligenceCheck.questionsSection.moveUp",
                                  )}
                                  disabled={index === 0}
                                  onClick={() => reorder(index, -1)}
                                  className="size-7 text-muted-foreground hover:text-foreground"
                                >
                                  <ArrowUp className="size-3.5" />
                                </Button>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={t(
                                    "intelligenceCheck.questionsSection.moveDownAria",
                                    { name: q.name },
                                  )}
                                  title={t(
                                    "intelligenceCheck.questionsSection.moveDown",
                                  )}
                                  disabled={
                                    index === settings.questions.length - 1
                                  }
                                  onClick={() => reorder(index, 1)}
                                  className="size-7 text-muted-foreground hover:text-foreground"
                                >
                                  <ArrowDown className="size-3.5" />
                                </Button>
                                <span
                                  aria-hidden="true"
                                  className="mx-1 h-3.5 w-px bg-border/80"
                                />
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={t(
                                    "intelligenceCheck.questionsSection.duplicateAria",
                                    { name: q.name },
                                  )}
                                  title={t(
                                    "intelligenceCheck.questionsSection.duplicate",
                                  )}
                                  onClick={() => duplicateQuestion(q)}
                                  className="size-7 text-muted-foreground hover:text-foreground"
                                >
                                  <Copy className="size-3.5" />
                                </Button>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={t(
                                    "intelligenceCheck.questionsSection.deleteAria",
                                    { name: q.name },
                                  )}
                                  title={t(
                                    "intelligenceCheck.questionsSection.delete",
                                  )}
                                  className="size-7 text-muted-foreground hover:text-destructive"
                                  onClick={() => {
                                    change(
                                      "questions",
                                      settings.questions.filter(
                                        (item) => item.id !== q.id,
                                      ),
                                    );
                                    if (editor === q.id) setEditor(null);
                                  }}
                                >
                                  <Trash2 className="size-3.5" />
                                </Button>
                              </div>

                              <Button
                                type="button"
                                variant={isEditing ? "secondary" : "outline"}
                                size="xs"
                                aria-expanded={isEditing}
                                onClick={() => {
                                  setEditor(isEditing ? null : q.id);
                                  setSampleOutput("");
                                }}
                                className="h-7 gap-1.5 px-2.5 text-xs"
                              >
                                {isEditing ? (
                                  <>
                                    <ChevronUp
                                      aria-hidden="true"
                                      className="size-3.5"
                                    />
                                    {t(
                                      "intelligenceCheck.questionsSection.collapse",
                                    )}
                                  </>
                                ) : (
                                  <>
                                    <Pencil
                                      aria-hidden="true"
                                      className="size-3"
                                    />
                                    {t(
                                      "intelligenceCheck.questionsSection.edit",
                                    )}
                                  </>
                                )}
                              </Button>
                            </div>

                            {isEditing && question && (
                              <div className="ic-question-editor space-y-4">
                                <div className="grid gap-4 sm:grid-cols-2">
                                  <Field
                                    id={`${baseId}-q-name-${q.id}`}
                                    label={t(
                                      "intelligenceCheck.questionsSection.nameLabel",
                                    )}
                                  >
                                    <Input
                                      id={`${baseId}-q-name-${q.id}`}
                                      value={question.name}
                                      placeholder={t(
                                        "intelligenceCheck.questionsSection.namePlaceholder",
                                      )}
                                      onChange={(e) =>
                                        editQuestion({ name: e.target.value })
                                      }
                                    />
                                  </Field>

                                  <Field
                                    id={`${baseId}-q-mode-${q.id}`}
                                    label={t(
                                      "intelligenceCheck.questionsSection.matchModeLabel",
                                    )}
                                  >
                                    <Select
                                      id={`${baseId}-q-mode-${q.id}`}
                                      aria-label={t(
                                        "intelligenceCheck.questionsSection.matchModeLabel",
                                      )}
                                      value={question.match_mode}
                                      onValueChange={(v) =>
                                        editQuestion({
                                          match_mode:
                                            v as IntelligenceQuestion["match_mode"],
                                        })
                                      }
                                      options={matchModeOptions}
                                    />
                                  </Field>

                                  <Field
                                    id={`${baseId}-q-prompt-${q.id}`}
                                    label={t(
                                      "intelligenceCheck.questionsSection.promptLabel",
                                    )}
                                    className="sm:col-span-2"
                                    meta={
                                      <span className="ic-field-meta">
                                        {t(
                                          "intelligenceCheck.questionsSection.promptLength",
                                          { count: question.prompt.length },
                                        )}
                                      </span>
                                    }
                                  >
                                    <textarea
                                      id={`${baseId}-q-prompt-${q.id}`}
                                      rows={6}
                                      className="ic-textarea"
                                      placeholder={t(
                                        "intelligenceCheck.questionsSection.promptPlaceholder",
                                      )}
                                      value={question.prompt}
                                      onChange={(e) =>
                                        editQuestion({ prompt: e.target.value })
                                      }
                                    />
                                  </Field>

                                  <Field
                                    id={`${baseId}-q-expected-${q.id}`}
                                    label={t(
                                      "intelligenceCheck.questionsSection.expectedInputLabel",
                                    )}
                                    error={regexIssue || undefined}
                                    hint={
                                      question.match_mode === "regex"
                                        ? t(
                                            "intelligenceCheck.questionsSection.expectedRegexHint",
                                          )
                                        : t(
                                            "intelligenceCheck.questionsSection.expectedTextHint",
                                          )
                                    }
                                  >
                                    <Input
                                      id={`${baseId}-q-expected-${q.id}`}
                                      value={question.expected_answer}
                                      autoCorrect="off"
                                      autoCapitalize="none"
                                      spellCheck={false}
                                      aria-invalid={
                                        Boolean(regexIssue) || undefined
                                      }
                                      className="font-mono text-xs"
                                      onChange={(e) =>
                                        editQuestion({
                                          expected_answer: e.target.value,
                                        })
                                      }
                                    />
                                  </Field>

                                  <Field
                                    id={`${baseId}-q-duration-${q.id}`}
                                    label={t(
                                      "intelligenceCheck.questionsSection.durationLabel",
                                    )}
                                    meta={
                                      <span className="ic-field-meta">
                                        {formatIntelligenceDurationMs(
                                          question.max_duration_ms,
                                          t,
                                        )}
                                      </span>
                                    }
                                  >
                                    <Input
                                      id={`${baseId}-q-duration-${q.id}`}
                                      type="number"
                                      inputMode="numeric"
                                      min={1}
                                      value={question.max_duration_ms}
                                      className="font-mono tabular-nums"
                                      onChange={(e) =>
                                        editQuestion({
                                          max_duration_ms: Number(
                                            e.target.value,
                                          ),
                                        })
                                      }
                                    />
                                    <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                                      {DURATION_PRESETS_MS.map((preset) => (
                                        <button
                                          key={preset}
                                          type="button"
                                          className="ic-preset-chip"
                                          data-active={
                                            question.max_duration_ms === preset
                                          }
                                          onClick={() =>
                                            editQuestion({
                                              max_duration_ms: preset,
                                            })
                                          }
                                        >
                                          {preset / 1000}s
                                        </button>
                                      ))}
                                    </div>
                                  </Field>
                                </div>

                                {/* Local Answer Match Sandbox */}
                                <details className="ic-details">
                                  <summary>
                                    <ChevronRight className="ic-details-chevron size-4" />
                                    <Sparkles className="size-3.5 text-primary" />
                                    <span>
                                      {t(
                                        "intelligenceCheck.questionsSection.testerSummary",
                                      )}
                                    </span>
                                  </summary>
                                  <div className="ic-details-content space-y-2.5">
                                    <Input
                                      value={sampleOutput}
                                      onChange={(e) =>
                                        setSampleOutput(e.target.value)
                                      }
                                      placeholder={t(
                                        "intelligenceCheck.questionsSection.testerPlaceholder",
                                      )}
                                      aria-label={t(
                                        "intelligenceCheck.questionsSection.testerAria",
                                      )}
                                      className="h-8.5 font-mono text-xs"
                                    />
                                    {matchPreview && (
                                      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border/75 bg-card px-3 py-2 text-xs">
                                        <span
                                          className={cn(
                                            "inline-flex items-center gap-1.5 font-medium",
                                            matchPreview.error
                                              ? "text-destructive"
                                              : matchPreview.matched
                                                ? "text-emerald-700 dark:text-emerald-400"
                                                : "text-destructive",
                                          )}
                                        >
                                          {matchPreview.matched ? (
                                            <CheckCircle2 className="size-3.5" />
                                          ) : (
                                            <XCircle className="size-3.5" />
                                          )}
                                          {matchPreview.error
                                            ? t(
                                                "intelligenceCheck.questionsSection.testerInvalid",
                                                { error: matchPreview.error },
                                              )
                                            : matchPreview.matched
                                              ? t(
                                                  "intelligenceCheck.questionsSection.testerPassed",
                                                )
                                              : t(
                                                  "intelligenceCheck.questionsSection.testerFailed",
                                                )}
                                        </span>
                                        <span className="truncate font-mono text-[11px] text-muted-foreground">
                                          {t(
                                            "intelligenceCheck.questionsSection.testerNormalized",
                                            {
                                              value:
                                                matchPreview.normalizedOutput ||
                                                t(
                                                  "intelligenceCheck.questionsSection.testerEmptyValue",
                                                ),
                                            },
                                          )}
                                        </span>
                                      </div>
                                    )}
                                  </div>
                                </details>
                              </div>
                            )}
                          </article>
                        );
                      })}
                    </div>
                  )}

                  {settings.questions.length > 0 &&
                    visibleQuestions.length === 0 && (
                      <div className="rounded-xl border border-dashed border-border bg-muted/20 px-4 py-8 text-center text-sm text-muted-foreground">
                        <p>
                          {t("intelligenceCheck.questionsSection.noMatch")}
                        </p>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="mt-3"
                          onClick={() => {
                            setQuestionQuery("");
                            setOnlyEnabledQuestions(false);
                          }}
                        >
                          {t("intelligenceCheck.questionsSection.resetFilter")}
                        </Button>
                      </div>
                    )}

                  {!settings.questions.length && (
                    <div className="flex flex-col items-center justify-center gap-3 rounded-xl border border-dashed border-border bg-muted/20 px-6 py-10 text-center">
                      <div className="flex size-11 items-center justify-center rounded-xl bg-muted/70 text-muted-foreground">
                        <BookOpenCheck className="size-5" />
                      </div>
                      <p className="max-w-xs text-sm leading-relaxed text-muted-foreground">
                        {t("intelligenceCheck.questionsSection.emptyList")}
                      </p>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={addQuestion}
                      >
                        <Plus className="size-4" />
                        {t("intelligenceCheck.questionsSection.addFirst")}
                      </Button>
                    </div>
                  )}
                </div>

                {settings.questions.length > 0 && (
                  <div className="ic-rotation-footer">
                    {enabledQuestionCount > 0 ? (
                      <>
                        <span className="shrink-0 font-medium text-foreground/80">
                          {t(
                            "intelligenceCheck.questionsSection.rotationOrder",
                          )}
                        </span>
                        {settings.questions
                          .map((q, i) => ({ q, i }))
                          .filter(({ q }) => q.enabled)
                          .map(({ q, i }, pos) => (
                            <span
                              key={q.id}
                              className="inline-flex items-center gap-1.5"
                            >
                              {pos > 0 && (
                                <ArrowRight className="size-3 text-muted-foreground/70" />
                              )}
                              <span className="inline-flex items-center gap-1 rounded-md border border-border/75 bg-card px-1.5 py-0.5 text-[11px] text-foreground">
                                <span className="font-mono text-[10px] text-muted-foreground">
                                  #{i + 1}
                                </span>
                                <span className="max-w-28 truncate">
                                  {q.name ||
                                    t(
                                      "intelligenceCheck.questionsSection.unnamedShort",
                                    )}
                                </span>
                              </span>
                            </span>
                          ))}
                      </>
                    ) : (
                      <span className="inline-flex items-center gap-1.5 text-amber-700 dark:text-amber-300">
                        <AlertTriangle className="size-3.5 shrink-0" />
                        <span>
                          {t(
                            "intelligenceCheck.questionsSection.noEnabledWarning",
                          )}
                        </span>
                      </span>
                    )}
                  </div>
                )}
              </div>
            </section>
          </div>
        </>
      )}
        </Tabs.Content>
        <Tabs.Content value="policies" className="space-y-6">
          {settings && (
            <>
              <p className="text-sm text-muted-foreground">
                {settings.enabled
                  ? t("intelligenceCheck.policies.masterEnabled", { defaultValue: "自动检测总开关已开启。" })
                  : t("intelligenceCheck.policies.masterDisabled", { defaultValue: "自动检测总开关已关闭，独立策略不会自动执行。" })}{" "}
                <Button variant="link" size="sm" className="h-auto px-0" onClick={() => setTab("config")}>
                  {t("intelligenceCheck.policies.viewMasterSwitch", { defaultValue: "查看总开关" })}
                </Button>
              </p>
              <div className="flex flex-wrap items-start justify-between gap-4 rounded-lg border px-4 py-3">
                <div className="max-w-3xl space-y-1">
                  <label htmlFor={`${baseId}-rules-only`} className="text-sm font-medium">
                    {t("intelligenceCheck.policies.rulesOnly", { defaultValue: "只对命中独立策略的账号自动检测" })}
                  </label>
                  <p id={`${baseId}-rules-only-hint`} className="text-xs text-muted-foreground">
                    {t("intelligenceCheck.policies.rulesOnlyHint", { defaultValue: "关闭时，未命中账号使用全局配置。开启后，未命中账号不再创建自动检测；已处置账号仍可检测恢复，不影响手动检测。" })}
                  </p>
                </div>
                <Switch
                  id={`${baseId}-rules-only`}
                  aria-describedby={`${baseId}-rules-only-hint`}
                  checked={!!settings.rules_only}
                  disabled={busy}
                  onCheckedChange={(value) => change("rules_only", value)}
                />
              </div>
              <p className="text-xs text-muted-foreground">
                {t("intelligenceCheck.policies.existingAccountsHint", { defaultValue: "匹配分组不等于匹配同名套餐。已有账号还需开启自己的检测开关，可按分组筛选并批量开启。" })}{" "}
                <Button variant="link" size="sm" className="h-auto px-0" onClick={() => setTab("batch")}>
                  {tabs[3][1]}
                </Button>
              </p>
              <IntelligenceRules
                settings={settings}
                saved={saved}
                groups={groups}
                dirty={dirty}
                disabled={busy}
                onChange={(rules) => change("rules", rules)}
              />
            </>
          )}
        </Tabs.Content>
        <Tabs.Content value="history">
          <IntelligenceHistory groups={groups} onRun={(id) => {
            const next = new URLSearchParams(params);
            next.set("run", String(id));
            setParams(next);
          }} />
        </Tabs.Content>
        <Tabs.Content value="batch">
          <IntelligenceBatch groups={groups} />
        </Tabs.Content>
      </Tabs.Root>

      {/* Floating Unsaved Changes Action Bar */}
      {canEditSettings && dirty && settings && (
        <div className="ic-save-bar" role="status" aria-live="polite">
          <div className="ic-save-bar-inner">
            <div className="flex min-w-0 items-center gap-2.5">
              <span className="size-2 shrink-0 animate-pulse rounded-full bg-amber-500" />
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-2 text-xs font-semibold text-foreground">
                  <span>{t("intelligenceCheck.saveBar.title")}</span>
                  <span className="ic-kbd hidden sm:inline-flex">⌘/Ctrl+S</span>
                </div>
                {changedSections.length > 0 && (
                  <p className="mt-0.5 truncate text-[11px] text-muted-foreground">
                    {t("intelligenceCheck.saveBar.changed", {
                      sections: changedSections.join(" · "),
                    })}
                  </p>
                )}
              </div>
            </div>
            <div className="flex shrink-0 items-center gap-2 max-[540px]:w-full">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={busy}
                onClick={discardChanges}
                className="max-[540px]:flex-1"
              >
                <RotateCcw className="size-3.5" />
                {t("intelligenceCheck.saveBar.discard")}
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={busy}
                onClick={() => void save()}
                className="max-[540px]:flex-1"
              >
                {busy ? (
                  <Loader2 className="size-3.5 animate-spin" />
                ) : (
                  <Save className="size-3.5" />
                )}
                {t("intelligenceCheck.saveBar.saveNow")}
              </Button>
            </div>
          </div>
        </div>
      )}

      <AccountIntelligenceHistoryDialog
        accountID={runID ? null : (accountID ?? null)}
        onClose={() => {
          const next = new URLSearchParams(params);
          next.delete("account_id");
          setParams(next);
        }}
      />
      <IntelligenceRunDialog
        id={runID}
        onClose={() => {
          const next = new URLSearchParams(params);
          next.delete("run");
          setParams(next);
        }}
      />
    </div>
  );
}
