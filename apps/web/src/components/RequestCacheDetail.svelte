<script lang="ts">
  import CacheBar from "./CacheBar.svelte";
  import {
    CAUSE_TEXT,
    FLAG_INFO,
    gap,
    hitState,
    percent,
    READ_UNKNOWN_TEXT,
    REPORTING_TEXT,
    shortKey,
    tokens,
    usd,
    withheldInputsText,
  } from "$lib/cacheView";
  import type { ModelCacheSummary, TrajectorySpan } from "$lib/types";

  /** Cache and cost facts of one model request, as the engine derived them. */
  interface Props {
    span: TrajectorySpan;
    /** The thread summary row of this request's model, for its usual write. */
    model?: ModelCacheSummary;
  }

  let { span, model }: Props = $props();

  let c = $derived(span.cache!);
  let known = $derived(c.data !== "not_reported");
  let hit = $derived(hitState(c));
  let cost = $derived(span.cost);
  let hasCost = $derived(
    !!cost && (cost.usd > 0 || cost.cache_savings_usd > 0 || (cost.shortfall_usd ?? 0) > 0),
  );
  let missed = $derived(c.flags.includes("cache_lost") || c.flags.includes("miss_after_idle"));
  let cold = $derived(c.flags.includes("cold_start"));
  let withheld = $derived(withheldInputsText(span.input_transformations));
</script>

