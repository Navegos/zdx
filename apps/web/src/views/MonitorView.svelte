<script lang="ts">
  import { api, ApiError } from "$lib/api";
  import type { MonitorJob, MonitorResponse, WorkspacesResponse } from "$lib/types";
  import { router, MONITOR_SECTION_LABELS, type MonitorSection } from "$lib/router.svelte";
  import { haptic } from "$lib/telegram";
  import { resetClock, resetCountdown } from "$lib/time";
  import { runAges } from "$lib/run";
  import { jobFailed, peakQuota as peakQuotaOf, servicesLabel } from "$lib/monitorSummary";
  import { providerColor } from "$lib/usageChart";
  import WorkspacesPane from "./WorkspacesPane.svelte";
  import UsagePane from "./UsagePane.svelte";

  interface Props {
    section: MonitorSection;
    onmenu: () => void;
  }

  let { section, onmenu }: Props = $props();

  let data = $state<MonitorResponse | null>(null);
  let workspaces = $state<WorkspacesResponse | null>(null);
  let error = $state("");
  let loading = $state(true);
  // Bumped by the refresh button; the usage report reloads only then or when
  // its window changes, never on the 30s poll.
  let usageRefresh = $state(0);
  // Reset countdowns are measured against this, not against the snapshot time.
  let now = $state(Date.now());

  async function load(showSpinner = true) {
    if (showSpinner) loading = true;
    error = "";
    try {
      // Workspaces come from their own endpoint; the dashboard snapshot is not
      // needed there.
      if (section === "workspaces") workspaces = await api.workspaces();
      else data = await api.monitor();
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
    } finally {
      loading = false;
      now = Date.now();
    }
  }

  $effect(() => {
    load();
  });

  // The server caches most of the snapshot for 30s, so polling faster only
  // burns battery. Active agents are read fresh on every request, so while
  // any runs the view polls every 5s to keep their status current.
  // Workspace settings change only on edits, so they refresh manually.
  let agentsActive = $derived((data?.active_agents.length ?? 0) > 0);
  $effect(() => {
    const period = agentsActive ? 5_000 : 30_000;
    const timer = setInterval(() => {
      now = Date.now();
      if (document.visibilityState === "visible" && section !== "workspaces") load(false);
    }, period);
    return () => clearInterval(timer);
  });

  // Overview renders every dashboard section; workspaces is its own view.
  let show = $derived((s: MonitorSection) => section === "overview" || section === s);

  // Jobs: presentation only; status, next run, and outcome come from the
  // shared engine summary.
  function scheduleLabel(job: MonitorJob): string {
    if (!job.schedule) return "invalid file";
    if (job.schedule.kind === "recurring") return job.schedule.cron;
    if (job.schedule.kind === "once") return `once ${resetClock(new Date(job.schedule.run_at), now)}`;
    return "manual";
  }

  function statusClass(job: MonitorJob): string {
    if (job.status === "invalid" || job.status === "expired" || job.status === "interrupted") {
      return "text-destructive";
    }
    if (job.status === "running" || job.status === "due") return "text-warning";
    return jobFailed(job) ? "text-destructive" : "text-muted-foreground";
  }

  let peakQuota = $derived(peakQuotaOf(data));
</script>

<header
  class="flex shrink-0 items-center gap-1.5 border-b border-border px-2 py-2"
  style="padding-top: calc(var(--tg-safe-top) + 0.5rem)"
>
  <button
    type="button"
    onclick={onmenu}
    aria-label="Open menu"
    class="rounded-sm p-1.5 text-muted-foreground hover:bg-accent"
  >
    <svg viewBox="0 0 24 24" class="size-4" aria-hidden="true">
      <path
        fill="none"
        stroke="currentColor"
        stroke-width="1.75"
        stroke-linecap="round"
        d="M3 6h18M3 12h18M3 18h18"
      />
    </svg>
  </button>

  <h1 class="m-0 min-w-0 flex-1 truncate text-[0.9375rem] leading-tight font-semibold tracking-tight">
    {MONITOR_SECTION_LABELS[section]}
  </h1>

  <button
    type="button"
    onclick={() => {
      haptic();
      usageRefresh++;
      load(false);
    }}
    aria-label="Refresh"
    class="rounded-sm p-1.5 text-muted-foreground hover:bg-accent"
  >
    <svg viewBox="0 0 24 24" class="size-4" aria-hidden="true">
      <path
        fill="none"
        stroke="currentColor"
        stroke-width="1.75"
        stroke-linecap="round"
        stroke-linejoin="round"
        d="M21 12a9 9 0 1 1-2.64-6.36M21 3v6h-6"
      />
    </svg>
  </button>
