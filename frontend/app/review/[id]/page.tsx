"use client";

import { Suspense, use, useCallback, useEffect, useMemo, useRef, useState } from "react";
import Link from "next/link";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";

import { getReview, STAGE_KEYS } from "@/lib/api";
import { streamReview } from "@/lib/sse";
import { ApiError, friendlyError } from "@/lib/errors";
import type { BudgetReport, File, PrMeta, Risk, ReviewDetail, Suggestion } from "@/lib/types";
import { ReviewTopBar, type ViewKey } from "@/components/review/ReviewTopBar";
import { Sidebar } from "@/components/review/Sidebar";
import { SessionList } from "@/components/review/SessionList";
import { SummaryCard } from "@/components/review/SummaryCard";
import { RisksList } from "@/components/review/RisksList";
import { DiffView } from "@/components/review/DiffView";
import { AgentPanel } from "@/components/review/AgentPanel";
import { AdoptProvider } from "@/components/review/AdoptContext";
import { usePerms } from "@/lib/perms";
import { useLocale, useT } from "@/lib/i18n/context";
import { shouldShowLocaleNotice } from "@/lib/i18n/review-locale";
import {
  AgentSessionView,
  mergeToolDone,
  mergeToolStart,
  type ToolEvent,
} from "@/components/review/AgentSessionView";
import { Spinner } from "@/components/ui/spinner";
import type { StageState } from "@/components/review/StageChip";

interface PageProps {
  params: Promise<{ id: string }>;
}

// Each stage failure keeps the frame's optional `code` next to the message so StageErrorBanner can
// resolve localized copy instead of rendering the backend's raw — always-Chinese — text.
type StageError = { message: string; code?: string };
type StageErrors = Partial<Record<"context" | "summary" | "risks" | "suggestions", StageError>>;

const VALID_VIEWS: ViewKey[] = ["report", "diff", "session"];

// /review/[id] 评审结果页。两种模式：
// - id === "streaming" + ?url= → 实时 SSE 流式（landing submit 后跳进来）
// - id 是 ULID → cached 模式，调 getReview 拉详情
// 两种模式共享同一套 UI（顶栏 / Sidebar / 主区 / Agent dock）；StageChips 在流式时按事件推进，
// 在 cached 模式全 done。
export default function ReviewDetailPage({ params }: PageProps) {
  const { id } = use(params);
  return (
    <Suspense fallback={<LoadingState />}>
      <ReviewDetailPageContent id={id} />
    </Suspense>
  );
}

