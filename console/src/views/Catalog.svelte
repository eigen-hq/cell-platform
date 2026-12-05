<script lang="ts">
  // The catalog: apps we picked and tested once, for a person who does not
  // know them. Each tile says in plain words what the app is for and what
  // the cell gives it; one click installs it (an admin's own install is
  // approved at once, E-49, E-221). Nothing runs until someone installs it.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { plural } from "../lib/text";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import type { IconName } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";

  type Entry = components["schemas"]["CatalogEntry"];
  type App = components["schemas"]["App"];
  type Change = components["schemas"]["ChangeRequest"];

  let { cell }: { cell: string } = $props();
  let catalog = $state<Entry[] | null>(null);
  let apps = $state<App[]>([]);
  let changes = $state<Change[]>([]);
  let failed = $state("");
  let q = $state("");
  let category = $state("");
  // An install on its way (the request) or refused (why), by catalog name.
  let asked = $state<Record<string, { text: string; bad?: boolean }>>({});

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(Promise.all([api.GET("/v0/catalog"), api.GET("/v0/apps"), api.GET("/v0/changes")]));
      if (answer === STALE) return;
      const [c, a, ch] = answer;
      catalog = must(c).sort((x, y) => x.title.localeCompare(y.title));
      apps = must(a);
      changes = must(ch);
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }

  async function install(e: Entry) {
    asked[e.name] = { text: "Asking" };
    try {
      const ch = must(await api.POST("/v0/apps", { body: { catalog: e.name, reason: "installed from the catalog" } }));
      asked[e.name] = { text: "Installing" };
      // An install has no app yet: its revision is "" (E-247).
      must(await api.POST("/v0/changes/{name}/approve", { params: { path: { name: ch.name } }, body: { revision: "" } }));
      await load();
      delete asked[e.name];
    } catch (err) {
      asked[e.name] = { text: err instanceof Error ? err.message : String(err), bad: true };
    }
  }

  // Installs not done yet, by app name.
  let underway = $derived(
    new Map(
      changes
        .filter((c) => c.action === "install" && ["", "Pending", "WaitingForApproval", "Running"].includes(c.phase))
        .map((c) => [c.app, c.phase === "WaitingForApproval" ? "Waits for approval" : "Installing"]),
    ),
  );
  let installed = $derived(new Map(apps.map((a) => [a.name, a])));
  let categories = $derived([...new Set((catalog ?? []).map((e) => e.category))].sort());
  let words = $derived(q.trim().toLowerCase().split(/\s+/).filter(Boolean));
  let shown = $derived(
    (catalog ?? []).filter(
      (e) => (!category || e.category === category) && words.every((w) => `${e.title} ${e.name} ${e.subdomain} ${e.description} ${e.category}`.toLowerCase().includes(w)),
    ),
  );
  const count = (c: string) => (catalog ?? []).filter((e) => !c || e.category === c).length;

  // What the cell gives the app, in words a person who never ran a server reads.
  function gets(e: Entry): [IconName, string][] {
    const out: [IconName, string][] = [];
    out.push(e.auth === "oidc" ? ["user", "Sign-in with your cell account"] : e.auth === "proxy" ? ["lock", "Behind your cell's sign-in"] : ["globe", "Open to anyone with the link"]);
    if (e.database) out.push(["database", "A database of its own"]);
    if (e.storage) out.push(["disk", `${size(e.storage)} for its files`]);
    if (e.bucket) out.push(["box", "Room for uploads that grows with use"]);
    if (e.downloads.length) out.push(["mobile", `${e.downloads.length > 1 ? "Apps" : "An app"} for ${devices(e.downloads)}`]);
    if (e.database || e.storage || e.bucket || e.source === "helm") out.push(["backups", "Backed up every night"]);
    return out;
  }
  const devices = (ds: Entry["downloads"]) => {
    const names = [...new Set(ds.map((d) => ({ desktop: "computers", ios: "iPhone", android: "Android" })[d.platform]))];
    return names.length > 1 ? `${names.slice(0, -1).join(", ")} and ${names.at(-1)}` : names[0];
  };
  const size = (q: string) => q.replace(/^(\d+)Gi$/, "$1 GB").replace(/^(\d+)Mi$/, "$1 MB");

  const moving = $derived(underway.size > 0 || apps.some((a) => a.phase === "Installing"));
  $effect(() => {
    load();
    const t = setInterval(load, moving ? 5000 : 15000);
    return () => clearInterval(t);
  });
  $effect(() => {
    let soon: ReturnType<typeof setTimeout> | undefined;
    const stop = follow(
      (signal) => api.GET("/v0/events", { parseAs: "stream", signal }),
      () => {
        clearTimeout(soon);
        soon = setTimeout(load, 300);
      },
      () => {},
    );
    return () => {
      clearTimeout(soon);
      stop();
    };
  });
</script>

<nav class="crumb" aria-label="Breadcrumb"><a href="/apps">Apps</a><span aria-hidden="true">/</span><span>Catalog</span></nav>
<header class="page-head">
  <div>
    <h1>Catalog</h1>
    <p>
      {catalog ? `${plural(catalog.length, "app")} we picked and tested.` : "Apps we picked and tested."}
      One click installs one with its own address, sign-in and backups. Nothing runs until you install it.
    </p>
  </div>
</header>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