</header>

<div class="scroll-area flex-1 px-3 py-3">
  {#if loading}
    <p class="py-8 text-center text-xs text-muted-foreground">Loading…</p>
  {:else if error}
    <p class="rounded-md border border-destructive px-3 py-2 text-xs text-destructive">{error}</p>
  {:else if section === "workspaces"}
    {#if workspaces}
      <div class="mx-auto flex max-w-3xl flex-col gap-3 pb-6">
        <WorkspacesPane workspaces={workspaces.workspaces} />
      </div>
    {/if}
  {:else if data}
    <div class="mx-auto flex max-w-3xl flex-col gap-3 pb-6">
      {#if section === "overview"}
        <div class="grid grid-cols-3 gap-2">
          {#each [{ label: "services", value: servicesLabel(data) }, { label: "agents", value: String(data.active_agents.length) }, { label: "quota", value: peakQuota }] as m (m.label)}
            <div class="rounded-lg border border-border bg-card px-2.5 py-2">
              <p class="m-0 font-mono text-xxs uppercase text-muted-foreground">{m.label}</p>
              <p class="m-0 text-lg font-semibold tracking-tight tabular-nums">{m.value}</p>
            </div>
          {/each}
        </div>
      {/if}

      {#if show("agents")}
        <section>
          <h2 class="sec">Active agents</h2>
          {#if data.active_agents.length === 0}
            <p class="rounded-md border border-border bg-card px-2.5 py-2 text-xs text-muted-foreground">
              No agents running.
            </p>
          {:else}
            <div class="flex flex-col gap-1.5">
              {#each data.active_agents as agent, ai (ai)}
                <button
                  type="button"
                  disabled={!agent.thread_id}
                  onclick={() => agent.thread_id && router.openThread(agent.thread_id, "agent")}
                  class="w-full rounded-md border border-border bg-card px-2.5 py-2 text-left disabled:opacity-60"
                >
                  <div class="flex items-baseline gap-2">
                    <span class="font-mono text-xs font-medium"
                      >{agent.role ?? agent.surface ?? "agent"}</span
                    >
                    <span class="ml-auto font-mono text-xxs text-muted-foreground"
                      >{agent.uptime}</span
                    >
                  </div>
                  <p class="m-0 truncate font-mono text-xxs text-muted-foreground">
                    {agent.model ?? "—"} · {agent.run.label}
                  </p>
                  {#if runAges(agent.run)}
                    <p class="m-0 truncate font-mono text-xxs text-muted-foreground opacity-70">
                      {runAges(agent.run)}
                    </p>
                  {/if}
                </button>
              {/each}
            </div>
          {/if}
        </section>
      {/if}

      {#if show("services")}
        <section>
          <h2 class="sec">Services</h2>
          <div class="flex flex-col gap-1.5">
            {#each data.services as svc (svc.name)}
              <div
                class="flex items-center gap-2 rounded-md border border-border bg-card px-2.5 py-1.5"
              >
                <span
                  class="size-1.5 rounded-full {svc.running
                    ? 'bg-success'
                    : 'bg-muted-foreground/40'}"
                ></span>
                <span class="font-mono text-xs">{svc.name}</span>
                <span class="ml-auto font-mono text-xxs text-muted-foreground">
                  {svc.running ? (svc.uptime ?? "up") : "stopped"}
                </span>
              </div>
            {/each}
          </div>
        </section>

        {#if data.background_processes.length}
          <section>
            <h2 class="sec">Background</h2>
            <div class="flex flex-col gap-1.5">
              {#each data.background_processes as bg (bg.id)}
                <div class="rounded-md border border-border bg-card px-2.5 py-1.5">
                  <p class="m-0 truncate font-mono text-xs">{bg.command}</p>
                  <p class="m-0 font-mono text-xxs text-muted-foreground">
                    {bg.id} · pid {bg.pid} · {bg.uptime}
                  </p>
                </div>
              {/each}
            </div>
          </section>
        {/if}
      {/if}

      {#if show("usage")}
        {#if data.subscriptions.length || data.subscriptions_status === "pending"}
          <section>
            <h2 class="sec">
              Subscriptions
              {#if data.subscriptions_status === "pending"}
                <span class="font-mono text-xxs font-normal text-muted-foreground">loading…</span>
              {:else if data.subscriptions_status === "stale"}
                <span class="font-mono text-xxs font-normal text-muted-foreground">
                  {data.subscriptions_age} old · refreshing
                </span>
              {/if}
            </h2>
            <ol class="quotas m-0 flex list-none flex-col divide-y divide-border rounded-md border border-border bg-card p-0">
              {#each data.subscriptions as sub, si (si)}
                <li class="px-3 py-2.5">
                  <div class="flex min-w-0 items-center gap-2">
                    <span
                      class="inline-block size-[7px] shrink-0 rounded-full"
                      style="background: {providerColor(sub.provider) ?? 'var(--color-muted-foreground)'}"
                    ></span>
                    <span class="truncate text-[0.8125rem] font-semibold">{sub.name}</span>
                    {#if sub.plan}
                      <span class="min-w-0 truncate text-xs text-muted-foreground">{sub.plan}</span>
                    {/if}
                  </div>
                  {#if sub.error}
                    <p class="m-0 mt-1 pl-[15px] text-xs text-destructive">✗ {sub.error}</p>
                  {:else if sub.windows.length === 0}
                    <p class="m-0 mt-1 pl-[15px] text-xs text-muted-foreground">No quota windows reported.</p>
                  {/if}
                  <!-- Keyed by index: a provider can report several windows with
                       the same label (two `weekly` quotas on different scopes),
                       so the label is not unique and would abort the render. -->
                  {#each sub.windows as w, wi (wi)}
                    {@const reset = w.resets_at ? new Date(w.resets_at) : null}
                    {@const used = w.used_percent}
                    <div class="quota-row">
                      <span class="q-label truncate text-xs">{w.label}</span>
                      <span class="q-bar h-1.5 overflow-hidden rounded-full bg-muted">
                        <span
                          class="block h-full rounded-full"
                          class:bg-success={used < 70}
                          class:bg-warning={used >= 70 && used < 90}
                          class:bg-destructive={used >= 90}
                          style="width: {Math.min(100, used)}%"
                        ></span>
                      </span>
                      <span
                        class="q-pct text-right font-mono text-xs tabular-nums"
                        class:text-warning={used >= 70 && used < 90}
                        class:text-destructive={used >= 90}>{used > 0 && used < 1 ? "<1" : used.toFixed(0)}%</span
                      >
                      <span class="q-meta text-xxs text-muted-foreground">
                        {#if w.scope}
                          <span class="q-scope" title={w.scope}>{w.scope}</span>
                        {/if}
                        <span class="q-reset truncate tabular-nums">
                          {#if reset && !Number.isNaN(reset.getTime())}
                            {resetCountdown(reset, now)} ·
                            <time datetime={w.resets_at}>{resetClock(reset, now)}</time>
                          {:else}
                            reset time unknown
                          {/if}
                        </span>
                      </span>
                    </div>
                  {/each}
                </li>
              {/each}
            </ol>
          </section>
        {/if}

        <UsagePane refresh={usageRefresh} />
      {/if}

      {#if show("config") && !data.config}
        <section>
          <h2 class="sec">Config</h2>
          <p class="m-0 text-xxs text-muted-foreground">
            Unavailable: {data.config_error ?? "the config did not load"}
          </p>
        </section>
      {:else if show("config") && data.config}
        <section>
          <h2 class="sec">Config</h2>
          <dl class="rounded-md border border-border bg-card px-2.5 py-2 font-mono text-xxs">
            {#each [["model", data.config.model_mode ? `${data.config.model_mode} → ${data.config.model}` : data.config.model], ["thinking", data.config.thinking], ["max tokens", data.config.max_tokens === null ? "—" : String(data.config.max_tokens)], ["subagents", data.config.subagents_enabled ? "on" : "off"], ["modes", String(data.config.mode_count)], ["server port", String(data.config.server_port)]] as [k, v] (k)}
              <div class="flex justify-between gap-3 py-0.5">
                <dt class="text-muted-foreground">{k}</dt>
                <dd class="m-0 truncate text-right">{v}</dd>
              </div>
            {/each}
          </dl>
        </section>

        {#if data.config.helper_models.length}
          <section>
            <h2 class="sec">Helper models</h2>
            <dl class="rounded-md border border-border bg-card px-2.5 py-2 font-mono text-xxs">
              {#each data.config.helper_models as h (h.role)}
                <div class="flex justify-between gap-3 py-0.5">
                  <dt class="text-muted-foreground">{h.role}</dt>
                  <dd class="m-0 truncate text-right">{h.model}</dd>
                </div>
              {/each}
            </dl>
          </section>
        {/if}
      {/if}

      {#if show("jobs")}
        <section>
          <h2 class="sec">Jobs</h2>
          {#if data.jobs_error}
            <p class="rounded-md border border-destructive px-2.5 py-2 text-xs text-destructive">
              {data.jobs_error}
            </p>
          {:else if data.jobs.length === 0}
            <p class="rounded-md border border-border bg-card px-2.5 py-2 text-xs text-muted-foreground">
              None configured.
            </p>
          {:else}
            <div class="flex flex-col gap-1.5">
              {#each data.jobs as job (job.name)}
                {@const threadId = job.last_run?.thread_id ?? null}
                {@const problem = job.error ?? (jobFailed(job) ? job.last_run?.error : null)}
                <button
                  type="button"
                  disabled={!threadId}
                  onclick={() => threadId && router.openThread(threadId, "transcript")}
                  class="w-full rounded-md border border-border bg-card px-2.5 py-2 text-left disabled:cursor-default"
                >
                  <div class="flex items-baseline gap-2">
                    <span class="truncate font-mono text-xs font-medium">{job.name}</span>
                    <span class="ml-auto shrink-0 font-mono text-xxs {statusClass(job)}">
                      {job.status}
                    </span>
                  </div>
                  <p class="m-0 truncate font-mono text-xxs text-muted-foreground">
                    {scheduleLabel(job)}{job.next_run_at && job.schedule?.kind === "recurring"
                      ? ` · next ${resetClock(new Date(job.next_run_at), now)}`
                      : ""}
                  </p>
                  {#if job.last_run}
                    <p
                      class="m-0 truncate font-mono text-xxs {jobFailed(job)
                        ? 'text-destructive'
                        : 'text-muted-foreground'}"
                    >
                      last {job.last_run.outcome} {resetClock(new Date(job.last_run.finished_at), now)}
                      · {job.last_run.trigger}
                    </p>
                  {/if}
                  {#if problem}
                    <p class="m-0 mt-0.5 line-clamp-2 text-xxs text-destructive">{problem}</p>
                  {/if}
                </button>
              {/each}
            </div>
          {/if}
        </section>
      {/if}
    </div>
  {/if}
</div>

<style>
  .sec {
    margin: 0 0 0.4rem;
    font-family: var(--font-mono);
    font-size: 0.625rem;
    font-weight: 500;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    color: var(--color-muted-foreground);
  }

  .quotas {
    container-type: inline-size;
  }

  /* Phone: label, bar, and percent on one line; scope and reset share the full
     line under them, and a long scope wraps instead of being cut. The label
     column is wide enough for `premium` and `weekly`. */
  .quota-row {
    display: grid;
    grid-template-columns: 4.25rem minmax(0, 1fr) 2.5rem;
    grid-template-areas:
      "label bar pct"
      "meta meta meta";
    column-gap: 0.5rem;
    align-items: center;
    margin-top: 0.375rem;
    padding-left: 15px;
  }

  .q-label {
    grid-area: label;
  }

  .q-bar {
    grid-area: bar;
  }

  .q-pct {
    grid-area: pct;
  }

  .q-meta {
    grid-area: meta;
    display: flex;
    flex-wrap: wrap;
    column-gap: 0.625rem;
    min-width: 0;
  }

  .q-scope {
    min-width: 0;
    overflow-wrap: anywhere;
  }

  /* Wide: one table line per window, like the monitor. */
  @container (min-width: 34rem) {
    .quota-row {
      grid-template-columns: 4.25rem 7rem minmax(0, 14rem) 2.5rem minmax(0, 1fr);
      grid-template-areas: "label scope bar pct reset";
      margin-top: 0.25rem;
    }

    .q-meta {
      display: contents;
    }

    .q-scope {
      grid-area: scope;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .q-reset {
      grid-area: reset;
      padding-left: 0.5rem;
    }
  }
</style>