function ReviewDetailPageContent({ id }: { id: string }) {
  const t = useT();
  const locale = useLocale();
  // Mutated on every render, read only when streamReview's async path actually throws — see the
  // comment on the data-fetching effect below for why t itself can't be a dependency there.
  const tRef = useRef(t);
  tRef.current = t;
  const router = useRouter();
  const pathname = usePathname();
  const searchParams = useSearchParams();
  const viewParam = searchParams.get("view") as ViewKey | null;
  const view: ViewKey =
    viewParam && VALID_VIEWS.includes(viewParam) ? viewParam : "report";

  const isStreaming = id === "streaming";
  const sourceURL = searchParams.get("url");
  const sourceModel = searchParams.get("model") ?? undefined; // L3：运行时选中的模型 key（应用到所有阶段）
  // L3 分阶段：m_summary / m_risks / m_suggestions 各阶段模型 key
  const stageModelEntries = STAGE_KEYS.map(
    (key) => [key, searchParams.get(`m_${key}`)] as const,
  );
  const sourceStageModels = Object.fromEntries(
    stageModelEntries.filter(([, v]) => v),
  ) as Record<string, string>;
  const hasStageModels = Object.keys(sourceStageModels).length > 0;
  // effect 依赖用的稳定字符串（对象每次渲染都是新引用，不能直接进依赖数组）
  const stageModelDep = stageModelEntries.map(([, v]) => v ?? "").join(",");

  // 统一状态形状：cached 模式一次填齐，streaming 模式逐步填
  const [pr, setPr] = useState<PrMeta | null>(null);
  // reviewLocale: the language this review was actually generated in. In cached mode it's hydrated
  // from the stored record. In streaming mode it's set to the locale that was in effect when the
  // stream was kicked off (see the data-fetching effect's finally()) once that stream completes —
  // left undefined while the stream is still running, so the notice can't fire mid-stream, and the
  // user is free to toggle the UI locale afterward without reloading and still see it. undefined
  // means "no result yet" / "streaming in progress" / "pre-i18n record with no locale on file" — all
  // read as unknown, never as "zh".
  const [reviewLocale, setReviewLocale] = useState<"zh" | "en" | undefined>(undefined);
  const [summary, setSummary] = useState("");
  const [risks, setRisks] = useState<Risk[]>([]);
  const [suggestions, setSuggestions] = useState<Suggestion[]>([]);
  const [files, setFiles] = useState<File[]>([]);
  const [budget, setBudget] = useState<BudgetReport | null>(null);
  const [toolEvents, setToolEvents] = useState<ToolEvent[]>([]);
  const [summaryDone, setSummaryDone] = useState(false);
  const [risksDone, setRisksDone] = useState(false);
  const [suggestionsDone, setSuggestionsDone] = useState(false);
  const [streaming, setStreaming] = useState(isStreaming);
  // info carries the optional stable `code` alongside the raw message (e.g. review.go's empty_pr
  // notice) so InfoBanner can resolve it through friendlyError instead of rendering backend prose raw.
  const [info, setInfo] = useState<{ message: string; code?: string } | null>(null);
  // agentReply: the agent loop's final answer via the structured agent_reply SSE frame (Task 19),
  // rendered separately from `info` so it doesn't need the old regex to tell the two apart.
  const [agentReply, setAgentReply] = useState<{ steps: number; output: string } | null>(null);
  const [stageErrors, setStageErrors] = useState<StageErrors>({});
  const [error, setError] = useState<string | null>(null);
  // ApiError's `code`, kept alongside `error`'s message so friendlyError can look up copy by code
  // instead of pattern-matching the raw string.
  const [errorCode, setErrorCode] = useState<string | undefined>(undefined);
  const [loaded, setLoaded] = useState(false);
  // retryNonce 递增即重跑取数 effect；流式失败 / 超时后「重试」按钮用
  const [retryNonce, setRetryNonce] = useState(0);

  const [agentOpen, setAgentOpen] = useState(false);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [activeFile, setActiveFile] = useState<string | undefined>(undefined);
  const [expandRequest, setExpandRequest] = useState<{ path: string; nonce: number } | null>(null);
  // 流式跑完后后端通过 SSE review_id 帧回传 ULID；cached 模式直接用 URL 里的 id
  // 见 backend/internal/api/review.go persistReview 返值 + writeSSE("review_id", ...)
  const [streamedReviewID, setStreamedReviewID] = useState<string | null>(null);
  const [ownedReviewID, setOwnedReviewID] = useState<string>();
  const effectiveReviewID = isStreaming ? streamedReviewID : id;

  // perms：用 PR meta 查当前用户对 base repo 的权限；驱动 InlineSuggestion 的「评论 / 提交」按钮
  // pr 未到位时 owner/repo 是 undefined → usePerms skip fetch
  const { perms, loading: permsLoading } = usePerms(pr?.owner, pr?.repo, t);
  const canSteer = isStreaming ? perms?.authenticated : ownedReviewID === id;
  const steerReviewID = canSteer ? effectiveReviewID ?? undefined : undefined;

  const scrollRef = useRef<HTMLElement>(null);
  const pendingScroll = useRef<string | null>(null);

  // 移动端（< lg）默认收起侧栏，让主区占满；桌面保持展开。仅 mount 时判定一次。
  useEffect(() => {
    if (window.matchMedia("(max-width: 1023px)").matches) {
      setSidebarCollapsed(true);
    }
  }, []);

  // 拉数据：cached 模式 getReview；streaming 模式 streamReview
  useEffect(() => {
    let cancelled = false;
    let controller: AbortController | null = null;
    setToolEvents([]);
    setStreamedReviewID(null);
    setOwnedReviewID(undefined);
    if (isStreaming) {
      if (!sourceURL) {
        setError(t.review.missingUrlParam);
        setLoaded(true);
        return;
      }
      setSummaryDone(false);
      controller = new AbortController();
      streamReview(sourceURL, {
        onPr: (p) => !cancelled && (setPr(p), setLoaded(true)),
        onFiles: (f) => !cancelled && setFiles(f),
        onBudgetReport: (b) => !cancelled && setBudget(b),
        onSummaryDelta: (d) => !cancelled && setSummary((s) => s + d),
        onRisksDone: (r) => {
          if (cancelled) return;
          setRisks(r);
          setRisksDone(true);
        },
        onSuggestionsDone: (s) => {
          if (cancelled) return;
          setSuggestions(s);
          setSuggestionsDone(true);
        },
        onReviewID: (rid) => !cancelled && setStreamedReviewID(rid),
        onToolCallStart: (call) =>
          !cancelled && setToolEvents((prev) => mergeToolStart(prev, call)),
        onToolCallDone: (call) =>
          !cancelled && setToolEvents((prev) => mergeToolDone(prev, call)),
        onInfo: (m, code) => !cancelled && setInfo({ message: m, code }),
        onAgentReply: (steps, output) => !cancelled && setAgentReply({ steps, output }),
        onStageError: (stage, msg, code) => {
          if (cancelled) return;
          if (stage === "summary") setSummaryDone(true);
          setStageErrors((prev) => ({ ...prev, [stage]: { message: msg, code } }));
        },
        onStageDone: (stage) => {
          if (cancelled || stage !== "summary") return;
          setSummaryDone(true);
        },
        onDone: () => !cancelled && (setSummaryDone(true), setStreaming(false)),
      }, tRef, locale, controller.signal, sourceModel, hasStageModels ? sourceStageModels : undefined)
        .catch((e) => {
          if (e instanceof DOMException && e.name === "AbortError") return;
          if (!cancelled) {
            setError(e instanceof Error ? e.message : String(e));
            setErrorCode(e instanceof ApiError ? e.code : undefined);
          }
        })
        .finally(() => {
          if (!cancelled) {
            setStreaming(false);
            setLoaded(true);
            // Locale actually used for this request, captured by closure at effect-run time (see
            // the deps comment below) — not the possibly-since-toggled current `locale`.
            setReviewLocale(locale);
          }
        });
    } else {
      // cached
      getReview(id)
        .then((d) => {
          if (cancelled) return;
          if (d.created_by) setOwnedReviewID(d.id);
          hydrateFromDetail(d, {
            setPr,
            setSummary,
            setRisks,
            setSuggestions,
            setFiles,
            setBudget,
            setSummaryDone,
            setRisksDone,
            setSuggestionsDone,
            setStreaming,
            setReviewLocale,
          });
          setLoaded(true);
        })
        .catch((e) => {
          if (!cancelled) {
            setError(e instanceof Error ? e.message : String(e));
            setErrorCode(e instanceof ApiError ? e.code : undefined);
            setLoaded(true);
          }
        });
    }
    return () => {
      cancelled = true;
      controller?.abort();
    };
    // t/tRef is deliberately excluded here: restarting an in-flight SSE stream on every locale
    // toggle would throw away real streaming progress. streamReview reads the dictionary through
    // tRef.current at throw-time instead, so it still picks up a locale change without needing
    // this effect to rerun. `locale` (the value sent in the request body) is excluded for the same
    // reason: it's only read once, at the moment streamReview is called, so an in-flight stream
    // keeps generating in whatever language it started with; a locale toggle takes effect on the
    // next natural rerun of this effect (id change, retry, ...) rather than an immediate restart.
  }, [id, isStreaming, sourceURL, sourceModel, stageModelDep, retryNonce]);

  // 重试：清掉错误与上一轮部分结果，bump retryNonce 触发取数 effect 重跑
  const retry = useCallback(() => {
    setError(null);
    setErrorCode(undefined);
    setLoaded(false);
    setStreaming(isStreaming);
    setSummary("");
    setRisks([]);
    setSuggestions([]);
    setFiles([]);
    setBudget(null);
    setReviewLocale(undefined);
    setInfo(null);
    setAgentReply(null);
    setStageErrors({});
    setSummaryDone(false);
    setRisksDone(false);
    setSuggestionsDone(false);
    setRetryNonce((n) => n + 1);
  }, [isStreaming]);

  // stage 状态机：基于 summary 是否有内容 / risksDone / suggestionsDone / streaming
  const stageStates = useMemo<{
    summary: StageState;
    risks: StageState;
    suggestions: StageState;
  }>(() => {
    if (!streaming) {
      // 流式结束 / cached → 全部按 done 显示
      return { summary: "done", risks: "done", suggestions: "done" };
    }
    const hasSummary = summary.length > 0;
    return {
      summary: summaryDone ? "done" : hasSummary ? "active" : "pending",
      risks: risksDone ? "done" : hasSummary ? "active" : "pending",
      suggestions: suggestionsDone ? "done" : risksDone ? "active" : "pending",
    };
  }, [streaming, summary, summaryDone, risksDone, suggestionsDone]);

  // scrollTop 直接赋值定位锚点 + 1.1s 闪烁高亮（design README §6 要求）
  const scrollToAnchor = useCallback((anchorId: string) => {
    const cont = scrollRef.current;
    const el = document.getElementById(anchorId);
    if (!cont || !el) return false;
    const top =
      el.getBoundingClientRect().top - cont.getBoundingClientRect().top + cont.scrollTop - 90;
    cont.scrollTop = Math.max(0, top);
    const prevBg = el.style.background;
    el.style.transition = "background .2s";
    el.style.background = "var(--accent-soft)";
    window.setTimeout(() => {
      el.style.background = prevBg;
    }, 1100);
    return true;
  }, []);

  useEffect(() => {
    if (view !== "diff" || !pendingScroll.current) return;
    const anchorId = pendingScroll.current;
    let cancelled = false;
    let attempts = 0;
    const flush = () => {
      if (cancelled) return;
      if (scrollToAnchor(anchorId)) {
        pendingScroll.current = null;
        return;
      }
      attempts += 1;
      if (attempts < 8) requestAnimationFrame(flush);
    };
    requestAnimationFrame(flush);
    return () => {
      cancelled = true;
    };
  }, [expandRequest?.nonce, view, scrollToAnchor]);

  function gotoView(next: ViewKey) {
    const params = new URLSearchParams(searchParams.toString());
    params.set("view", next);
    router.replace(`${pathname}?${params.toString()}`, { scroll: false });
  }

  function queueDiffJump(path: string, anchor: string) {
    setActiveFile(path);
    setExpandRequest((prev) => ({ path, nonce: (prev?.nonce ?? 0) + 1 }));
    pendingScroll.current = anchor;
    if (view !== "diff") gotoView("diff");
  }

  function pickFile(path: string) {
    queueDiffJump(path, `file-${path}`);
  }

  function pickRisk(r: Risk) {
    if (r.line == null) return;
    queueDiffJump(r.file, `L-${r.file}-${r.line}`);
  }

  if (error) {
    return (
      <section className="space-y-4 px-6 py-8">
        <Link href="/history" className="text-xs text-muted hover:text-text">
          {t.review.backToHistory}
        </Link>
        <p className="text-sm text-fail">{friendlyError(error, t, errorCode)}</p>
        <button
          type="button"
          onClick={retry}
          className="rounded-md border border-border bg-surface px-3 py-1.5 text-sm text-text transition-colors hover:bg-surface-hover"
        >
          {t.review.retry}
        </button>
      </section>
    );
  }

  // streaming 模式：pr 事件未到时显加载占位，但顶栏不渲染（无 pr meta）
  if (!loaded || !pr) {
    return <LoadingState />;
  }

  return (
    <AdoptProvider
      reviewId={effectiveReviewID ?? undefined}
      prMeta={pr ?? undefined}
      perms={perms}
      permsLoading={permsLoading}
      suggestions={suggestions}
    >
    <div className="flex h-screen flex-col bg-bg">
      <ReviewTopBar
        pr={pr}
        view={view}
        stageStates={stageStates}
        onSidebarToggle={() => setSidebarCollapsed((c) => !c)}
        onToggleAgent={() => setAgentOpen((o) => !o)}
        agentOpen={agentOpen}
      />
      <div className="relative flex min-h-0 flex-1">
        {sidebarCollapsed ? null : (
          <>
            {/* 移动端：半透明遮罩，点击收起抽屉式侧栏 */}
            <button
              type="button"
              aria-label={t.review.closeSidebarAriaLabel}
              onClick={() => setSidebarCollapsed(true)}
              className="absolute inset-0 z-30 bg-black/40 lg:hidden"
            />
            {view === "session" ? (
              <SessionList activeId={isStreaming ? undefined : id} />
            ) : (
              <Sidebar
                pr={pr}
                files={files}
                risks={risks}
                activeFile={activeFile}
                onPickFile={pickFile}
                onPickRisk={pickRisk}
              />
            )}
          </>
        )}
        <main ref={scrollRef} className="min-w-0 flex-1 overflow-y-auto">
          <div className="mx-auto flex max-w-[1080px] flex-col gap-4 px-5 py-5">
            {info ? <InfoBanner message={info.message} code={info.code} /> : null}
            {agentReply ? <AgentReplyBanner steps={agentReply.steps} output={agentReply.output} /> : null}
            {stageErrors.context ? (
              <StageErrorBanner stage={t.review.stageContext} error={stageErrors.context} />
            ) : null}
            {stageErrors.suggestions ? (
              <StageErrorBanner stage={t.review.stageSuggestions} error={stageErrors.suggestions} />
            ) : null}
            {view === "report" ? (
              <ReportContent
                summary={summary}
                summaryDone={summaryDone}
                risks={risks}
                risksDone={risksDone}
                streaming={streaming}
                stageErrors={stageErrors}
                budget={budget}
                reviewLocale={reviewLocale}
                onPickRisk={pickRisk}
              />
            ) : view === "diff" ? (
              <DiffView
                files={files}
                risks={risks}
                suggestions={suggestions}
                expandedFilePath={expandRequest?.path}
                expandedFileNonce={expandRequest?.nonce}
              />
            ) : (
              <AgentSessionView
                pr={pr}
                files={files}
                risks={risks}
                suggestions={suggestions}
                summary={summary}
                budget={budget}
                hasFiles={files.length > 0}
                risksDone={risksDone}
                suggestionsDone={suggestionsDone}
                streaming={streaming}
                reviewId={steerReviewID}
                onSteeredRisks={setRisks}
                onSteeredSuggestions={setSuggestions}
                onSteerToolCallStart={(call) => setToolEvents((prev) => mergeToolStart(prev, call))}
                onSteerToolCallDone={(call) => setToolEvents((prev) => mergeToolDone(prev, call))}
                onSteerInfo={(m, code) => setInfo({ message: m, code })}
                toolEvents={toolEvents}
              />
            )}
          </div>
        </main>
        {agentOpen ? (
          <>
            {/* 移动端：半透明遮罩，点击收起抽屉式追问面板 */}
            <button
              type="button"
              aria-label={t.review.closeFollowUpPanelAriaLabel}
              onClick={() => setAgentOpen(false)}
              className="absolute inset-0 z-30 bg-black/40 lg:hidden"
            />
            <AgentPanel
              onClose={() => setAgentOpen(false)}
              reviewId={steerReviewID}
            />
          </>
        ) : null}
      </div>
    </div>
    </AdoptProvider>
  );
}

