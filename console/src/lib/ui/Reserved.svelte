<script lang="ts">
  // What an app may use and what the cell holds for it, next to the use (E-353).
  import { cores, mb } from "../container";
  import type { Usage } from "../usage";

  let { usage, memory, cpu }: { usage: Usage; memory?: number; cpu?: number } = $props();
</script>

<p class="reserved">
  {#if memory === undefined}
    Memory: no data yet.
  {:else if usage.memoryLimit}
    Memory: uses {mb(memory)} of its {mb(usage.memoryLimit)} limit{#if usage.memoryRequest}, {mb(usage.memoryRequest)} reserved{/if}. Above the limit a container is restarted.
  {:else}
    Memory: uses {mb(memory)}, no limit: it may use what the machine has{#if usage.memoryRequest}; {mb(usage.memoryRequest)} reserved{/if}.
  {/if}
  {#if cpu !== undefined}
    Processor: uses {cores(cpu)} cores{#if usage.cpuLimit} of its {cores(usage.cpuLimit)} limit{:else}, no limit{/if}{#if usage.cpuRequest}, {cores(usage.cpuRequest)} reserved{/if}.
  {/if}
</p>

<style>
  .reserved {
    margin: 8px 0 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
</style>
