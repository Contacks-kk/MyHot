import { useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router";
import { beijingTime } from "@aihot/contracts/time";
import { IconBolt, IconChevronRight, IconList } from "../../components/icons";
import { Sheet } from "../../components/ui/Sheet";

export interface FunnelItem {
  articleId: string;
  title: string;
  source: string;
  url: string;
  publishedAt?: string | null;
  createdAt: string;
}

export interface FunnelView {
  totalScanned: number;
  passedCount: number;
  filteredCount: number;
  filteredItems: FunnelItem[];
  nextCursor?: string | null;
  hasMore?: boolean;
}

interface FunnelPageResponse {
  items: FunnelItem[];
  nextCursor: string | null;
  hasMore: boolean;
  error?: string;
}

const FUNNEL_PAGE_LIMIT = 30;

/** Format an article timestamp in Beijing HH:mm deterministically across SSR and client. */
function formatFunnelItemTime(iso: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) {
    return "";
  }

  return beijingTime(ts);
}

/** Derive initial cursor pagination state from the SSR funnel payload. */
function deriveInitialPageState(funnel: FunnelView): {
  items: FunnelItem[];
  nextCursor: string | null;
  hasMore: boolean;
} {
  const initialItems = funnel.filteredItems ?? [];
  if (typeof funnel.hasMore === "boolean") {
    return {
      items: initialItems,
      nextCursor: funnel.nextCursor ?? null,
      hasMore: funnel.hasMore,
    };
  }

  if (initialItems.length === 0 && funnel.filteredCount > 0 && funnel.nextCursor === undefined) {
    return {
      items: [],
      nextCursor: null,
      hasMore: true,
    };
  }

  return {
    items: initialItems,
    nextCursor: funnel.nextCursor ?? null,
    hasMore: Boolean(funnel.nextCursor),
  };
}