interface HydrateSetters {
  setPr: (pr: PrMeta) => void;
  setSummary: (s: string) => void;
  setRisks: (r: Risk[]) => void;
  setSuggestions: (s: Suggestion[]) => void;
  setFiles: (f: File[]) => void;
  setBudget: (b: BudgetReport | null) => void;
  setSummaryDone: (b: boolean) => void;
  setRisksDone: (b: boolean) => void;
  setSuggestionsDone: (b: boolean) => void;
  setStreaming: (b: boolean) => void;
  setReviewLocale: (l: "zh" | "en" | undefined) => void;
}

// hydrateFromDetail 把 cached detail 一次填齐到所有 state
function hydrateFromDetail(d: ReviewDetail, h: HydrateSetters) {
  h.setPr({
    id: d.id,
    owner: d.owner,
    repo: d.repo,
    pr: d.pr,
    url: `https://github.com/${d.owner}/${d.repo}/pull/${d.pr}`,
    head_sha: d.head_sha,
    title: d.title ?? "",
    author: d.author,
    author_role: d.author_role,
    state: d.state,
    labels: d.labels,
    base_ref: d.base_ref,
    head_ref: d.head_ref,
    pr_created_at: d.pr_created_at,
    stats: d.stats,
    ci: d.ci,
    checks: d.checks,
    source: d.source,
  });
  h.setSummary(d.summary ?? "");
  h.setRisks(d.risks ?? []);
  h.setSuggestions(d.suggestions ?? []);
  h.setFiles(d.files ?? []);
  h.setBudget(d.budget_report ?? null);
  h.setReviewLocale(d.locale);
  h.setSummaryDone(true);
  h.setRisksDone(true);
  h.setSuggestionsDone(true);
  h.setStreaming(false);
}