<div class="cache-detail">
  <div class="headline">
    {#if hit === "known"}
      <strong class:bad={missed} class:muted={cold}>{percent(c.hit_ratio)}</strong>
      <span>of the prompt read from cache</span>
    {:else if hit === "empty"}
      <strong class="unknown">—</strong>
      <span>No prompt tokens recorded for this request.</span>
    {:else if c.read_unknown}
      <strong class="unknown">?</strong>
      <span>Hit unknown: the cache read of this request is not known.</span>
    {:else}
      <strong class="unknown">?</strong>
      <span>Hit unknown: this route does not report cache usage.</span>
    {/if}
  </div>

  <CacheBar
    uncached={span.input_tokens ?? 0}
    read={span.cache_read_tokens ?? 0}
    write={span.cache_write_tokens ?? 0}
    {known}
    total={c.prompt_tokens}
    label="Prompt split"
  />
  <p class="legend">
    {#if known}
      <span><i class="dot read"></i>read {(span.cache_read_tokens ?? 0).toLocaleString()}</span>
      <span><i class="dot write"></i>write {(span.cache_write_tokens ?? 0).toLocaleString()}</span>
      <span><i class="dot uncached"></i>uncached {(span.input_tokens ?? 0).toLocaleString()}</span>
    {:else}
      <span
        ><i class="dot unknown"></i>{c.prompt_tokens.toLocaleString()} prompt tokens, {c.read_unknown
          ? "cache read unknown"
          : "split not reported"}</span
      >
    {/if}
    <span>out {(span.output_tokens ?? 0).toLocaleString()}</span>
  </p>

  <dl class="facts">
    <div><dt>Prompt size</dt><dd>{c.prompt_tokens.toLocaleString()}</dd></div>
    <div>
      <dt>Context used</dt>
      <dd>{c.context_fill === undefined ? "—" : percent(c.context_fill)}</dd>
      {#if model?.context_limit}<small>of {tokens(model.context_limit)}</small>{/if}
    </div>
    <div>
      <dt>Since previous request</dt>
      <dd>{c.previous_key ? gap(c.idle_gap_ms) : "first request"}</dd>
      {#if c.model_switch}<small>model switched</small>{/if}
    </div>
    <div>
      <dt>Cache age</dt>
      <dd class:warn={c.ttl_expired === true}>{gap(c.cache_age_ms)}</dd>
      {#if c.ttl_secs !== undefined}
        <small>TTL {gap(c.ttl_secs * 1000)}{c.ttl_expired === true ? " · expired" : ""}</small>
      {:else}
        <small>TTL unknown</small>
      {/if}
    </div>
    <div>
      <dt>Expected read</dt>
      <dd>{c.expected_read_tokens === undefined ? "—" : `~${c.expected_read_tokens.toLocaleString()}`}</dd>
    </div>
    <div>
      <dt>Actual read</dt>
      <dd class:bad={missed}>{known ? (span.cache_read_tokens ?? 0).toLocaleString() : "unknown"}</dd>
      {#if c.read_shortfall_tokens}<small>{c.read_shortfall_tokens.toLocaleString()} short</small>{/if}
    </div>
  </dl>

  {#each c.flags as flag, index (index)}
    <div class={`why ${FLAG_INFO[flag].tone}`}>
      <b>{FLAG_INFO[flag].title}</b>
      <p>{FLAG_INFO[flag].text}</p>
      {#if flag === "read_unknown" && c.read_unknown}
        <p>{READ_UNKNOWN_TEXT[c.read_unknown]}</p>
      {/if}
      {#if flag === "cache_lost" && c.ttl_secs === undefined}
        <p>This route has no fixed cache TTL, so a normal expiry would look the same.</p>
      {:else if flag === "cache_lost" && c.cache_age_ms === undefined}
        <p>The cache age is not known (the previous request has no exact timing), so an expiry cannot be ruled out.</p>
      {/if}
      {#if flag === "write_spike" && model?.median_warm_write_tokens !== undefined}
        <p>
          Wrote {(span.cache_write_tokens ?? 0).toLocaleString()}; this model's usual warm write is
          {model.median_warm_write_tokens.toLocaleString()}.
        </p>
      {/if}
      {#if flag !== "write_spike" && flag !== "no_cache_data" && flag !== "read_unknown" && c.causes.length > 0}
        <p class="cause">Why: {c.causes.map((cause) => CAUSE_TEXT[cause]).join(" ")}</p>
      {/if}
    </div>
  {/each}

  <p class="meta">
    {REPORTING_TEXT[c.reporting]}
    {#if c.prefix_key}
      · prefix <code>{shortKey(c.prefix_key)}</code>
      {#if c.prefix_changed === true}<span class="bad">changed</span>{:else if c.prefix_changed === false}unchanged{/if}
    {/if}
  </p>
  {#if withheld}<p class="meta">{withheld}</p>{/if}

  {#if hasCost && cost}
    <dl class="facts cost">
      <div>
        <dt>{cost.subscription ? "List price" : "Cost"}</dt>
        <dd>{usd(cost.usd)}</dd>
        {#if cost.subscription}<small>subscription: not billed</small>{/if}
      </div>
      <div>
        <dt>Saved by cache</dt>
        <dd class="good">{usd(cost.cache_savings_usd)}</dd>
        {#if cost.subscription}<small>at list price</small>{/if}
      </div>
      {#if cost.shortfall_usd !== undefined}
        <div>
          <dt>Lost to the miss</dt>
          <dd class="bad">≈ {usd(cost.shortfall_usd)}</dd>
          {#if cost.subscription}<small>at list price</small>{/if}
        </div>
      {/if}
    </dl>
  {/if}
</div>

<style>
  .cache-detail { margin-top: 0.85rem; }

  .headline {
    display: flex;
    align-items: baseline;
    gap: 0.45rem;
    margin-bottom: 0.45rem;
  }

  .headline strong {
    font-family: var(--font-mono);
    font-size: 1.25rem;
    line-height: 1;
    color: var(--color-success);
  }

  .headline span {
    font-size: 0.6875rem;
    color: var(--color-muted-foreground);
  }

  .headline strong.unknown,
  .headline strong.muted { color: var(--color-muted-foreground); }
  .headline strong.bad { color: var(--color-destructive); }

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

  .facts {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.45rem;
    margin: 0.75rem 0 0;
  }

  .facts > div {
    min-width: 0;
    padding: 0.55rem;
    border-radius: 0.45rem;
    background: var(--color-card);
  }

  .facts dt {
    font-size: 0.5625rem;
    line-height: 1.2;
    letter-spacing: 0.04em;
    text-transform: uppercase;
    color: var(--color-muted-foreground);
  }

  .facts dd {
    overflow: hidden;
    margin: 0.15rem 0 0;
    font-family: var(--font-mono);
    font-size: 0.6875rem;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .facts small {
    display: block;
    font-size: 0.5625rem;
    color: var(--color-muted-foreground);
  }

  .good { color: var(--color-success); }
  .bad { color: var(--color-destructive); }
  .warn { color: var(--color-warning); }

  .why {
    margin-top: 0.6rem;
    padding: 0.55rem 0.65rem;
    border-radius: 0.45rem;
    font-size: 0.6875rem;
    line-height: 1.45;
    background: var(--color-muted);
  }

  .why.bad { background: color-mix(in srgb, var(--color-destructive) 10%, transparent); color: inherit; }
  .why.warn { background: color-mix(in srgb, var(--color-warning) 11%, transparent); color: inherit; }
  .why b { display: block; }
  .why p { margin: 0.1rem 0 0; color: var(--color-muted-foreground); }
  .why .cause { margin-top: 0.25rem; color: var(--color-foreground); }

  .meta {
    margin: 0.6rem 0 0;
    font-family: var(--font-mono);
    font-size: 0.5625rem;
    color: var(--color-muted-foreground);
  }

  .meta code { color: var(--color-foreground); }

  @media (min-width: 48rem) {
    .facts { grid-template-columns: repeat(3, minmax(0, 1fr)); }
  }
</style>
