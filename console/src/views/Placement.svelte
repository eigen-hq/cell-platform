<script lang="ts">
  // Where an app runs and why (E-350): the cell's sites as lanes, each
  // machine a tile; the app's machines filled, the ones its placement rules
  // out faded. An admin proposes a new placement as a change of the app.
  import type { components } from "../lib/api/schema";
  import { obj } from "../lib/change";
  import { machineName } from "../lib/text";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";

  type App = components["schemas"]["App"];
  type Node = components["schemas"]["Node"];
  type Placement = { site?: string; sensitive?: boolean };

  let {
    app,
    nodes,
    admin,
    asked,
    propose,
  }: { app: App; nodes: Node[]; admin: boolean; asked: boolean; propose: (p: Placement, reason: string) => Promise<void> } = $props();

  const spec = $derived(obj(app.spec));
  const placement = $derived(obj(spec.placement) as Placement);
  const archs = $derived((spec.architectures as string[] | undefined) ?? []);
  const title = $derived(app.title || app.name);
  // The same rule as cell.Allows.
  const allows = (p: Placement, m: Node) =>
    (archs.length === 0 || archs.includes(m.arch)) && (!p.site || p.site === m.site) && (!p.sensitive || !!m.trusted) && (!app.owner || !m.trusted);
  const sites = $derived([...new Set(nodes.map((m) => m.site ?? ""))].sort((a, b) => (a === "" ? 1 : b === "" ? -1 : a.localeCompare(b))));
  const runs = $derived(nodes.filter((m) => m.apps.includes(app.name)).map((m) => m.name));
  const data = $derived(app.data?.machines ?? []);
  // Copies on machines the placement rules out, which the cell moves.
  const astray = $derived(
    data.filter((d) => {
      const m = nodes.find((n) => n.name === d);
      return (placement.site && m?.site !== placement.site) || (placement.sensitive && !m?.trusted);
    }),
  );

  const why = $derived.by(() => {
    const parts: string[] = [];
    if (placement.site) parts.push(`stays in ${placement.site}: it runs and keeps its data only on machines there`);
    if (placement.sensitive) parts.push("holds sensitive data: only trusted machines, where personal apps never run");
    if (app.owner) parts.push("is a personal app: never on a trusted machine");
    if (archs.length === 1) parts.push(`its images run on ${archs[0]} machines only`);
    if (!parts.length) return `${title} may run on any machine with room. The cell picks one, joined machines before the server.`;
    return `${title} ${parts.join("; ")}.`;
  });

  // The draft an admin edits, and what it would do.
  let editing = $state(false);
  let site = $state("");
  let sensitive = $state(false);
  let error = $state("");
  let sending = $state(false);
  function edit() {
    site = placement.site ?? "";
    sensitive = !!placement.sensitive;
    error = "";
    editing = true;
  }
  const draft = $derived<Placement>({ site: site || undefined, sensitive });
  const fits = $derived(nodes.filter((m) => m.ready && allows(draft, m)));
  const moves = $derived(runs.filter((r) => { const m = nodes.find((n) => n.name === r); return m && !allows(draft, m); }));
  const same = $derived((placement.site ?? "") === site && !!placement.sensitive === sensitive);
  const effect = $derived.by(() => {
    if (same) return "";
    if (!fits.length) return "No ready machine fits this. Set a machine's site or trust on the Machines page first.";
    const to = fits.map((m) => machineName(m.name)).join(" or ");
    if (!moves.length) return `${title} stays where it is; from now on only ${to} may take it.`;
    const copy = app.data && app.data.volumes > 0 ? `, and its data (up to ${app.data.size.replace(/i$/, "B")}) is copied there` : "";
    return `${title} moves from ${moves.map(machineName).join(", ")} to ${to}${copy}. It is down for about a minute while it restarts.`;
  });
  async function send() {
    if (sending || same) return;
    sending = true;
    error = "";
    try {
      const words = [site ? `stays in ${site}` : "any site", sensitive ? "trusted machines only" : ""].filter(Boolean).join(", ");
      await propose({ site: site || undefined, sensitive: sensitive || undefined }, `where it runs: ${words} (console)`);
      editing = false;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      sending = false;
    }
  }
  const shown = $derived(editing ? draft : placement);
</script>

