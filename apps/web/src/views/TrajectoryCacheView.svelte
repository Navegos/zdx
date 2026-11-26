<script lang="ts">
  import CacheBar from "../components/CacheBar.svelte";
  import {
    cacheRequests,
    FLAG_INFO,
    flagRows,
    gap,
    hitState,
    modelKey,
    modelName,
    percent,
    REPORTING_TEXT,
    tokens,
    usd,
    worstFlag,
    CAUSE_TEXT,
    type CacheRequest,
  } from "$lib/cacheView";
  import type { CacheFlag, ThreadCache, ThreadTrajectoryReport, TrajectorySpan } from "$lib/types";

  interface Props {
    trajectory: ThreadTrajectoryReport;
    cache: ThreadCache;
    selectedKey: string | null;
    onselect: (span: TrajectorySpan) => void;
  }

  let { trajectory, cache, selectedKey, onselect }: Props = $props();

  let requests = $derived(cacheRequests(trajectory));
  let rows = $derived(flagRows(requests));
  let maxPrompt = $derived(Math.max(1, ...requests.map((r) => r.span.cache?.prompt_tokens ?? 0)));
  let flagCounts = $derived(
    (Object.entries(cache.flag_counts ?? {}) as [CacheFlag, number][])
      .filter(([, count]) => count > 0)
      .sort(([a], [b]) => order(a) - order(b)),
  );
  let hasMoney = $derived(cache.cost_usd > 0 || cache.cache_savings_usd > 0 || cache.shortfall_usd > 0);
  let hasSubscription = $derived(cache.models.some((row) => row.subscription && row.requests > 0));
  /** Columns from each event label (idle gap, model switch) to the next one: the label's room. */
  let eventRoom = $derived.by(() => {
    const room = new Map<number, number>();
    let next = requests.length;
    for (let index = requests.length - 1; index >= 0; index -= 1) {
      const c = requests[index].span.cache;
      if (c?.ttl_expired || c?.model_switch) {
        room.set(index, next - index);
        next = index;
      }
    }
    return room;
  });

  const FLAG_ORDER: CacheFlag[] = [
    "cache_lost",
    "miss_after_idle",
    "write_spike",
    "cold_start",
    "read_unknown",
    "no_cache_data",
  ];
  /** Flags that mean "unknown", not a problem: no severity colour. */
  const NEUTRAL_FLAGS: CacheFlag[] = ["no_cache_data", "read_unknown", "cold_start"];
  function order(flag: CacheFlag): number {
    return FLAG_ORDER.indexOf(flag);
  }

  function height(value: number | undefined): string {
    return `${((value ?? 0) / maxPrompt) * 100}%`;
  }

  function known(span: TrajectorySpan): boolean {
    return span.cache?.data !== "not_reported";
  }

  function rowWhere(request: CacheRequest, count: number): string {
    if (count > 1) return `${count} requests`;
    return `T${request.turn} · #${request.number}`;
  }

  function rowDetail(request: CacheRequest, flag: CacheFlag): string {
    const c = request.span.cache;
    if (!c) return "";
    if (flag === "cache_lost" || flag === "miss_after_idle") {
      const parts = [`read ${tokens(request.span.cache_read_tokens)} of ~${tokens(c.expected_read_tokens)} expected`];
      if (c.cache_age_ms !== undefined) parts.push(`cache age ${gap(c.cache_age_ms)}`);
      return parts.join(" · ");
    }
    if (flag === "write_spike") {
      const median = cache.models.find(
        (m) => modelKey(m.provider, m.model) === modelKey(request.span.provider, request.span.model),
      )?.median_warm_write_tokens;
      return `wrote ${tokens(request.span.cache_write_tokens)}${median !== undefined ? ` · usual ${tokens(median)}` : ""}`;
    }
    if (flag === "no_cache_data") return modelName(request.span);
    if (flag === "read_unknown") return `${modelName(request.span)} · read unknown, not counted as a miss`;
    return `${tokens(c.prompt_tokens)}-token prompt, nothing cached yet`;
  }

  function shortModel(model: string | undefined): string {
    return model?.split("/").pop() ?? "model";
  }

  function causes(request: CacheRequest): string {
    return (request.span.cache?.causes ?? []).map((cause) => CAUSE_TEXT[cause]).join(" ");
  }