function ReportContent({
  summary,
  summaryDone,
  risks,
  risksDone,
  streaming,
  stageErrors,
  budget,
  reviewLocale,
  onPickRisk,
}: {
  summary: string;
  summaryDone: boolean;
  risks: Risk[];
  risksDone: boolean;
  streaming: boolean;
  stageErrors: StageErrors;
  budget: BudgetReport | null;
  reviewLocale: "zh" | "en" | undefined;
  onPickRisk: (r: Risk) => void;
}) {
  const t = useT();
  const locale = useLocale();
  const dropped = budget?.dropped ?? [];
  const clipped = budget?.clipped ?? [];
  const excluded = budget?.excluded ?? [];
  return (
    <>
      {shouldShowLocaleNotice(reviewLocale, locale) ? (
        <LocaleNotice reviewLocale={reviewLocale} />
      ) : null}
      {dropped.length > 0 ? (
        <CoverageNotice
          files={dropped}
          title={t.review.droppedFilesNotice(dropped.length)}
          note={t.review.droppedFilesCoverageNote}
        />
      ) : null}
      {clipped.length > 0 ? (
        <CoverageNotice
          files={clipped}
          title={t.review.clippedFilesNotice(clipped.length)}
          note={t.review.clippedFilesCoverageNote}
        />
      ) : null}
      {excluded.length > 0 ? (
        <p className="text-xs text-muted" title={excluded.join("\n")}>
          {t.review.excludedFilesNote(excluded.length)}
        </p>
      ) : null}
      {stageErrors.summary ? (
        <StageErrorBanner stage={t.review.stageSummary} error={stageErrors.summary} />
      ) : (
        <SummaryCard summary={summary} streaming={streaming && !summaryDone} />
      )}
      {stageErrors.risks ? (
        <StageErrorBanner stage={t.review.stageRisks} error={stageErrors.risks} />
      ) : risks.length > 0 ? (
        <RisksList risks={risks} onPickRisk={onPickRisk} />
      ) : risksDone ? (
        <p className="text-sm text-muted">{t.review.noRisksFound}</p>
      ) : streaming ? (
        <p className="text-sm text-faint">{t.review.scanningRisks}</p>
      ) : null}
    </>
  );
}

