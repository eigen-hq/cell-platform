<script lang="ts">
  // What memory each machine has for copies of a model the cell runs
  // (E-281): a bar of what its pods ask for against what it offers, what is
  // free, and with a size how many copies of it fit there now.
  import type { components } from "../api/schema";
  import { bytes } from "../change";
  import Tag from "./Tag.svelte";
  let { room, asked }: { room: components["schemas"]["ModelRoom"]; asked?: number } = $props();
  const pct = (m: { memory: number; free: number }) => (m.memory ? Math.min(100, Math.max(0, ((m.memory - m.free) / m.memory) * 100)) : 0);
</script>

<ul class="room">
  {#each room.machines as m (m.name)}
    <li class:closed={!m.open}>
      <span class="name mono">{m.name}</span>
      <span class="track" aria-hidden="true"><span style:width="{pct(m)}%"></span></span>
      <span class="free mono">{bytes(m.free)} free of {bytes(m.memory)}</span>
      {#if !m.open}
        <Tag>takes no new copies</Tag>
      {:else if m.copies !== undefined}
        <Tag tone={m.copies ? "ok" : "warn"}>{m.copies ? `fits ${m.copies === 1 ? "1 copy" : `${m.copies} copies`}` : "no room"}</Tag>
      {/if}
    </li>
  {:else}
    <li class="empty">The machines' memory shows once the operator has read it.</li>
  {/each}
</ul>
{#if asked !== undefined && room.copies !== undefined && room.machines.length}
  <p class="sum" class:short={room.copies < asked}>
    {room.copies === 0
      ? "No machine has room for a copy now: every copy waits until one has."
      : room.copies < asked
        ? `${room.copies} of ${asked} copies fit now; the others wait until a machine has room.`
        : `${asked === 1 ? "The copy fits" : `All ${asked} copies fit`} now.`}
  </p>
{/if}

<style>
  .room {
    list-style: none;
    margin: 0;
    padding: 0;
    display: grid;
    gap: 8px;
  }
  li {
    display: grid;
    grid-template-columns: minmax(80px, 140px) minmax(80px, 1fr) auto auto;
    align-items: center;
    gap: 10px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  li.empty {
    display: block;
    color: var(--color-muted);
  }
  .closed .name,
  .closed .free {
    color: var(--color-muted);
  }
  .name {
    color: var(--color-ink);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .free {
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .track {
    height: 5px;
    border-radius: 3px;
    background: var(--color-track);
    overflow: hidden;
  }
  .track span {
    display: block;
    height: 100%;
    border-radius: inherit;
    background: var(--color-stack);
  }
  .sum {
    margin: 10px 0 0;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .sum.short {
    color: var(--color-warn-text);
  }
  @media (max-width: 560px) {
    li {
      grid-template-columns: 1fr auto;
    }
    .track {
      grid-column: 1 / -1;
      order: 3;
    }
  }
</style>
