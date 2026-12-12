import { useEffect, useState } from "react";
import { Link, useRevalidator } from "react-router";
import { Sheet } from "../../components/ui/Sheet";
import { postJSON } from "../account/common";

export interface ModelHealth {
  model: string;
  provider: string;
  version: number;
  state: string;
  until?: string;
  used: number;
  limit: number;
  succeeded: number;
  failed: number;
  lastSuccess: string | null;
  lastError: string;
  testSucceeded: number;
  testFailed: number;
  dailyFailed: boolean;
}

interface RecoveryItem {
  id: number;
  batch: boolean;
  articles: { articleId: string; title: string; source: string; expiresAt: string }[];
  state: string;
  reason: string;
  failedAt: string | null;
  next?: string;
  retryable: boolean;
}

export interface RecoveryView {
  health: ModelHealth;
  items: RecoveryItem[];
  singles: number;
  batches: number;
  hasMore: boolean;
}

interface Progress {
  pending: number;
  succeeded: number;
  failed: number;
}

const action = "rounded-full border border-line-strong px-4 py-2 text-[13px] font-medium text-ink-2 hover:bg-bg-sunk disabled:opacity-50";
const primary = "rounded-full bg-accent px-4 py-2 text-[13px] font-semibold text-accent-contrast hover:bg-accent-ink disabled:opacity-50";

/** Format model timestamps consistently with the Beijing daily budget. */
function stamp(value?: string | null) {
  if (!value) {
    return "—";
  }
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).format(new Date(value));
}

/** Translate safe model and task states for both account pages. */
function stateLabel(state: string, en: boolean) {
  const labels: Record<string, [string, string]> = {
    completed: ["最近调用成功", "Last call succeeded"],
    failed: ["最近调用失败", "Last call failed"],
    blocked: ["请检查模型配置并测试连接", "Check your settings and test the connection"],
    open: ["调用已暂停", "Calls paused"],
    probe: ["等待恢复验证", "Waiting for a probe"],
    unknown: ["当前配置暂无业务调用", "No calls with these settings yet"],
    disabled: ["个人模型处理已关闭", "Personal processing disabled"],
    manual: ["可手动重试", "Ready to retry"],
    changed: ["模型已变更，等待确认", "Confirm new model"],
    waiting: ["等待自动重试", "Retry scheduled"],
    budget: ["等待次日额度", "Waiting for tomorrow’s budget"],
    running: ["处理中", "Processing"],
    uncertain: ["计费状态待核实，已暂停", "Billing unknown, paused"],
  };
  return labels[state]?.[en ? 1 : 0] ?? "—";
}

/** Separate business calls from connectivity checks. */
export function HealthPanel({ health: h, en }: { health: ModelHealth; en: boolean }) {
  const total = h.succeeded + h.failed;
  const rate = total ? Math.round(h.succeeded * 1000 / total) / 10 + "%" : "—";
  return (
    <section className="card mt-5 p-5 sm:p-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="font-semibold">{en ? "Model activity · 24h" : "模型运行情况 · 最近 24 小时"}</h2>
        <span className="rounded-full bg-bg-sunk px-3 py-1 text-xs text-ink-2">{stateLabel(h.state, en)} {stampIfPresent(h.until)}</span>
      </div>
      <dl className="mt-5 grid grid-cols-3 gap-2">
        {[
          [en ? "Success rate" : "业务成功率", rate],
          [en ? "Failures" : "业务失败", h.failed],
          [en ? "Used today" : "今日调用", h.used + " / " + h.limit],
        ].map(([title, value]) => (
          <div key={title}>
            <dt className="text-xs text-ink-3">{title}</dt>
            <dd className="mono mt-1 text-lg font-semibold">{value}</dd>
          </div>
        ))}
      </dl>
      <div className="mt-4 space-y-1 border-t border-line pt-3 text-[13px] text-ink-3">
        <p>{en ? "Last success (Beijing)" : "最近业务成功（北京时间）"} · {stamp(h.lastSuccess)}</p>
        {h.lastError && <p>{en ? "Last failure" : "最近业务异常"} · {h.lastError}</p>}
        <p>{en ? "Connection tests" : "连接测试（单独统计）"} · {h.testSucceeded} {en ? "passed" : "成功"} / {h.testFailed} {en ? "failed" : "失败"}</p>
      </div>
    </section>
  );
}