// LocaleNotice: shown when this stored review's language differs from the current UI locale — the
// review keeps the language it was generated in (product decision), so this just explains why the
// body reads in a different language than the rest of the page. reviewLocale drives the copy, not
// the current UI locale, so the language name interpolated is always the review's own language.
function LocaleNotice({ reviewLocale }: { reviewLocale: "zh" | "en" }) {
  const t = useT();
  const languageName = reviewLocale === "zh" ? t.review.languageNameZh : t.review.languageNameEn;
  return (
    <p className="mb-3 rounded-md border border-border bg-surface-2 px-3 py-2 text-xs text-muted">
      {t.review.generatedInOtherLocale(languageName)}
    </p>
  );
}

// CoverageNotice declares at the top of the report which files the review did not fully cover.
function CoverageNotice({ files, title, note }: { files: string[]; title: string; note: string }) {
  const t = useT();
  const shown = files.slice(0, 8);
  const rest = files.length - shown.length;
  return (
    <div className="rounded-md border border-high-bd bg-high-bg px-3 py-2 text-sm text-high">
      <div className="font-medium">{title}</div>
      <div className="mt-1 break-all font-mono text-[12px] text-text-2">
        {shown.join(" · ")}
        {rest > 0 ? t.review.droppedFilesMore(rest) : ""}
      </div>
      <div className="mt-1 text-[12px] text-muted">{note}</div>
    </div>
  );
}

