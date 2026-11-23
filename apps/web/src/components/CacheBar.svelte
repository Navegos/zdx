<script lang="ts">
  /** A prompt split into cache read, cache write, and uncached tokens. When the
   *  route reports no cache data, the whole prompt is hatched: its split is unknown. */
  interface Props {
    uncached: number;
    read: number;
    write: number;
    /** False when the split is unknown (`data === "not_reported"`). */
    known: boolean;
    /** Total for an unknown split; ignored when `known`. */
    total?: number;
    label?: string;
  }

  let { uncached, read, write, known, total = 0, label }: Props = $props();

  let sum = $derived(known ? uncached + read + write : total);
  function share(value: number): string {
    return `${sum > 0 ? (value / sum) * 100 : 0}%`;
  }
</script>

<span class="cache-bar" role="img" aria-label={label}>
  {#if !known}
    <i class="unknown" style="width:100%"></i>
  {:else if sum > 0}
    <i class="read" style={`width:${share(read)}`}></i>
    <i class="write" style={`width:${share(write)}`}></i>
    <i class="uncached" style={`width:${share(uncached)}`}></i>
  {/if}
</span>

<style>
  .cache-bar {
    display: flex;
    overflow: hidden;
    width: 100%;
    height: 0.5rem;
    border-radius: 999px;
    background: var(--color-muted);
  }

  i { display: block; height: 100%; }
  .read { background: var(--color-cache-read); }
  .write { background: var(--color-cache-write); }
  .uncached { background: var(--color-cache-uncached); }
  .unknown {
    background: repeating-linear-gradient(
      135deg,
      var(--color-cache-uncached) 0 3px,
      transparent 3px 6px
    );
  }
</style>