</script>

<div class="cache-view">
  <section class="card">
    <p class="eyebrow">Prompt cache</p>
    <div class="headline">
      {#if cache.reported_requests === 0}
        <strong class="unknown">—</strong>
        <span>No request in this thread reports cache data.</span>
      {:else if cache.hit_ratio === undefined}
        <strong class="unknown">—</strong>
        <span>No prompt tokens recorded yet.</span>
      {:else}
        <strong>{percent(cache.hit_ratio)}</strong>
        <span>
          of prompt tokens read from cache · {cache.reported_requests} of {cache.requests} request{cache.requests === 1
            ? ""
            : "s"} with cache data
        </span>
      {/if}
    </div>

    <CacheBar
      uncached={cache.uncached_tokens}
      read={cache.cache_read_tokens}
      write={cache.cache_write_tokens}
      known={cache.reported_requests > 0}
      total={cache.unreported_prompt_tokens}
      label="Thread prompt split"
    />
    <p class="legend">
      <span><i class="dot read"></i>read {tokens(cache.cache_read_tokens)}</span>
      <span><i class="dot write"></i>write {tokens(cache.cache_write_tokens)}</span>
      <span><i class="dot uncached"></i>uncached {tokens(cache.uncached_tokens)}</span>
      {#if cache.unreported_prompt_tokens > 0}
        <span><i class="dot unknown"></i>not reported {tokens(cache.unreported_prompt_tokens)}</span>
      {/if}
    </p>

    {#if hasMoney}
      <dl class="money">
        <div><dt>Saved by cache</dt><dd class="good">{usd(cache.cache_savings_usd)}</dd></div>
        <div><dt>Lost to misses</dt><dd class:bad={cache.shortfall_usd > 0}>{usd(cache.shortfall_usd)}</dd></div>
        {#if cache.billed_usd !== cache.cost_usd}
          <div><dt>Billed</dt><dd>{usd(cache.billed_usd)}</dd></div>
          <div><dt>List price</dt><dd>{usd(cache.cost_usd)}</dd></div>
        {:else}
          <div><dt>Cost</dt><dd>{usd(cache.cost_usd)}</dd></div>
        {/if}
      </dl>
      {#if hasSubscription}
        <p class="note">
          Savings and miss cost use list prices. Subscription requests are not billed, so for them these are not money
          spent.
        </p>
      {/if}
    {/if}
    {#if cache.unpriced_requests > 0}
      <p class="note">{cache.unpriced_requests} request{cache.unpriced_requests === 1 ? "" : "s"} without a known price.</p>
    {/if}

    {#if flagCounts.length > 0}
      <div class="chips">
        {#each flagCounts as [flag, count], index (index)}
          <span class={`chip ${FLAG_INFO[flag].tone}`}>{FLAG_INFO[flag].title} {count}</span>
        {/each}
      </div>
    {/if}

    {#if cache.models.length > 0}
      <div class="models">
        {#each cache.models as row, index (index)}
          {@const rowHit = hitState(row)}
          <div class="model">
            <div class="model-head">
              <strong>{modelName(row)}</strong>
              <b class:unknown={rowHit !== "known"}>
                {rowHit === "unreported" ? "no data" : percent(row.hit_ratio)}
              </b>
            </div>
            <CacheBar
              uncached={row.uncached_tokens}
              read={row.cache_read_tokens}
              write={row.cache_write_tokens}
              known={row.reported_requests > 0}
              total={row.unreported_prompt_tokens}
              label={`${modelName(row)} prompt split`}
            />
            <p class="model-meta">
              {[
                row.provider,
                `${row.requests} req`,
                REPORTING_TEXT[row.reporting],
                row.ttl_secs !== undefined ? `TTL ${gap(row.ttl_secs * 1000)}` : null,
                row.subscription ? "subscription" : null,
              ]
                .filter(Boolean)
                .join(" · ")}
            </p>
          </div>
        {/each}
      </div>
    {/if}
  </section>

  {#if requests.length > 0}
    <section class="card chart-card">
      <div class="chart-head">
        <p class="eyebrow">Requests in order</p>
        <p class="legend">
          <span><i class="dot read"></i>read</span>
          <span><i class="dot write"></i>write</span>
          <span><i class="dot uncached"></i>uncached</span>
          <span><i class="dash"></i>expected read</span>
        </p>
      </div>
      <div class="chart-scroll">
        <div class="chart" role="group" aria-label="Model requests in thread order">
          {#each requests as request, index (request.span.key)}
            {@const c = request.span.cache}
            {@const flag = worstFlag(c?.flags)}
            {@const hit = hitState(c)}
            <button
              type="button"
              class="col"
              class:turn-start={request.newTurn && index > 0}
              class:idle={c?.ttl_expired === true}
              class:selected={selectedKey === request.span.key}
              aria-label={`Turn ${request.turn} request ${request.number}, ${hit === "unreported" ? (c?.read_unknown ? "cache read unknown" : "no cache data") : hit === "empty" ? "no prompt tokens" : `${percent(c?.hit_ratio)} hit`}${flag ? `, ${FLAG_INFO[flag].title}` : ""}`}
              onclick={() => onselect(request.span)}
            >
              <span class="marks">
                {#if request.newTurn}<span class="turn-mark">T{request.turn}</span>{/if}
                {#if c?.ttl_expired}
                  <span class="event idle-mark" style={`--room:${eventRoom.get(index) ?? 1}`}
                    >{gap(c.idle_gap_ms ?? c.cache_age_ms)} idle</span
                  >
                {:else if c?.model_switch}
                  <span class="event" style={`--room:${eventRoom.get(index) ?? 1}`}
                    >↔ {shortModel(request.span.model)}</span
                  >
                {/if}
              </span>
              <span class={`hit ${flag ? FLAG_INFO[flag].tone : ""}`}>
                {hit === "unreported" ? "?" : hit === "empty" ? "—" : Math.round((c?.hit_ratio ?? 0) * 100)}
              </span>
              <span class="bar">
                {#if c && known(request.span)}
                  <i class="uncached" style={`height:${height(request.span.input_tokens)}`}></i>
                  <i class="write" style={`height:${height(request.span.cache_write_tokens)}`}></i>
                  <i class="read" style={`height:${height(request.span.cache_read_tokens)}`}></i>
                {:else if c}
                  <i class="unknown" style={`height:${height(c.prompt_tokens)}`}></i>
                {/if}
                {#if c?.expected_read_tokens !== undefined}
                  <b class="expected" style={`bottom:${height(c.expected_read_tokens)}`}></b>
                {/if}
              </span>
              <span class="num">{request.number}</span>
              <span class={`flag-dot ${flag && !NEUTRAL_FLAGS.includes(flag) ? FLAG_INFO[flag].tone : ""}`}></span>
            </button>
          {/each}
        </div>
      </div>
      <p class="note chart-note">
        Number above a bar: % of its prompt read from cache. T = new turn. Tap a bar for the request.
      </p>
    </section>

    <section class="card flags">
      <p class="eyebrow">Flagged requests</p>
      {#if rows.length === 0}
        <p class="note">No request stands out.</p>
      {:else}
        {#each rows as row, index (index)}
          <button type="button" class="flag-row" onclick={() => onselect(row.request.span)}>
            <span class={`sev ${FLAG_INFO[row.flag].tone}`}></span>
            <span class="flag-main">
              <strong>{FLAG_INFO[row.flag].title}</strong>
              <small>{rowDetail(row.request, row.flag)}</small>
              {#if causes(row.request) && row.flag !== "cold_start"}
                <small class="why">Why: {causes(row.request)}</small>
              {/if}
              {#if row.request.span.cost?.shortfall_usd}
                <small class="cost">≈ {usd(row.request.span.cost.shortfall_usd)} extra</small>
              {/if}
            </span>
            <span class="where">{rowWhere(row.request, row.count)}</span>
          </button>
        {/each}
      {/if}
    </section>
  {:else}
    <p class="note">No model requests yet.</p>
  {/if}
</div>

<style>
  .cache-view {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 0.625rem;
  }

  .card {
    padding: 0.8rem 0.75rem;
    border: 1px solid var(--color-border);
    border-radius: 0.65rem;
    background: color-mix(in srgb, var(--color-card) 45%, var(--color-surface));
  }

  .eyebrow {
    margin: 0;
    font-family: var(--font-mono);
    font-size: 0.625rem;
    font-weight: 600;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    color: var(--color-muted-foreground);
  }

  .headline {
    display: flex;
    align-items: baseline;
    gap: 0.5rem;
    margin: 0.3rem 0 0.6rem;
  }

  .headline strong {
    font-family: var(--font-mono);
    font-size: 1.5rem;
    line-height: 1;
    color: var(--color-success);
  }

  .headline span {
    font-size: 0.6875rem;
    line-height: 1.35;
    color: var(--color-muted-foreground);
  }

  .unknown { color: var(--color-muted-foreground) !important; }

  .legend {
    display: flex;
    flex-wrap: wrap;
    gap: 0.15rem 0.7rem;
    margin: 0.35rem 0 0;
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    color: var(--color-muted-foreground);
  }

  .dot {
    display: inline-block;
    width: 0.5rem;
    height: 0.5rem;
    margin-right: 0.25rem;
    border-radius: 2px;
    vertical-align: -0.05rem;
  }

  .dot.read { background: var(--color-cache-read); }
  .dot.write { background: var(--color-cache-write); }
  .dot.uncached { background: var(--color-cache-uncached); }
  .dot.unknown {
    outline: 1px solid var(--color-cache-uncached);
    background: repeating-linear-gradient(135deg, var(--color-cache-uncached) 0 2px, transparent 2px 4px);
  }

  .dash {
    display: inline-block;
    width: 0.7rem;
    margin-right: 0.25rem;
    border-top: 2px dashed var(--color-foreground);
    vertical-align: 0.15rem;
  }

  .money {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 1px;
    overflow: hidden;
    margin: 0.75rem 0 0;
    border: 1px solid var(--color-border);
    border-radius: 0.5rem;
    background: var(--color-border);
  }

  .money > div {
    padding: 0.45rem;
    background: var(--color-surface);
  }

  .money > div:last-child:nth-child(odd) { grid-column: span 2; }

  .money dt {
    font-size: 0.5625rem;
    letter-spacing: 0.04em;
    text-transform: uppercase;
    color: var(--color-muted-foreground);
  }

  .money dd {
    margin: 0.1rem 0 0;
    font-family: var(--font-mono);
    font-size: 0.75rem;
  }

  .good { color: var(--color-success); }
  .bad { color: var(--color-destructive); }

  .note {
    margin: 0.5rem 0 0;
    font-size: 0.625rem;
    color: var(--color-muted-foreground);
  }

  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
    margin-top: 0.65rem;
  }

  .chip {
    padding: 0.15rem 0.45rem;
    border-radius: 999px;
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    background: var(--color-muted);
    color: var(--color-muted-foreground);
  }

  .chip.bad {
    background: color-mix(in srgb, var(--color-destructive) 14%, transparent);
    color: var(--color-destructive);
  }

  .chip.warn {
    background: color-mix(in srgb, var(--color-warning) 16%, transparent);
    color: var(--color-warning);
  }

  .models {
    display: grid;
    gap: 0.6rem;
    margin-top: 0.8rem;
    padding-top: 0.7rem;
    border-top: 1px solid var(--color-border);
  }

  .model-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.5rem;
    margin-bottom: 0.25rem;
    font-family: var(--font-mono);
    font-size: 0.6875rem;
  }

  .model-head strong {
    overflow: hidden;
    font-weight: 600;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .model-head b { color: var(--color-success); }

  .model-meta {
    margin: 0.25rem 0 0;
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    color: var(--color-muted-foreground);
  }

  .chart-card { padding-inline: 0; }
  .chart-head { padding-inline: 0.75rem; }

  .chart-scroll {
    overflow-x: auto;
    margin-top: 0.55rem;
    padding: 0 0.75rem;
    scrollbar-width: thin;
    -webkit-overflow-scrolling: touch;
  }

  .chart {
    display: flex;
    align-items: stretch;
    min-width: 100%;
    width: max-content;
  }

  .col {
    position: relative;
    display: grid;
    flex: 1 0 1.35rem;
    max-width: 3rem;
    grid-template-rows: 1.5rem 0.9rem 6.5rem 0.9rem 0.6rem;
    justify-items: center;
    padding: 0 1px;
    border-radius: 0.3rem;
  }

  .col.selected { background: color-mix(in srgb, var(--color-foreground) 8%, transparent); }

  .col.turn-start::before,
  .col.idle::after {
    position: absolute;
    top: 0.2rem;
    bottom: 1.5rem;
    left: -1px;
    content: "";
  }

  .col.turn-start::before { border-left: 1px dashed var(--color-muted-foreground); }
  .col.idle::after { border-left: 2px dotted var(--color-warning); }

  .marks {
    position: relative;
    width: 100%;
    font-family: var(--font-mono);
    font-size: 0.5rem;
    line-height: 0.75rem;
    white-space: nowrap;
  }

  .marks > span {
    position: absolute;
    left: 0.2rem;
    z-index: 1;
  }

  .turn-mark { top: 0; color: var(--color-foreground); }
  .event {
    top: 0.75rem;
    overflow: hidden;
    max-width: calc(var(--room) * 100% - 0.35rem);
    text-overflow: ellipsis;
    color: var(--color-muted-foreground);
  }
  .idle-mark { color: var(--color-warning); }

  .hit {
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    line-height: 0.9rem;
    color: var(--color-foreground);
  }

  .hit.bad { font-weight: 700; color: var(--color-destructive); }
  .hit.warn { font-weight: 700; color: var(--color-warning); }
  .hit.muted { color: var(--color-muted-foreground); }

  .bar {
    position: relative;
    display: flex;
    flex-direction: column;
    justify-content: flex-end;
    width: 66%;
    min-width: 0.5rem;
    border-bottom: 1px solid var(--color-border);
  }

  .bar i { display: block; width: 100%; }
  .bar .read { background: var(--color-cache-read); }
  .bar .write { background: var(--color-cache-write); }
  .bar .uncached { background: var(--color-cache-uncached); }
  .bar .unknown {
    outline: 1px solid var(--color-cache-uncached);
    background: repeating-linear-gradient(135deg, var(--color-cache-uncached) 0 2px, transparent 2px 5px);
  }

  .expected {
    position: absolute;
    left: -0.2rem;
    right: -0.2rem;
    border-top: 2px dashed var(--color-foreground);
  }

  .num {
    font-family: var(--font-mono);
    font-size: 0.5rem;
    line-height: 0.9rem;
    color: var(--color-muted-foreground);
  }

  .col.selected .num { font-weight: 700; color: var(--color-foreground); }

  .flag-dot {
    width: 0.35rem;
    height: 0.35rem;
    border-radius: 50%;
  }

  .flag-dot.bad { background: var(--color-destructive); }
  .flag-dot.warn { background: var(--color-warning); }

  .chart-note { padding-inline: 0.75rem; }

  .flags { padding-bottom: 0.2rem; }

  .flag-row {
    display: grid;
    width: 100%;
    grid-template-columns: 0.5rem minmax(0, 1fr) auto;
    gap: 0.55rem;
    align-items: start;
    min-height: 2.75rem;
    padding: 0.55rem 0;
    border-top: 1px solid var(--color-border);
    text-align: left;
  }

  .flags .eyebrow + .flag-row { margin-top: 0.45rem; }

  .sev {
    width: 0.5rem;
    height: 0.5rem;
    margin-top: 0.3rem;
    border-radius: 50%;
    background: var(--color-muted-foreground);
  }

  .sev.bad { background: var(--color-destructive); }
  .sev.warn { background: var(--color-warning); }

  .flag-main { min-width: 0; }
  .flag-main strong { display: block; font-size: 0.75rem; }
  .flag-main small {
    display: block;
    margin-top: 0.1rem;
    font-size: 0.6875rem;
    line-height: 1.4;
    color: var(--color-muted-foreground);
  }

  .flag-main .why { color: var(--color-foreground); }
  .flag-main .cost { font-family: var(--font-mono); color: var(--color-destructive); }

  .where {
    padding-top: 0.15rem;
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    white-space: nowrap;
    color: var(--color-muted-foreground);
  }
</style>