/** Hide optional timestamps on healthy configurations. */
function stampIfPresent(value?: string) {
  return value ? " · " + stamp(value) : "";
}

/** Read private recovery state without sharing cache entries across users. */
async function load<T>(path: string, signal?: AbortSignal): Promise<T> {
  const response = await fetch("/api/me/hot/recovery" + path, {
    credentials: "same-origin",
    cache: "no-store",
    signal,
  });
  if (!response.ok) {
    throw new Error("Unable to read recovery progress");
  }
  return response.json();
}

/** Show only outstanding processing issues and explicit, version-bound recovery actions. */
export function RecoveryPanel({ view, en, csrf }: { view: RecoveryView; en: boolean; csrf: string }) {
  const revalidator = useRevalidator();
  const [open, setOpen] = useState(false);
  const [details, setDetails] = useState(view);
  const [page, setPage] = useState(1);
  const [confirm, setConfirm] = useState<RecoveryItem[]>([]);
  const [busy, setBusy] = useState(false);
  const [job, setJob] = useState(0);
  const [note, setNote] = useState("");
  const [error, setError] = useState("");
  const h = view.health;
  const total = view.singles + view.batches;
  const paused = ["open", "blocked", "probe", "disabled"].includes(h.state);
  const current = open ? details.health : h;
  const blocked = ["blocked", "open", "disabled"].includes(current.state) || current.used >= current.limit || busy || !!job || !csrf || !current.version;
  const ready = details.items.filter((row) => row.retryable);

  // Stop polling on navigation, but leave the recovery group in River.
  useEffect(() => {
    if (!job) {
      return;
    }
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    /** Refresh the list only once the entire group settles. */
    async function poll() {
      try {
        const result = await load<Progress>("/" + job, controller.signal);
        if (controller.signal.aborted) {
          return;
        }
        setError("");
        setNote(en
          ? `${result.succeeded} article(s) generated · ${result.pending} pending · ${result.failed} failed`
          : `已生成 ${result.succeeded} 篇 · 等待处理 ${result.pending} 个任务 · 失败 ${result.failed} 个任务`);
        if (!result.pending) {
          setJob(0);
          void revalidator.revalidate();
          return;
        }
      } catch {
        if (controller.signal.aborted) {
          return;
        }
        setError(en ? "Progress unavailable. Processing continues." : "暂时无法获取进度，后台任务仍会继续。");
      }
      timer = setTimeout(poll, 3000);
    }
    timer = setTimeout(poll, 3000);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [job, en, revalidator]);

  /** Open one page of eligible jobs with a fresh consent snapshot. */
  async function show(target: number) {
    setError("");
    setBusy(true);
    try {
      const next = await load<RecoveryView>("?page=" + target);
      setDetails(next);
      setConfirm([]);
      setPage(target);
      setOpen(true);
    } catch {
      setError(en ? "Could not load tasks." : "暂时无法获取任务，请稍后重试。");
    } finally {
      setBusy(false);
    }
  }

  /** Queue only the jobs shown in the confirmation step. */
  async function submit() {
    setError("");
    setBusy(true);
    try {
      const result = await postJSON<{ jobId: number; accepted: number; skipped: number }>("/api/me/hot/recovery", {
        taskIds: confirm.map((item) => item.id),
        modelVersion: details.health.version,
      }, csrf);
      setOpen(false);
      setConfirm([]);
      setNote(en ? `Queued ${result.accepted}, skipped ${result.skipped}` : `已提交 ${result.accepted} 个任务，跳过 ${result.skipped} 个任务`);
      setJob(result.jobId);
      if (!result.jobId) {
        void revalidator.revalidate();
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : en ? "Retry failed" : "提交失败");
    } finally {
      setBusy(false);
    }
  }

  if (!total && !h.dailyFailed && !paused && h.used < h.limit && !note && !error) {
    return null;
  }
  const count = confirm.reduce((sum, item) => sum + item.articles.length, 0);
  return (
    <section className="card my-5 border-l-4 border-l-amber-500 p-5 text-[13px] text-ink-2">
      <h2 className="font-semibold text-ink">{en ? "Personal processing status" : "个人热点处理状态"}</h2>
      <div className="mt-2 space-y-1" aria-live="polite">
        {total > 0 && <p>{en ? `Last 48h · ${view.singles} articles and ${view.batches} screening batches need attention` : `最近 48 小时 · ${view.singles} 篇文章、${view.batches} 个初筛批次未完成`}</p>}
        {paused && <p>{stateLabel(h.state, en)}{stampIfPresent(h.until)}</p>}
        {h.used >= h.limit && <p>{en ? "Retry after 00:05 Beijing time. Expired articles will be skipped." : "今日额度已用完，次日北京时间 00:05 后继续处理，届时超过 48 小时的文章将跳过。"}</p>}
        {h.dailyFailed && <p>{en ? "Daily report failed." : "日报生成失败。"} <Link className="text-accent underline" to="/daily">{en ? "Open reports" : "前往日报手动生成"}</Link></p>}
        <p className="break-all text-ink-3">{h.model} · {en ? "Today" : "今日调用"} {h.used} / {h.limit}{h.lastError && " · " + h.lastError}</p>
        {note && <p>{note}</p>}
        {error && !open && <p role="alert">{error}</p>}
      </div>
      <div className="mt-4 flex flex-wrap gap-2">
        {total > 0 && <button className={primary} disabled={busy} onClick={() => void show(1)}>{en ? "Review & retry" : "查看详情与重试"}</button>}
        <Link className={action} to="/model">{en ? "Model settings" : "模型配置"}</Link>
      </div>
      <Sheet open={open} onClose={() => setOpen(false)} title={confirm.length ? (en ? "Confirm retry" : "确认重新处理") : (en ? "Processing details" : "处理详情")}>
        <div className="w-full px-5 pb-6 text-[13px] text-ink-2 sm:w-[520px]">
          {error && <p role="alert" className="my-3">{error}</p>}
          {confirm.length ? (
            <div className="space-y-4">
              <p className="break-all rounded-xl bg-bg-sunk p-4">{details.health.provider} · {details.health.model}</p>
              <p>{en ? `Send ${count} article(s) to the saved provider? Screening, analysis and retries may incur charges.` : `将向上述服务商发送 ${count} 篇文章的内容。初筛、分析和后续重试可能产生费用，按你的 API Key 计费。`}</p>
              <div className="flex gap-2">
                <button className={primary} disabled={blocked} onClick={() => void submit()}>{en ? "Confirm & send" : "确认并重新处理"}</button>
                <button className={action} disabled={busy} onClick={() => setConfirm([])}>{en ? "Back" : "返回"}</button>
              </div>
            </div>
          ) : (
            <>
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3">
                <span>{en ? "Beijing time · 48h" : "最近 48 小时 · 北京时间"}</span>
                {!!ready.length && <button className={primary} disabled={blocked} onClick={() => setConfirm(ready)}>{en ? "Retry page" : "重试本页失败项"} ({ready.length})</button>}
              </div>
              <ul className="divide-y divide-line">
                {details.items.map((item) => (
                  <li key={item.id} className="space-y-2 py-4">
                    <div className="flex items-center justify-between gap-2 font-semibold">
                      <span>{item.batch ? (en ? "Screening" : "批量初筛") : (en ? "Analysis" : "单篇分析")} · {stateLabel(item.state, en)}</span>
                      {item.retryable && <button className={action} disabled={blocked} onClick={() => setConfirm([item])}>{en ? "Retry" : "重试"}</button>}
                    </div>
                    {item.articles.map((a) => <p key={a.articleId} className="break-words">{a.title} <span className="text-ink-3">· {a.source}</span></p>)}
                    <p className="text-xs text-ink-3">{item.reason} {item.reason && stamp(item.failedAt)} {item.next && (en ? "Next " : "预计执行 ") + stamp(item.next)}</p>
                  </li>
                ))}
              </ul>
              <div className="flex justify-between">
                <button className={action} disabled={busy || page === 1} onClick={() => void show(page - 1)}>{en ? "Previous" : "上一页"}</button>
                <button className={action} disabled={busy || !details.hasMore} onClick={() => void show(page + 1)}>{en ? "Next" : "下一页"}</button>
              </div>
            </>
          )}
        </div>
      </Sheet>
    </section>
  );
}
