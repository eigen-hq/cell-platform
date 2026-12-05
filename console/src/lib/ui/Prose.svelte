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
  {#each parts as x, i (i)}{#if x.t === "text"}{x.v}{:else if x.t === "bold"}<strong>{@render line(x.parts)}</strong>{:else if x.t === "code"}<code class="mono">{x.v}</code>{:else if x.t === "app"}<a class="ent" href={itemPath("/apps", x.name)}><Logo app={apps?.get(x.name) ?? { name: x.name }} title={x.v} size={15} />{x.v}</a>{:else if x.t === "change"}<a class="ent mono" href={itemPath("/changes", x.name)}>{x.v}</a>{:else if x.t === "step" && onstep && x.n >= 1 && x.n <= steps}{@const n = x.n}<button type="button" class="step mono" onclick={() => onstep(n)}>{x.v}</button>{:else}{x.v}{/if}{/each}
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
  /* A name the console can open: a quiet chip on the text's baseline,
     an app with its logo in front. */
  .ent {
    display: inline;
    white-space: nowrap;
    padding: 0.1em 0.4em 0.1em 0.2em;
    border-radius: 0.45em;
    background: var(--color-tile);
    box-shadow: inset 0 0 0 1px var(--color-line);
    color: var(--color-ink);
    text-decoration: none;
    transition: background-color 0.16s ease, box-shadow 0.16s ease;
  }
  .ent.mono {
    padding: 0.08em 0.4em 0.12em;
    font-size: 0.86em;
  }
  .ent:hover {
    background: var(--color-hover);
    box-shadow: inset 0 0 0 1px var(--color-line-strong);
  }
  /* The logo grows with the text it sits in: the summary is larger than a
     finding. Its size prop sets --s inline, so this has to win over it. */
  .ent :global(.logo) {
    --s: 1em !important;
    display: inline-flex;
    vertical-align: 0.09em;
    margin-right: 0.3em;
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
