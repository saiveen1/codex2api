import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useTranslation } from "react-i18next";
import { ChevronDown, MapPin, Check, Users } from "lucide-react";

import { PROXY_POOL_CHANGED, type ProxyRow } from "../api";
import { formatProxyDisplayURL, formatProxyIdentity, proxyIsSelectable } from "../lib/accountProxyBinding";
import { cn } from "@/lib/utils";

interface ProxyPoolSelectProps {
  proxies: ProxyRow[];
  onSelect: (url: string) => void;
  /** 当前已选代理 URL(受控回显);与某条代理 URL 一致时该项高亮并在触发器回显。 */
  value?: string;
  disabled?: boolean;
  className?: string;
  accountId?: number;
  manualBinding?: boolean;
  groupedAccess?: { exclusiveDisabledReason: (proxy: ProxyRow) => string | undefined };
}

const DROPDOWN_GAP = 6;
const DROPDOWN_MAX_HEIGHT = 256;
const VIEWPORT_PADDING = 8;

interface DropdownPosition {
  top: number;
  left: number;
  width: number;
  maxHeight: number;
  openUp: boolean;
}

// Radix Dialog 的 remove-scroll 会拦截 portal 菜单上的原生滚轮,手动驱动 scrollTop。
function applyManualScroll(el: HTMLElement, deltaY: number): boolean {
  if (el.scrollHeight <= el.clientHeight + 1 || deltaY === 0) return false;
  const maxTop = el.scrollHeight - el.clientHeight;
  const next = Math.min(maxTop, Math.max(0, el.scrollTop + deltaY));
  if (next === el.scrollTop) return false;
  el.scrollTop = next;
  return true;
}

