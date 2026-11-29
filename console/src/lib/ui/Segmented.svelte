<script lang="ts" generics="K extends string">
  // One of a few choices side by side, such as a span or a depth. Without
  // onpick the value binds; with it, the page hears a person's pick and
  // sets the value itself.
  let {
    value = $bindable(),
    options,
    label,
    onpick,
  }: { value: K; options: readonly (readonly [K, string, string?])[]; label: string; onpick?: (v: K) => void } = $props();
</script>

<div class="seg" role="group" aria-label={label}>
  {#each options as [key, text, name] (key)}
    <button
      type="button"
      aria-pressed={value === key}
      aria-label={name}
      onclick={() => (onpick ? onpick(key) : (value = key))}>{text}</button
    >
  {/each}
</div>

<style>
  .seg {
    display: inline-flex;
    gap: 2px;
    padding: 3px;
    border-radius: var(--radius-control);
    background: var(--color-tile);
  }
  button {
    height: 26px;
    padding: 0 10px;
    border: 0;
    border-radius: calc(var(--radius-control) - 2px);
    background: none;
    color: var(--color-text);
    font-size: 12.5px;
    font-variant-numeric: tabular-nums;
  }
  button:hover {
    color: var(--color-ink);
  }
  [aria-pressed="true"] {
    background: var(--color-surface);
    color: var(--color-ink);
    box-shadow: var(--shadow-tab);
  }
</style>
