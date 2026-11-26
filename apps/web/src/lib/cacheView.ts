import type {
  CacheCause,
  CacheData,
  CacheFlag,
  CacheReporting,
  InputTransformations,
  ModelCacheSummary,
  ReadUnknown,
  ThreadTrajectoryReport,
  TrajectorySpan,
} from "./types";

/**
 * Presentation of the Trajectory Cache tab. Every cache fact (hit ratio,
 * expected read, shortfall, flags, causes, cost) comes from the engine
 * (`zdx_engine::core::thread_trajectory::cache`); this module only orders,
 * groups, and words it. Never compute a cache fact here. No `$lib` imports,
 * so `cache-view.test.mjs` can load it under `bun test`.
 */

/** One model request in thread order, with the markers drawn before it. */
export interface CacheRequest {
  span: TrajectorySpan;
  turn: number;
  /** 1-based position in its turn, as the Timeline labels it. */
  number: number;
  /** First request of its turn. */
  newTurn: boolean;
}

export function cacheRequests(trajectory: ThreadTrajectoryReport): CacheRequest[] {
  const out: CacheRequest[] = [];
  for (const turn of trajectory.turns) {
    let number = 0;
    for (const span of turn.spans) {
      if (span.kind !== "model") continue;
      number += 1;
      if (!span.cache) continue;
      out.push({ span, turn: turn.index, number, newTurn: number === 1 });
    }
  }
  return out;
}

/** Most serious first. `cold_start` is expected; `read_unknown` and `no_cache_data` are unknown, not bad. */
const FLAG_RANK: Record<CacheFlag, number> = {
  cache_lost: 0,
  miss_after_idle: 1,
  write_spike: 2,
  cold_start: 3,
  read_unknown: 4,
  no_cache_data: 5,
};

/** Flags whose rows fold into one row per model: they say "unknown", not "this request stands out". */
const FOLDED_FLAGS: ReadonlySet<CacheFlag> = new Set(["read_unknown", "no_cache_data"]);

export type FlagTone = "bad" | "warn" | "muted";

export const FLAG_INFO: Record<CacheFlag, { title: string; tone: FlagTone; text: string }> = {
  cache_lost: {
    title: "Cache lost",
    tone: "bad",
    text: "Read less than half of the expected cache, and the cache TTL is not known to have passed.",
  },
  miss_after_idle: {
    title: "Miss after idle",
    tone: "bad",
    text: "Read less than half of the expected cache after the cache TTL passed.",
  },
  write_spike: {
    title: "Write spike",
    tone: "warn",
    text: "Wrote far more to the cache than this model usually does on a warm request.",
  },
  cold_start: {
    title: "Cold start",
    tone: "muted",
    text: "Nothing to read yet. Expected on the first request and after a model switch.",
  },
  read_unknown: {
    title: "Cache read unknown",
    tone: "muted",
    text: "This route reports cache reads, but not for this request. Its read is unknown, not a miss, and it is left out of the hit rate.",
  },
  no_cache_data: {
    title: "No cache data",
    tone: "muted",
    text: "This route does not report cache usage, so its zeros are unknown, not misses.",
  },
};

export const READ_UNKNOWN_TEXT: Record<ReadUnknown, string> = {
  omitted: "The provider's response did not include a cache-read count.",
  not_recorded: "Recorded before ZDX kept whether the provider reported the cache read, so its stored 0 may not be a real 0.",
};

export const CAUSE_TEXT: Record<CacheCause, string> = {
  first_request: "First request in the thread.",
  model_switch: "The previous request used another model.",
  prefix_changed: "The system prompt, tools, or thinking level changed since the previous request.",
  ttl_expired: "The cache was older than its TTL.",
  ttl_unknown: "The cache may have expired: its TTL or its age is not known.",
  unknown: "No recorded signal explains it.",
};

const REMOVAL_REASONS: [keyof NonNullable<InputTransformations["removed_reasoning"]>, string][] = [
  ["turn_boundary", "turn boundary"],
  ["prefix_mismatch", "prefix mismatch"],
  ["model_mismatch", "model mismatch"],
  ["end_user_mismatch", "end-user mismatch"],
  ["organization_mismatch", "organization mismatch"],
  ["other", "other reason"],
];

/**
 * The provider's report of inputs it withheld from the model, as recorded:
 * `undefined` when the response carried no report (say nothing), one line
 * otherwise. Counts by reason only; it says nothing about the cache.
 */
export function withheldInputsText(report: InputTransformations | undefined): string | undefined {
  if (!report) return undefined;
  const removed = report.removed_reasoning ?? {};
  const parts = REMOVAL_REASONS.filter(([key]) => (removed[key] ?? 0) > 0).map(
    ([key, label]) => `${removed[key]} ${label}`,
  );
  let text = parts.length > 0 ? `Provider withheld reasoning: ${parts.join(", ")}` : "Provider withheld no reasoning";
  if ((report.unrecognized ?? 0) > 0) text += ` · ${report.unrecognized} unrecognized input change(s)`;
  return text;
}