function StageErrorBanner({ stage, error }: { stage: string; error: StageError }) {
  const t = useT();
  return (
    <div className="rounded-md border border-high-bd bg-high-bg px-3 py-2 text-sm text-high">
      <span className="font-medium">{t.review.stageFailedPrefix(stage)}</span>
      {friendlyError(error.message, t, error.code)}
    </div>
  );
}

// infoProse: markdown spacing for both InfoBanner and AgentReplyBanner — aligned with body text-sm,
// tighter than SummaryCard.
const infoProse =
  "[&_p]:my-1.5 [&_p:first-child]:mt-0 [&_p:last-child]:mb-0 [&_ul]:my-1.5 [&_ul]:list-disc [&_ul]:pl-5 [&_ol]:my-1.5 [&_ol]:list-decimal [&_ol]:pl-5 [&_li]:my-0.5 [&_h1]:mt-3 [&_h1]:mb-1.5 [&_h1]:text-base [&_h1]:font-semibold [&_h2]:mt-3 [&_h2]:mb-1.5 [&_h2]:text-sm [&_h2]:font-semibold [&_h3]:mt-2 [&_h3]:mb-1 [&_h3]:text-[13px] [&_h3]:font-semibold [&_code]:rounded [&_code]:bg-surface [&_code]:px-1 [&_code]:py-0.5 [&_code]:font-mono [&_code]:text-[12px] [&_pre]:my-2 [&_pre]:overflow-x-auto [&_pre]:rounded [&_pre]:bg-surface [&_pre]:p-2 [&_pre_code]:bg-transparent [&_pre_code]:p-0 [&_strong]:font-semibold [&_strong]:text-text";