/** Show today's scan and filter statistics and open a standalone cursor-paginated dialog for pending/filtered articles. */
export function PersonalFunnel({ funnel, isEn }: { funnel: FunnelView; isEn: boolean }) {
  const initialState = deriveInitialPageState(funnel);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [items, setItems] = useState<FunnelItem[]>(initialState.items);
  const [nextCursor, setNextCursor] = useState<string | null>(initialState.nextCursor);
  const [hasMore, setHasMore] = useState<boolean>(initialState.hasMore);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState("");

  const loadingRef = useRef(false);
  const nextCursorRef = useRef<string | null>(initialState.nextCursor);
  const hasMoreRef = useRef<boolean>(initialState.hasMore);
  const abortRef = useRef<AbortController | null>(null);
  const sentinelRef = useRef<HTMLDivElement | null>(null);

  nextCursorRef.current = nextCursor;
  hasMoreRef.current = hasMore;

  // Reset cached modal pagination whenever the route loader delivers a fresh funnel snapshot
  useEffect(() => {
    abortRef.current?.abort();
    loadingRef.current = false;
    const nextState = deriveInitialPageState(funnel);
    nextCursorRef.current = nextState.nextCursor;
    hasMoreRef.current = nextState.hasMore;
    setItems(nextState.items);
    setNextCursor(nextState.nextCursor);
    setHasMore(nextState.hasMore);
    setLoading(false);
    setLoadError("");
  }, [funnel]);

  // Abort any in-flight cursor request on unmount
  useEffect(() => {
    return () => {
      abortRef.current?.abort();
    };
  }, []);

  /** Fetch the next cursor-ordered batch of pending or filtered articles. */
  const loadNextBatch = useCallback(async () => {
    if (loadingRef.current || !hasMoreRef.current) {
      return;
    }

    loadingRef.current = true;
    setLoading(true);
    setLoadError("");

    const controller = new AbortController();
    abortRef.current = controller;

    try {
      const params = new URLSearchParams({
        limit: String(FUNNEL_PAGE_LIMIT),
      });
      if (nextCursorRef.current) {
        params.set("cursor", nextCursorRef.current);
      }

      // Request cursor batch from the authenticated Go API via Web same-origin proxy
      const response = await fetch(`/api/me/feed/funnel/items?${params}`, {
        credentials: "same-origin",
        signal: controller.signal,
      });
      const body = (await response.json().catch(() => ({}))) as Partial<FunnelPageResponse>;
      if (!response.ok) {
        throw new Error(body.error || (isEn ? "Failed to load articles" : "加载清单失败，请稍后重试"));
      }

      const incoming = Array.isArray(body.items) ? body.items : [];
      const resolvedCursor = typeof body.nextCursor === "string" && body.nextCursor.length > 0 ? body.nextCursor : null;
      const resolvedHasMore = Boolean(body.hasMore && resolvedCursor && incoming.length > 0);

      setItems((prev) => {
        const seen = new Set(prev.map((entry) => entry.articleId));
        const appended = incoming.filter((entry) => {
          if (seen.has(entry.articleId)) {
            return false;
          }
          seen.add(entry.articleId);
          return true;
        });
        return appended.length > 0 ? [...prev, ...appended] : prev;
      });

      nextCursorRef.current = resolvedCursor;
      hasMoreRef.current = resolvedHasMore;
      setNextCursor(resolvedCursor);
      setHasMore(resolvedHasMore);
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      setLoadError(err instanceof Error ? err.message : (isEn ? "Failed to load articles" : "加载清单失败，请稍后重试"));
    } finally {
      if (abortRef.current === controller) {
        abortRef.current = null;
      }
      loadingRef.current = false;
      setLoading(false);
    }
  }, [isEn]);

  // Observe scroll progress inside the popup sheet to auto-load next cursor batches on pull-down
  useEffect(() => {
    if (!dialogOpen || !hasMore || loading || Boolean(loadError)) {
      return;
    }

    const sentinel = sentinelRef.current;
    if (!sentinel) {
      return;
    }

    const scrollRoot = sentinel.closest(".overflow-y-auto");
    let observer: IntersectionObserver | null = null;

    if (typeof IntersectionObserver !== "undefined") {
      observer = new IntersectionObserver(
        (entries) => {
          if (entries.some((entry) => entry.isIntersecting)) {
            void loadNextBatch();
          }
        },
        {
          root: scrollRoot,
          rootMargin: "0px 0px 200px 0px",
        },
      );
      observer.observe(sentinel);
    }

    const onScroll = () => {
      if (!(scrollRoot instanceof HTMLElement)) {
        return;
      }
      const distanceToBottom = scrollRoot.scrollHeight - scrollRoot.scrollTop - scrollRoot.clientHeight;
      if (distanceToBottom <= 200) {
        void loadNextBatch();
      }
    };

    scrollRoot?.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      observer?.disconnect();
      scrollRoot?.removeEventListener("scroll", onScroll);
    };
  }, [dialogOpen, hasMore, loading, loadError, loadNextBatch]);

  /** Close the standalone popup and cancel any active page fetch. */
  function closeDialog() {
    abortRef.current?.abort();
    loadingRef.current = false;
    setLoading(false);
    setDialogOpen(false);
  }

  const totalDisplayCount = Math.max(funnel.filteredCount, items.length);

  return (
    <>
      <section className="mb-6 rounded-card border border-line bg-surface p-4 sm:p-5">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2.5">
            <span className="flex size-7 shrink-0 items-center justify-center rounded-full bg-rule-soft text-rule">
              <IconBolt size={14} />
            </span>
            <div>
              <h2 className="text-[13.5px] font-semibold text-ink">
                {isEn ? "Today's Stream & Filter Funnel" : "今日信息流与过滤动态"}
              </h2>
              <p className="mt-0.5 text-[12px] text-ink-3">
                {isEn
                  ? `Scanned ${funnel.totalScanned} articles · ${funnel.passedCount} evaluated · ${funnel.filteredCount} pending or filtered`
                  : `已扫描 ${funnel.totalScanned} 篇资讯 · ${funnel.passedCount} 篇精读入库 · ${funnel.filteredCount} 篇待加工或已拦截`}
              </p>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-3 text-[12px]">
            {funnel.filteredCount > 0 && (
              <button
                type="button"
                aria-haspopup="dialog"
                aria-expanded={dialogOpen}
                onClick={() => {
                  setDialogOpen(true);
                }}
                className="group inline-flex items-center gap-1.5 rounded-full border border-accent/25 bg-accent-softer px-3 py-1 text-[12px] font-medium text-accent transition-all hover:border-accent/45 hover:bg-accent-soft active:scale-[0.98]"
              >
                <IconList size={13} className="shrink-0 opacity-85" />
                <span>
                  {isEn
                    ? `View ${funnel.filteredCount} Pending / Filtered`
                    : `查看 ${funnel.filteredCount} 篇待加工/已拦截清单`}
                </span>
                <span
                  aria-hidden="true"
                  className="inline-flex size-4 items-center justify-center rounded-full bg-accent/15 text-accent transition-transform duration-150 group-hover:translate-x-0.5"
                >
                  <IconChevronRight size={11} strokeWidth={2.2} />
                </span>
              </button>
            )}
            <Link to="/interests" className="text-ink-4 transition-colors hover:text-accent">
              {isEn ? "Manage tags" : "调整标签"}
            </Link>
            <Link to="/sources" className="text-ink-4 transition-colors hover:text-accent">
              {isEn ? "Sources" : "管理信源"}
            </Link>
          </div>
        </div>
      </section>

      <Sheet
        open={dialogOpen}
        onClose={closeDialog}
        centered
        title={isEn ? "Pending / Filtered Articles Today" : "今日待加工 / 已拦截清单"}
      >
        <div className="w-full sm:w-[580px]">
          <div className="sticky top-0 z-10 flex flex-wrap items-center justify-between gap-2 border-y border-line bg-surface/95 px-5 py-2.5 backdrop-blur-xs">
            <p className="text-[11.5px] text-ink-3">
              {isEn
                ? "Articles without a personal model result (filtered out or awaiting evaluation)"
                : "尚无个人模型结果，包含未命中标签过滤或仍在排队加工的文章"}
            </p>
            <span className="mono rounded-full bg-bg-sunk px-2 py-0.5 text-[11px] font-medium text-ink-2">
              {isEn
                ? `${items.length} / ${totalDisplayCount}`
                : `已加载 ${items.length} / ${totalDisplayCount} 篇`}
            </span>
          </div>

          {items.length > 0 ? (
            <ul className="divide-y divide-line-soft px-5">
              {items.map((item) => {
                const timeText = formatFunnelItemTime(item.publishedAt ?? item.createdAt);
                return (
                  <li key={item.articleId} className="py-3">
                    <a
                      href={item.url}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="line-clamp-2 text-[13px] font-medium leading-snug text-ink transition-colors hover:text-accent"
                    >
                      <span>{item.title}</span>
                      <span aria-hidden="true" className="ml-1 text-[11px] text-ink-4">↗</span>
                    </a>
                    <div className="mt-1 flex items-center gap-1.5 text-[11px] text-ink-4">
                      <span className="truncate">{item.source}</span>
                      {timeText && (
                        <>
                          <span aria-hidden="true">·</span>
                          <time className="mono shrink-0">{timeText}</time>
                        </>
                      )}
                    </div>
                  </li>
                );
              })}
            </ul>
          ) : !loading && !loadError && (
            <p className="px-5 py-10 text-center text-[12.5px] text-ink-4">
              {isEn ? "No pending or filtered articles right now." : "当前暂无待加工或已拦截文章。"}
            </p>
          )}

          <div ref={sentinelRef} className="px-5 py-3.5 text-center text-[12px] text-ink-4">
            {loading && (
              <span className="inline-flex items-center gap-2 text-ink-3">
                <span className="size-3.5 animate-spin rounded-full border-2 border-line-strong border-t-accent" />
                <span>{isEn ? "Loading more…" : "正在向下加载更多…"}</span>
              </span>
            )}

            {!loading && loadError && (
              <div className="flex flex-col items-center gap-2">
                <span className="text-hot">{loadError}</span>
                <button
                  type="button"
                  onClick={() => {
                    void loadNextBatch();
                  }}
                  className="rounded-full border border-line-strong bg-surface-2 px-3.5 py-1 text-[11.5px] font-medium text-ink-2 transition-colors hover:border-accent hover:text-accent"
                >
                  {isEn ? "Retry" : "重试加载"}
                </button>
              </div>
            )}

            {!loading && !loadError && hasMore && (
              <button
                type="button"
                onClick={() => {
                  void loadNextBatch();
                }}
                className="text-[11.5px] text-ink-4 transition-colors hover:text-accent"
              >
                {isEn ? "Pull down to auto-load · Tap to load more" : "向下滑动自动加载 · 点击加载更多"}
              </button>
            )}

            {!loading && !loadError && !hasMore && items.length > 0 && (
              <span className="text-[11px] text-ink-4">
                {isEn ? `All ${items.length} articles loaded` : `已加载全部 ${items.length} 篇`}
              </span>
            )}
          </div>
        </div>
      </Sheet>
    </>
  );
}