export const REPORTING_TEXT: Record<CacheReporting, string> = {
  reads_and_writes: "reports reads and writes",
  reads: "reports reads (writes are implicit)",
  unreliable: "cache fields not reliable",
};

/**
 * How to show a request's or a model's hit: `unreported` when its route gives
 * no cache data (unknown, never 0%), `empty` when it has cache data but no
 * prompt tokens (no ratio to show), else `known`.
 */
export type HitState = "unreported" | "empty" | "known";

export function hitState(cache: { data: CacheData; hit_ratio?: number } | undefined): HitState {
  if (!cache || cache.data === "not_reported") return "unreported";
  return cache.hit_ratio === undefined ? "empty" : "known";
}

/** The worst flag of a request, or undefined when it has none. */
export function worstFlag(flags: CacheFlag[] | undefined): CacheFlag | undefined {
  if (!flags?.length) return undefined;
  return [...flags].sort((a, b) => FLAG_RANK[a] - FLAG_RANK[b])[0];
}

/** A row of the flagged list: one request, or every request of a model with no cache data. */
export interface FlagRow {
  request: CacheRequest;
  flag: CacheFlag;
  /** Requests folded into this row (`no_cache_data` rows group per model). */
  count: number;
}

/**
 * Flagged requests, most serious first; within a flag, the largest shortfall
 * cost, then the largest shortfall in tokens, then thread order. Requests of a
 * model with no cache data, or with an unknown cache read, fold into one row
 * per model and flag.
 */
export function flagRows(requests: CacheRequest[]): FlagRow[] {
  const rows: FlagRow[] = [];
  const noData = new Map<string, FlagRow>();
  for (const request of requests) {
    const flag = worstFlag(request.span.cache?.flags);
    if (!flag) continue;
    if (FOLDED_FLAGS.has(flag)) {
      const key = `${flag}|${modelKey(request.span.provider, request.span.model)}`;
      const row = noData.get(key);
      if (row) row.count += 1;
      else {
        const created = { request, flag, count: 1 };
        noData.set(key, created);
        rows.push(created);
      }
      continue;
    }
    rows.push({ request, flag, count: 1 });
  }
  const order = new Map(rows.map((row, index) => [row, index]));
  return rows.sort(
    (a, b) =>
      FLAG_RANK[a.flag] - FLAG_RANK[b.flag] ||
      (b.request.span.cost?.shortfall_usd ?? 0) - (a.request.span.cost?.shortfall_usd ?? 0) ||
      (b.request.span.cache?.read_shortfall_tokens ?? 0) - (a.request.span.cache?.read_shortfall_tokens ?? 0) ||
      order.get(a)! - order.get(b)!,
  );
}

export function modelKey(provider: string | undefined, model: string | undefined): string {
  return `${provider ?? ""}:${model ?? ""}`;
}

export function modelName(row: Pick<ModelCacheSummary, "provider" | "model">): string {
  return row.model ?? row.provider ?? "unknown model";
}

export function percent(ratio: number | undefined): string {
  if (ratio === undefined) return "—";
  const value = ratio * 100;
  if (value > 0 && value < 1) return "<1%";
  if (value < 100 && value > 99) return ">99%";
  return `${Math.round(value)}%`;
}

export function tokens(count: number | undefined): string {
  if (count === undefined) return "—";
  if (count >= 1_000_000) return `${(count / 1_000_000).toFixed(count >= 10_000_000 ? 0 : 1)}M`;
  if (count >= 1_000) return `${(count / 1_000).toFixed(count >= 10_000 ? 0 : 1)}k`;
  return String(count);
}

export function usd(value: number | undefined): string {
  if (value === undefined) return "—";
  if (value === 0) return "$0";
  if (Math.abs(value) < 0.01) return "<$0.01";
  return `$${value.toFixed(value >= 100 ? 0 : 2)}`;
}

/** Gaps can be days long; the Timeline formatter tops out at minutes. */
export function gap(ms: number | undefined): string {
  if (ms === undefined) return "—";
  if (ms < 1_000) return `${Math.round(ms)}ms`;
  const seconds = Math.round(ms / 1_000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return seconds % 60 ? `${minutes}m ${seconds % 60}s` : `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return minutes % 60 ? `${hours}h ${minutes % 60}m` : `${hours}h`;
  const days = Math.floor(hours / 24);
  return hours % 24 ? `${days}d ${hours % 24}h` : `${days}d`;
}

/** Short form of a recorded fingerprint, for display only. */
export function shortKey(key: string | undefined): string {
  if (!key) return "—";
  return key.length > 12 ? key.slice(0, 12) : key;
}