// ProxyPoolSelect 是账号表单里"从代理池选一条代理"的下拉。
// 自定义渲染:每项用徽章展示 📍地点 + 空闲(绿)/已绑定 N(琥珀),空闲优先置顶;
// 选中后触发器回显所选代理(label/url + 地点),让用户明确知道选了哪条。
// 列表通过 portal 以 fixed 定位挂到 body:该字段常出现在弹窗底部,若用 absolute
// 会被弹窗 body 的 overflow 裁掉、压在 footer 按钮下;空间不够时自动向上翻。
export function ProxyPoolSelect({
  proxies,
  onSelect,
  value,
  disabled = false,
  className,
  accountId,
  manualBinding = false,
  groupedAccess,
}: ProxyPoolSelectProps) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [accessFilter, setAccessFilter] = useState<"all" | "shared" | "exclusive">("all");
  const [position, setPosition] = useState<DropdownPosition | null>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const dropdownRef = useRef<HTMLDivElement>(null);
  const touchStartRef = useRef<{ y: number } | null>(null);

  const computePosition = useCallback(() => {
    const anchor = rootRef.current;
    if (!anchor) return;
    const rect = anchor.getBoundingClientRect();
    const viewportHeight = window.innerHeight;
    const viewportWidth = window.innerWidth;
    const spaceBelow = viewportHeight - rect.bottom - DROPDOWN_GAP - VIEWPORT_PADDING;
    const spaceAbove = rect.top - DROPDOWN_GAP - VIEWPORT_PADDING;
    const preferUp = spaceBelow < Math.min(DROPDOWN_MAX_HEIGHT, 160) && spaceAbove > spaceBelow;
    const maxHeight = Math.max(120, Math.min(DROPDOWN_MAX_HEIGHT, preferUp ? spaceAbove : spaceBelow));
    const width = Math.min(Math.max(rect.width, 240), viewportWidth - VIEWPORT_PADDING * 2);
    const maxLeft = viewportWidth - width - VIEWPORT_PADDING;
    const left = Math.min(Math.max(VIEWPORT_PADDING, rect.left), Math.max(VIEWPORT_PADDING, maxLeft));
    setPosition({
      top: preferUp ? rect.top - DROPDOWN_GAP : rect.bottom + DROPDOWN_GAP,
      left,
      width,
      maxHeight,
      openUp: preferUp,
    });
  }, []);

  useLayoutEffect(() => {
    if (!open) {
      setPosition(null);
      return;
    }
    computePosition();
  }, [open, computePosition, proxies.length]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: PointerEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (rootRef.current?.contains(target) || dropdownRef.current?.contains(target)) return;
      setOpen(false);
    };
    // Radix Dialog 在 capture 阶段就处理了 Escape;这里只负责收起下拉,
    // "按 Esc 不要顺带关掉弹窗"由 DialogContent 的 onEscapeKeyDown 依据
    // data-select-dropdown 是否在场来阻止。
    const onEsc = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    const onReposition = () => computePosition();
    const onWheel = (e: WheelEvent) => {
      const list = dropdownRef.current;
      const target = e.target as Node | null;
      if (!list || !target || !list.contains(target)) return;
      if (applyManualScroll(list, e.deltaY)) e.preventDefault();
    };
    // 触屏滑动：与 wheel 相同，react-remove-scroll 会 preventDefault 掉原生
    // touchmove，这里在 capture 阶段手动改 scrollTop。
    const onTouchStart = (e: TouchEvent) => {
      const list = dropdownRef.current;
      const target = e.target as Node | null;
      if (!list || !target || !list.contains(target)) return;
      const touch = e.touches[0];
      if (!touch) return;
      touchStartRef.current = { y: touch.clientY };
    };
    const onTouchMove = (e: TouchEvent) => {
      const list = dropdownRef.current;
      const start = touchStartRef.current;
      if (!list || !start) return;
      const target = e.target as Node | null;
      if (!target || !list.contains(target)) return;
      const touch = e.touches[0];
      if (!touch) return;
      const deltaY = start.y - touch.clientY;
      touchStartRef.current = { y: touch.clientY };
      if (applyManualScroll(list, deltaY)) e.preventDefault();
    };
    document.addEventListener("pointerdown", onDown);
    document.addEventListener("keydown", onEsc);
    window.addEventListener("resize", onReposition);
    window.addEventListener("scroll", onReposition, true);
    document.addEventListener("wheel", onWheel, { passive: false, capture: true });
    document.addEventListener("touchstart", onTouchStart, { passive: true, capture: true });
    document.addEventListener("touchmove", onTouchMove, { passive: false, capture: true });
    return () => {
      document.removeEventListener("pointerdown", onDown);
      document.removeEventListener("keydown", onEsc);
      window.removeEventListener("resize", onReposition);
      window.removeEventListener("scroll", onReposition, true);
      document.removeEventListener("wheel", onWheel, true);
      document.removeEventListener("touchstart", onTouchStart, true);
      document.removeEventListener("touchmove", onTouchMove, true);
      touchStartRef.current = null;
    };
  }, [open, computePosition]);

  // 空闲(bound_count=0)优先,其余按绑定数升序,负载最轻的排前面。
  const grouped = Boolean(groupedAccess);
  const sorted = useMemo(
    () => proxies.filter((proxy) => (grouped && proxy.exclusive) || proxyIsSelectable(proxy, accountId, manualBinding)).sort((a, b) => (a.bound_count ?? 0) - (b.bound_count ?? 0)),
    [proxies, accountId, manualBinding, grouped],
  );
  const mixed = !grouped && sorted.some((proxy) => proxy.exclusive) && sorted.some((proxy) => !proxy.exclusive);
  const filtered = sorted.filter((proxy) => !mixed || accessFilter === "all" || Boolean(proxy.exclusive) === (accessFilter === "exclusive"));
  const selected = useMemo(
    () => (value ? proxies.find((p) => p.url === value.trim()) : undefined),
    [proxies, value],
  );


  const IdleBadge = () => (
    <span className="inline-flex shrink-0 items-center rounded-full bg-emerald-500/12 px-1.5 py-0.5 text-[10px] font-medium text-emerald-600 dark:text-emerald-400">
      {t("proxies.idle")}
    </span>
  );
  const BoundBadge = ({ count }: { count: number }) => (
    <span className="inline-flex shrink-0 items-center rounded-full bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-medium text-amber-600 dark:text-amber-400">
      {t("proxies.boundCount", { count })}
    </span>
  );
  const ExclusiveBoundBadge = ({ count }: { count: number }) => (
    <span className="inline-flex shrink-0 items-center gap-1 rounded-full border border-border bg-muted px-1.5 py-0.5 text-[10px] font-medium text-muted-foreground">
      <Users className="size-3" aria-hidden="true" />
      {t("oauthRuntimeProxy.boundAccounts", { count })}
    </span>
  );
  const LocationTag = ({ loc }: { loc: string }) => (
    <span className="inline-flex shrink-0 items-center gap-0.5 text-[10px] text-muted-foreground">
      <MapPin className="size-2.5" />
      {loc}
    </span>
  );

  const selectedLoc = selected?.test_location?.trim();
  const exclusiveDisabledReason = (proxy: ProxyRow) => proxy.exclusive ? groupedAccess?.exclusiveDisabledReason(proxy) : undefined;
  const selectedDisabledReason = selected && exclusiveDisabledReason(selected);
  const selectedUnavailable = selected && (grouped && selected.exclusive ? Boolean(selectedDisabledReason) : !proxyIsSelectable(selected, accountId, manualBinding));

  const renderOption = (proxy: ProxyRow) => {
    const count = proxy.bound_count ?? 0;
    const loc = proxy.test_location?.trim();
    const name = formatProxyIdentity(proxy);
    const active = selected?.url === proxy.url;
    const reason = exclusiveDisabledReason(proxy);
    return (
      <button
        key={proxy.url}
        type="button"
        role="option"
        aria-selected={active}
        disabled={Boolean(reason)}
        title={[name, formatProxyDisplayURL(proxy.url), t(grouped && proxy.exclusive ? "oauthRuntimeProxy.boundAccounts" : "proxies.boundCount", { count }), reason].filter(Boolean).join("\n")}
        onClick={() => {
          onSelect(proxy.url);
          setOpen(false);
        }}
        className={cn(
          "flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left transition-colors hover:bg-muted",
          active && "bg-primary/8",
          reason && "cursor-not-allowed opacity-60 hover:bg-transparent",
        )}
      >
        <span className="flex w-4 shrink-0 justify-center">
          {active ? <Check className="size-3.5 text-primary" /> : null}
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="break-words text-[13px] font-medium text-foreground">{name}</span>
            {!grouped && <span className="shrink-0 text-[10px] text-muted-foreground">{t(proxy.exclusive ? "proxySubscriptions.exclusive" : "proxySubscriptions.shared")}</span>}
            {grouped && proxy.exclusive ? <ExclusiveBoundBadge count={count} /> : count === 0 ? <IdleBadge /> : <BoundBadge count={count} />}
          </span>
          <span className="flex items-center gap-2 text-[11px] text-muted-foreground">
            {loc ? <LocationTag loc={loc} /> : null}
            <span className="truncate font-mono opacity-80">{formatProxyDisplayURL(proxy.url)}</span>
          </span>
          {reason && <span className="block text-xs text-muted-foreground">{reason}</span>}
        </span>
      </button>
    );
  };

  const dropdown =
    open && position
      ? createPortal(
          <div
            ref={dropdownRef}
            data-select-dropdown="true"
            className="pointer-events-auto fixed z-[1000] overflow-y-auto overscroll-contain rounded-lg border border-border bg-popover p-1 shadow-lg [scrollbar-width:thin]"
            style={
              position.openUp
                ? {
                    left: position.left,
                    width: position.width,
                    bottom: window.innerHeight - position.top,
                    maxHeight: position.maxHeight,
                  }
                : {
                    left: position.left,
                    width: position.width,
                    top: position.top,
                    maxHeight: position.maxHeight,
                  }
            }
          >
            {mixed && <div className="flex gap-1 border-b border-border p-1" role="group" aria-label={t("proxies.filterAll")}>
              {(["all", "shared", "exclusive"] as const).map((filter) => <button key={filter} type="button" aria-pressed={accessFilter === filter} onClick={() => setAccessFilter(filter)} className={cn("rounded px-2 py-1 text-xs", accessFilter === filter && "bg-muted font-semibold")}>{t(filter === "all" ? "proxies.filterAll" : `proxySubscriptions.${filter}`)}</button>)}
            </div>}
            <div role="listbox" aria-label={t("proxies.selectFromPool")}>
              {sorted.length === 0 && <div role="status" className="px-3 py-2 text-sm text-muted-foreground">{t("proxies.noSelectable")}</div>}
              {grouped ? (["exclusive", "shared"] as const).map((access) => {
                const options = sorted.filter((proxy) => Boolean(proxy.exclusive) === (access === "exclusive"));
                if (options.length === 0) return null;
                const heading = t(`oauthRuntimeProxy.${access}`);
                return <div key={access} role="group" aria-label={heading} className="border-b border-border last:border-b-0">
                  <p aria-hidden="true" className="px-2 pt-1.5 text-xs font-semibold text-muted-foreground">{heading}</p>
                  {options.map(renderOption)}
                </div>;
              }) : filtered.map(renderOption)}
            </div>
          </div>,
          document.body,
        )
      : null;

  return (
    <div ref={rootRef} className={cn("relative", className)}>
      <button
        type="button"
        disabled={disabled}
        onClick={() => { if (!open) window.dispatchEvent(new Event(PROXY_POOL_CHANGED)); setOpen((v) => !v); }}
        title={selected ? [formatProxyIdentity(selected), formatProxyDisplayURL(selected.url), selectedDisabledReason].filter(Boolean).join("\n") : t("proxies.selectFromPool")}
        aria-expanded={open}
        aria-haspopup="listbox"
        className={cn(
          "flex h-9 w-full items-center justify-between gap-2 rounded-md border border-input bg-background px-2.5 text-left text-sm outline-none transition-colors focus-visible:border-ring disabled:opacity-50",
          open && "border-ring",
        )}
      >
        <span className="flex min-w-0 items-center gap-1.5">
          {selected ? (
            <>
              <span className="shrink-0 font-mono">#{selected.id}</span>
              <span className="truncate text-foreground">{selected.label?.trim() || formatProxyDisplayURL(selected.url)}</span>
              <span className="shrink-0 text-xs text-muted-foreground">{t(selected.exclusive ? "proxySubscriptions.exclusive" : "proxySubscriptions.shared")}</span>
              {selectedLoc ? <LocationTag loc={selectedLoc} /> : null}
              {grouped && selected.exclusive && <ExclusiveBoundBadge count={selected.bound_count ?? 0} />}
              {selectedUnavailable ? <span className="shrink-0 text-xs text-destructive">{t("proxies.unavailableSelection")}</span> : !(grouped && selected.exclusive) && ((selected.bound_count ?? 0) === 0 ? <IdleBadge /> : <BoundBadge count={selected.bound_count ?? 0} />)}
            </>
          ) : (
            <span className="truncate text-muted-foreground">{t("proxies.selectFromPool")}</span>
          )}
        </span>
        <ChevronDown className={cn("size-4 shrink-0 text-muted-foreground transition-transform", open && "rotate-180")} />
      </button>
      {dropdown}
    </div>
  );
}