<section class="sec" aria-labelledby="h-where">
  <div class="sec-head">
    <h2 id="h-where">Where it runs</h2>
    <span>{runs.length ? `on ${runs.map(machineName).join(", ")}` : "on no machine right now"}</span>
  </div>
  <div class="where">
    <div class="lanes" role="list" aria-label="Sites and machines">
      {#each sites as s (s)}
        <div class="lane" role="listitem">
          <span class="site"><Icon name="globe" size={12} stroke={2} />{s || "No site"}</span>
          <div class="tiles">
            {#each nodes.filter((m) => (m.site ?? "") === s) as m (m.name)}
              {@const ok = allows(shown, m)}
              {@const here = runs.includes(m.name)}
              <span class="tile" class:here class:out={!ok} class:down={!m.ready} title={ok ? "may run here" : "ruled out by its placement"}>
                <span class="nm mono">{machineName(m.name)}</span>
                <span class="marks">
                  {#if m.trusted}<span class="mark" aria-label="trusted"><Icon name="shield" size={11} stroke={2.2} /></span>{/if}
                  {#if data.includes(m.name)}<span class="mark" aria-label="holds its data"><Icon name="database" size={11} stroke={2.2} /></span>{/if}
                </span>
              </span>
            {/each}
          </div>
        </div>
      {/each}
    </div>
    <p class="why">{why}</p>
    {#if data.length}
      <p class="data" class:warn={astray.length > 0}>
        <Icon name="database" size={12} stroke={2} />
        {#if astray.length}
          A copy of its data is still on {astray.map(machineName).join(", ")}, where it may no longer be: the cell moves it.
        {:else}
          Its data is on {data.map(machineName).join(" and ")}.
        {/if}
      </p>
    {/if}

    {#if admin && !app.copyOf}
      <div class="act">
        {#if asked}
          <span class="muted">A change of where it runs is on its way.</span>
        {:else if editing}
          <div class="form">
            <label>
              <span>Runs in</span>
              <select bind:value={site}>
                <option value="">Any site</option>
                {#each sites.filter(Boolean) as s (s)}<option value={s}>{s}</option>{/each}
              </select>
            </label>
            {#if !app.owner}
              <label class="check">
                <input type="checkbox" bind:checked={sensitive} />
                <span>Sensitive data: only on trusted machines, never beside personal apps</span>
              </label>
            {/if}
          </div>
          {#if effect}<p class="effect" class:bad={!fits.length}>{effect}</p>{/if}
          {#if error}<p class="effect bad" role="alert">{error}</p>{/if}
          <span class="sure">
            <Button size="sm" onclick={send} disabled={same || !fits.length || sending}>Ask to move it</Button>
            <Button kind="plain" size="sm" onclick={() => (editing = false)}>Cancel</Button>
          </span>
        {:else}
          <button class="go" onclick={edit}>Change where it runs<Icon name="arrow" size={13} stroke={2.2} /></button>
        {/if}
      </div>
    {/if}
  </div>
</section>

<style>
  .where {
    display: grid;
    gap: 14px;
    padding: 18px;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
  }
  .lanes {
    display: flex;
    flex-wrap: wrap;
    gap: 10px;
  }
  .lane {
    flex: 1 1 180px;
    display: grid;
    gap: 8px;
    align-content: start;
    padding: 10px 12px 12px;
    border-radius: var(--radius-box);
    background-color: var(--color-surface-2);
    background-image: radial-gradient(var(--color-line) 1px, transparent 1.3px);
    background-size: 12px 12px;
  }
  .site {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .tiles {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  .tile {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 7px 10px;
    border-radius: var(--radius-control);
    border: 1.5px solid var(--color-line-strong);
    background: var(--color-surface);
    color: var(--color-ink);
    font-size: 12.5px;
  }
  .tile.here {
    border-color: var(--color-ink);
    background: var(--color-ink);
    color: var(--color-surface);
  }
  .tile.out {
    border-style: dashed;
    color: var(--color-muted);
    background: transparent;
  }
  /* It runs here now, and the new placement moves it away. */
  .tile.here.out {
    border-color: var(--color-ink);
    color: var(--color-ink);
  }
  .tile.down .nm {
    text-decoration: line-through;
  }
  .marks {
    display: inline-flex;
    gap: 4px;
  }
  .mark {
    display: inline-flex;
  }
  .why,
  .data {
    margin: 0;
    font-size: 13.5px;
    color: var(--color-text);
  }
  .data {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .data.warn {
    color: var(--color-warn-text);
  }
  .act {
    display: grid;
    gap: 10px;
    justify-items: start;
  }
  .form {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px 18px;
    font-size: 13px;
  }
  .form label {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--color-text);
  }
  select {
    font: inherit;
    padding: 5px 8px;
    border-radius: var(--radius-control);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    color: var(--color-ink);
  }
  .effect {
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .effect.bad {
    color: var(--color-warn-text);
  }
  .sure {
    display: inline-flex;
    gap: 6px;
  }
  .muted {
    color: var(--color-muted);
    font-size: 13px;
  }
  .go {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 0;
    border: 0;
    background: none;
    color: var(--color-ink);
    font: inherit;
    font-size: 13px;
    cursor: pointer;
  }
  .go:hover {
    text-decoration: underline;
  }
</style>
