<script lang="ts">
  // The apps of the cell: what is installed, its state, where it runs and
  // its last backup; /apps/<name> opens one app's page. New apps come from
  // the catalog or as a deploy of anything else (E-186); deploys under way
  // show above the apps until they end.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { deployState, ended, given, madeBy, type Deploy } from "../lib/deploy";
  import { appState, isUp } from "../lib/home";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { plural } from "../lib/text";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import AppPage from "./AppPage.svelte";
  import DeployForm from "./DeployForm.svelte";

  type App = components["schemas"]["App"];
  type Entry = components["schemas"]["CatalogEntry"];
  type Change = components["schemas"]["ChangeRequest"];
  type Node = components["schemas"]["Node"];

  let { open, admin, onnavigate }: { open?: string; admin: boolean; onnavigate: (href: string) => void } = $props();
  let apps = $state<App[] | null>(null);
  let nodes = $state<Node[]>([]);
  let catalog = $state<Entry[]>([]);
  let changes = $state<Change[]>([]);
  let deploys = $state<Deploy[]>([]);
  let failed = $state("");
  let adding = $state(false);

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(
        Promise.all([
          api.GET("/v0/apps"),
          api.GET("/v0/nodes"),
          // The catalog and the installs under way only feed "Add an app": admins only (E-63).
          admin ? api.GET("/v0/catalog") : null,
          admin ? api.GET("/v0/changes") : null,
          admin ? api.GET("/v0/deploys") : null,
        ]),
      );
      if (answer === STALE) return;
      const [a, n, c, ch, de] = answer;
      apps = must(a).sort((x, y) => (x.title || x.name).localeCompare(y.title || y.name));
      nodes = must(n);
      catalog = c ? must(c) : [];
      changes = ch ? must(ch) : [];
      deploys = de ? must(de).sort((x, y) => y.createdAt.localeCompare(x.createdAt)) : [];
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }

  const host = (url?: string) => (url ? url.replace(/^https?:\/\//, "").replace(/\/$/, "") : "");
  // The machines with a pod of the app: the API knows it per machine.
  const where = (name: string) => nodes.filter((n) => n.apps.includes(name)).map((n) => n.name).sort();
  const tone = (a: App) => tagTone(appState(a).tone);

  let current = $derived(apps?.find((a) => a.name === open));
  let up = $derived(apps?.filter(isUp).length ?? 0);
  // Deploys under way, and the ones that failed in the last day (their
  // last event is the failure).
  let arriving = $derived(deploys.filter((d) => !ended(d) || (d.stage === "Failed" && Date.now() - Date.parse(d.history?.at(-1)?.at ?? d.createdAt) < 86400000)));
  // Ended deploys whose app is not here (cancelled, failed, removed since):
  // "Add an app" lists them to run again.
  let uids = $derived(new Set(apps?.map((a) => a.uid)));
  let earlier = $derived(deploys.filter((d) => ended(d) && !arriving.includes(d) && !uids.has(d.appUID || d.start?.appUID || "")));
  // Installs not done yet, by app name: what the row says instead of Install.
  let underway = $derived(
    new Map(
      changes
        .filter((c) => c.action === "install" && ["", "Pending", "WaitingForApproval", "Running"].includes(c.phase))
        .map((c) => [c.app, c.phase === "WaitingForApproval" ? "Ready to install" : "Installing"]),
    ),
  );

  // Live events reload at once (a burst counts once); the poll covers a
  // stream that is away, quickly while an app or an install moves.
  const moving = $derived(underway.size > 0 || arriving.some((d) => !ended(d)) || (apps?.some((a) => a.phase !== "Ready" && a.phase !== "NeedsAttention") ?? false));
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

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

{#if open}
  {#if current}
    {#key current.name}
      <AppPage app={current} {admin} machines={where(current.name)} {nodes} offered={catalog.find((e) => e.name === current?.name)?.version ?? ""} source={madeBy(deploys, current.uid)} {onnavigate} onchange={load} />
    {/key}
  {:else if apps}
    <nav class="crumb" aria-label="Breadcrumb"><a href="/apps">Apps</a><span aria-hidden="true">/</span><span>{open}</span></nav>
    <p class="empty plain">There is no app named {open} in this cell. It may have just been removed. <a class="go" href="/apps">All apps<Icon name="right" size={13} stroke={2} /></a></p>
  {:else if !failed}
    <p class="empty plain">Reading the apps</p>
  {/if}
{:else}
  <header class="page-head">
    <div>
      <h1>Apps</h1>
      <p>
        {#if apps}
          {apps.length ? `${plural(apps.length, "app")}, ${up} of them ${up === 1 ? "answers" : "answer"}.` : "Nothing installed yet."}
          Each one runs from its manifest and changes only through a recorded change.
        {:else}
          Everything that runs in your cell.
        {/if}
      </p>
    </div>
    {#if admin}
      <div class="acts">
        <Button kind="outline" size="lg" href="/catalog">Catalog</Button>
        <Button size="lg" onclick={() => (adding = true)}><Icon name="plus" size={15} stroke={2} />Add an app</Button>
      </div>
    {/if}
  </header>

  {#snippet deployRow(d: Deploy)}
    {@const s = deployState(d)}
    <a class="arrive row" href={itemPath("/deploys", d.name)}>
      <span class="who">
        <strong>{d.start?.name ?? d.proposedName ?? d.name}</strong>
        <small class="mono">{given(d)}</small>
      </span>
      <span class="state {tagTone(s.tone)}"><span class="dot" aria-hidden="true"></span>{s.label}</span>
      <span class="meta">{d.question || d.summary}</span>
      <span class="meta">{ago(d.createdAt)}</span>
      <Icon name="right" size={14} stroke={2} />
    </a>
  {/snippet}

  {#if arriving.length}
    <section class="sec" aria-labelledby="h-arriving">
      <div class="sec-head">
        <h2 id="h-arriving">Arriving</h2>
        <span>{plural(arriving.length, "deploy")}</span>
      </div>
      <ul class="list" aria-label="Deploys under way">
        {#each arriving as d (d.name)}
          <li>{@render deployRow(d)}</li>
        {/each}
      </ul>
    </section>
  {/if}

  {#if apps}
    <section class="sec" aria-labelledby="h-installed">
      <div class="sec-head">
        <h2 id="h-installed">Installed</h2>
        <span>{plural(apps.length, "app")} on {plural(nodes.length, "machine")}</span>
      </div>
      {#if apps.length}
        <ul class="list" aria-label="Installed apps">
          {#each apps as a (a.name)}
            {@const s = appState(a)}
            {@const on = where(a.name)}
            <li>
              <a class="app row" href={itemPath("/apps", a.name)}>
                <Logo app={a} title={a.title || a.name} size={36} />
                <span class="who">
                  <strong>{a.title || a.name}</strong>
                  <small class="mono">{a.name} {a.runningVersion || a.version}{a.owner ? `, ${a.owner}'s own` : ""}</small>
                </span>
                <span class="state {tone(a)}"><span class="dot" class:pulse-ok={tone(a) === "ok"} aria-hidden="true"></span>{s.label}</span>
                <span class="meta"><Icon name="server" size={13} stroke={2} />{on.length ? on.join(", ") : "no machine yet"}</span>
                <span class="meta"><Icon name="backups" size={13} stroke={2} />{a.lastBackup ? `backed up ${ago(a.lastBackup.at)}` : "no backup yet"}</span>
                <span class="meta addr mono">{host(a.url)}</span>
                <Icon name="right" size={14} stroke={2} />
              </a>
            </li>
          {/each}
        </ul>
      {:else}
        <p class="empty plain">Nothing installed yet.{admin ? " Add a first app from the catalog, a link or its files." : ""}</p>
      {/if}
    </section>
  {:else if !failed}
    <p class="empty plain">Reading the apps</p>
  {/if}

  <!-- Adding an app is a write: viewers see what runs, not the catalog (E-63). -->
  {#if admin && adding}
    <Drawer title="Add an app" subtitle="An app from the catalog installs right away. For one from a link or its files, the platform prepares it and you install it with one look." onclose={() => (adding = false)}>
      <section class="part" aria-labelledby="h-catalog">
        <h3 id="h-catalog">From the catalog</h3>
        {#if catalog.length}
          <a class="teaser row" href="/catalog">
            <span class="marks" aria-hidden="true">
              {#each catalog.slice(0, 5) as e (e.name)}<Logo app={{ name: e.name }} title={e.title} size={30} />{/each}
            </span>
            <span class="who">
              <strong>Browse {plural(catalog.length, "app")}</strong>
              <small>Picked and tested by us, each installs with one click</small>
            </span>
            <Icon name="right" size={14} stroke={2} />
          </a>
        {:else}
          <p class="empty plain">The catalog has no apps yet. Add one from anything else below.</p>
        {/if}
      </section>
      <section class="part" aria-labelledby="h-deploy">
        <h3 id="h-deploy">From anything else</h3>
        <p class="hint">A repository, an image, an archive of its files, a Compose file or a manifest.</p>
        <DeployForm {onnavigate} />
      </section>
      {#if earlier.length}
        <section class="part" aria-labelledby="h-earlier">
          <h3 id="h-earlier">Earlier deploys</h3>
          <p class="hint">Cancelled, failed or removed since: open one to run it again.</p>
          <ul class="list">
            {#each earlier as d (d.name)}
              <li>{@render deployRow(d)}</li>
            {/each}
          </ul>
        </section>
      {/if}
    </Drawer>
  {/if}
{/if}

<style>
  .crumb {
    display: flex;
    gap: 8px;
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
  .empty .go {
    margin-left: 8px;
  }
  .app {
    display: grid;
    grid-template-columns: auto minmax(160px, 1.4fr) 150px minmax(110px, 1fr) minmax(150px, 1fr) minmax(0, 1fr) auto;
    align-items: center;
    gap: 16px;
    padding: 14px 20px;
    color: var(--color-muted);
  }
  .who {
    min-width: 0;
  }
  .who strong,
  .who small {
    display: block;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .who strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .who small {
    font-size: 12px;
    color: var(--color-muted);
  }
  .state {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    color: var(--color-text);
  }
  .state .dot {
    flex: none;
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--color-muted);
  }
  .state.ok .dot {
    background: var(--color-ok);
  }
  .state.warn {
    color: var(--color-warn-ink);
  }
  .state.warn .dot {
    background: var(--color-warn);
  }
  .meta {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    font-size: 12.5px;
    color: var(--color-text);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .arrive {
    display: grid;
    grid-template-columns: minmax(160px, 1.2fr) 170px minmax(0, 1.6fr) auto auto;
    align-items: center;
    gap: 16px;
    padding: 14px 20px;
    color: var(--color-muted);
  }
  .addr {
    display: block;
    color: var(--color-muted);
    font-size: 12px;
  }
  .part h3 {
    margin: 0 0 10px;
    font-size: 15px;
    font-weight: 500;
  }
  .hint {
    margin: -4px 0 14px;
    font-size: 13px;
    color: var(--color-text);
  }
  .acts {
    display: flex;
    gap: 10px;
  }
  .teaser {
    display: flex;
    align-items: center;
    gap: 16px;
    padding: 14px 16px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    color: var(--color-muted);
  }
  .teaser .who {
    flex: 1;
  }
  .marks {
    display: flex;
  }
  .marks > :global(* + *) {
    margin-left: -8px;
  }
  @media (max-width: 860px) {
    .app {
      grid-template-columns: auto minmax(0, 1fr) auto;
      gap: 6px 14px;
    }
    .app > :global(svg) {
      display: none;
    }
    .app .meta {
      grid-column: 2 / -1;
    }
    .app .addr {
      display: none;
    }
    .arrive {
      grid-template-columns: minmax(0, 1fr) auto;
      gap: 6px 14px;
    }
    .arrive .meta {
      grid-column: 1 / -1;
    }
    .arrive > :global(svg) {
      display: none;
    }
  }
</style>