// InfoBanner: status line (e.g. the empty_pr notice, or a steer stage-rerun status forwarded up
// from AgentSessionView). Resolves through friendlyError so a coded frame renders localized copy
// instead of the backend's raw — always-Chinese — message; a frame with no code at all still falls
// through to the raw text unchanged. No longer regex-sniffs the text for an agent completion — see
// AgentReplyBanner below, fed by the agent_reply SSE frame.
function InfoBanner({ message, code }: { message: string; code?: string }) {
  const t = useT();
  return (
    <div className="rounded-md border border-border bg-surface-2 px-4 py-3 text-sm text-text-2">
      {friendlyError(message, t, code)}
    </div>
  );
}

// AgentReplyBanner: the agent loop's final answer, sourced from the structured agent_reply SSE
// frame (steps/output as separate fields, Task 19) rather than parsed out of the legacy
// "Agent 完成（N 步）：..." info string. output goes straight to ReactMarkdown, unparsed.
function AgentReplyBanner({ steps, output }: { steps: number; output: string }) {
  const t = useT();
  return (
    <div className="rounded-md border border-border bg-surface-2 px-4 py-3 text-sm text-text-2">
      <div className="mb-2 text-xs text-muted">
        {t.review.agentReplyLabel}
        {t.agent.agentStepsSuffix(steps)}
      </div>
      <div className={infoProse}>
        <ReactMarkdown remarkPlugins={[remarkGfm]}>{output}</ReactMarkdown>
      </div>
    </div>
  );
}

function LoadingState() {
  const t = useT();
  return (
    <p className="flex items-center gap-2 px-6 py-8 text-sm text-muted">
      <Spinner size="xs" /> {t.review.loading}
    </p>
  );
}

