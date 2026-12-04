<script lang="ts">
  // An agent's prose with its marks and links (see prose.ts): no HTML.
  import { prose, type Inline, type Known } from "../prose";
  import { itemPath } from "../route";
  import Logo from "./Logo.svelte";

  let {
    text,
    known = [],
    apps,
    onstep,
    steps = 0,
    inline = false,
  }: { text: string; known?: Known[]; apps?: Map<string, { name: string; spec?: unknown }>; onstep?: (n: number) => void; steps?: number; inline?: boolean } = $props();
  const blocks = $derived(prose(text, known));
</script>

{#snippet line(parts: Inline[])}
  <!-- one line on purpose: whitespace between the tags would show in the text -->
  {#each parts as x, i (i)}{#if x.t === "text"}{x.v}{:else if x.t === "bold"}<strong>{@render line(x.parts)}</strong>{:else if x.t === "code"}<code class="mono">{x.v}</code>{:else if x.t === "app"}<a class="ent" href={itemPath("/apps", x.name)}><Logo app={apps?.get(x.name) ?? { name: x.name }} title={x.v} size={16} />{x.v}</a>{:else if x.t === "change"}<a class="ent mono" href={itemPath("/changes", x.name)}>{x.v}</a>{:else if x.t === "step" && onstep && x.n >= 1 && x.n <= steps}{@const n = x.n}<button type="button" class="step mono" onclick={() => onstep(n)}>{x.v}</button>{:else}{x.v}{/if}{/each}
{/snippet}

{#if inline}
  <!-- one line: the blocks run on -->
  {#each blocks as b, i (i)}{#if b.t === "p"}{@render line(b.parts)}{:else}{#each b.items as it, j (j)}{@render line(it)}{" "}{/each}{/if}{" "}{/each}
{:else}
  <div class="prose">
    {#each blocks as b, i (i)}
      {#if b.t === "p"}
        <p>{@render line(b.parts)}</p>
      {:else if b.t === "ul"}
        <ul>{#each b.items as it, j (j)}<li>{@render line(it)}</li>{/each}</ul>
      {:else}
        <ol start={b.start}>{#each b.items as it, j (j)}<li>{@render line(it)}</li>{/each}</ol>
      {/if}
    {/each}
  </div>
{/if}

<style>
  .prose {
    display: flex;
    flex-direction: column;
    gap: 0.6em;
  }
  .prose p,
  .prose ul,
  .prose ol {
    margin: 0;
  }
  .prose p,
  .prose li {
    white-space: pre-line;
  }
  .prose ul,
  .prose ol {
    display: flex;
    flex-direction: column;
    gap: 0.3em;
    padding-left: 1.3em;
  }
  .prose li::marker {
    color: var(--color-muted);
  }
  strong {
    font-weight: 600;
    color: var(--color-ink);
  }
  code {
    padding: 0.05em 0.35em;
    border-radius: 5px;
    background: var(--color-tile);
    box-shadow: 0 0 0 1px var(--color-line);
    font-size: 0.86em;
    color: var(--color-ink);
    overflow-wrap: anywhere;
    white-space: pre-wrap;
  }
  .ent {
    display: inline-flex;
    align-items: center;
    gap: 0.3em;
    vertical-align: -0.12em;
    padding: 0 0.1em;
    border-radius: 6px;
    color: var(--color-ink);
    text-decoration: underline;
    text-decoration-color: var(--color-line-strong);
    text-underline-offset: 3px;
    transition: background-color 0.16s ease;
  }
  .ent.mono {
    padding: 0 0.3em;
    font-size: 0.86em;
  }
  .ent:hover {
    background: var(--color-hover);
    text-decoration-color: currentColor;
  }
  .ent :global(.logo) {
    flex: none;
  }
  .step {
    padding: 0 0.35em;
    border: 0;
    border-radius: 5px;
    background: var(--color-agent-wash);
    color: var(--color-agent-ink);
    font: inherit;
    font-size: 0.82em;
    cursor: pointer;
  }
  .step:hover {
    background: var(--color-hover);
  }
</style>