{#if catalog}
  <div class="bar">
    <label class="search">
      <Icon name="search" size={16} />
      <input type="search" bind:value={q} placeholder="What do you need? e.g. files, wiki, tasks" aria-label="Search the catalog" />
    </label>
    {#if categories.length > 1}
      <Segmented
        label="Category"
        bind:value={category}
        options={[["", `All ${count("")}`], ...categories.map((c) => [c, `${c} ${count(c)}`] as const)]}
      />
    {/if}
  </div>

  {#if shown.length}
    <ul class="grid" aria-label="Apps in the catalog">
      {#each shown as e (e.name)}
        {@const a = installed.get(e.name)}
        <li class="tile">
          <div class="top">
            <Logo app={{ name: e.name }} title={e.title} size={48} />
            <span class="name">
              <strong>{e.title}</strong>
              <small>{e.category}</small>
            </span>
            <span class="act">
              {#if a && a.phase !== "Installing"}
                <Button kind="plain" size="sm" href="/apps/{encodeURIComponent(a.name)}">Installed<Icon name="right" size={13} stroke={2} /></Button>
              {:else if underway.has(e.name) || a}
                <small class="busy">{underway.get(e.name) ?? "Installing"}</small>
              {:else if asked[e.name] && !asked[e.name]!.bad}
                <small class="busy">{asked[e.name]!.text}</small>
              {:else}
                <Button kind="outline" size="sm" onclick={() => install(e)}>{asked[e.name] ? "Try again" : "Install"}</Button>
              {/if}
            </span>
          </div>
          <p class="what">{e.description}</p>
          <ul class="gets" aria-label="What {e.title} gets">
            {#each gets(e) as [icon, text] (text)}
              <li><Icon name={icon} size={14} stroke={1.8} />{text}</li>
            {/each}
          </ul>
          <div class="foot">
            <p class="at mono">{a?.url?.replace(/^https?:\/\//, "") ?? `${e.subdomain}.${cell}`}</p>
            {#if asked[e.name]?.bad}<p class="fail" role="alert">{asked[e.name]!.text}</p>{/if}
          </div>
        </li>
      {/each}
    </ul>
  {:else if catalog.length}
    <p class="empty plain">
      No app in the catalog matches. Anything else installs from a link or its files:
      <a class="go" href="/apps">Add an app<Icon name="right" size={13} stroke={2} /></a>
    </p>
  {:else}
    <p class="empty plain">The catalog has no apps yet.</p>
  {/if}
{:else if !failed}
  <p class="empty plain">Reading the catalog</p>
{/if}

<style>
  .crumb {
    display: flex;
    gap: 8px;
    margin-bottom: 18px;
    font-size: 13px;
    color: var(--color-muted);
  }
  .crumb a:hover {
    color: var(--color-ink);
  }
  .crumb span:last-child {
    color: var(--color-ink);
  }
  .empty.plain {
    padding: 0;
    margin-top: 24px;
  }
  .go {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    margin-left: 6px;
    color: var(--color-ink);
  }
  .bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px 16px;
    margin: 36px 0 20px;
  }
  .search {
    flex: 1 1 320px;
    display: flex;
    align-items: center;
    gap: 10px;
    height: 44px;
    padding: 0 14px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-control);
    background: var(--color-surface);
    color: var(--color-muted);
  }
  .search:focus-within {
    outline: 2px solid var(--color-agent);
    outline-offset: -1px;
  }
  .search input {
    flex: 1;
    min-width: 0;
    border: 0;
    outline: 0;
    background: none;
    color: var(--color-ink);
    font-size: 15px;
  }
  /* One surface, the tiles split by hairlines; the outer ones are clipped
     by the edge. */
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
    margin: 0;
    padding: 0;
    list-style: none;
    overflow: hidden;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
  }
  /* Each tile spans four rows of the grid (head, text, what it gets, foot),
     so these line up across the tiles of a row. */
  .tile {
    display: grid;
    grid-row: span 4;
    grid-template-rows: subgrid;
    row-gap: 14px;
    padding: 22px 22px 20px;
    box-shadow:
      1px 0 0 var(--color-hairline),
      0 1px 0 var(--color-hairline);
    transition: background-color 0.16s ease;
  }
  .tile:hover {
    background: var(--color-surface);
  }
  .top {
    display: flex;
    align-items: center;
    gap: 14px;
  }
  .name {
    flex: 1;
    min-width: 0;
  }
  .name strong,
  .name small {
    display: block;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .name strong {
    font-size: 16px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .name small {
    margin-top: 2px;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .what {
    margin: 0;
    font-size: 14px;
    line-height: 1.5;
    color: var(--color-text);
    text-wrap: pretty;
  }
  .gets {
    display: grid;
    align-content: start;
    gap: 7px;
    margin: 0;
    padding: 14px 0 0;
    list-style: none;
    border-top: 1px solid var(--color-hairline);
  }
  .gets li {
    display: flex;
    align-items: center;
    gap: 9px;
    font-size: 13px;
    color: var(--color-text);
  }
  .gets :global(svg) {
    color: var(--color-muted);
  }
  .foot {
    display: grid;
    gap: 8px;
  }
  .at {
    margin: 0;
    font-size: 12px;
    color: var(--color-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .busy {
    font-size: 12.5px;
    color: var(--color-text);
  }
  .foot .fail {
    margin: 0;
  }
</style>
