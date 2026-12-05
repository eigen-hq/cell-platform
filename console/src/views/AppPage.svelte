<script lang="ts">
  // One app on its own page: its state, address, version and who can open
  // it; what waits for a decision and what changed; its backups; for admins
  // the ask box, the actions and what runs inside (containers with their
  // live logs, events). Every action that changes the app is a change request.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { deciders, ended, headline, obj, open, withChange, type Change } from "../lib/change";
  import { again, given, made, type Deploy } from "../lib/deploy";
  import { appState, isDown, isUp } from "../lib/home";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { audience, authMode, tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { cores, mb, type Container, type Pod } from "../lib/container";
  import { askedPorts, portRows, portsChange, portsIn, proto, same, type Port, type PortRow, type Proto } from "../lib/ports";
  import { plural } from "../lib/text";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import ContainerCard from "../lib/ui/ContainerCard.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import EventList from "../lib/ui/EventList.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Spans from "../lib/ui/Spans.svelte";
  import Tile from "../lib/ui/Tile.svelte";
  import UsageChart from "../lib/ui/UsageChart.svelte";
  import Reserved from "../lib/ui/Reserved.svelte";
  import ReachCharts from "../lib/ui/ReachCharts.svelte";
  import ChartActions from "./ChartActions.svelte";
  import { marksOf } from "../lib/audit";
  import { roof, series, spanMs, type Span, type Usage } from "../lib/usage";
  import AppClients from "./AppClients.svelte";
  import AppDomain from "./AppDomain.svelte";
  import Composer from "./Composer.svelte";
  import ContainerPanel from "./ContainerPanel.svelte";
  import Slip from "./Slip.svelte";
  import Placement from "./Placement.svelte";

  type App = components["schemas"]["App"];
  type Backup = components["schemas"]["Backup"];
  type AppEvent = components["schemas"]["AppEvent"];
  type Group = components["schemas"]["Group"];

  let {
    app,
    admin,
    machines,
    nodes,
    offered,
    source,
    onnavigate,
    onchange,
  }: { app: App; admin: boolean; machines: string[]; nodes: components["schemas"]["Node"][]; offered: string; source?: Deploy; onnavigate: (href: string) => void; onchange: () => void } = $props();
  // null until the list loads; the app's own last backup stands in until then.
  let backups = $state<Backup[] | null>(null);
  let changes = $state<Change[]>([]);
  let events = $state<AppEvent[]>([]);
  let pods = $state<Pod[] | null>(null);
  let failed = $state("");
  let note = $state<{ text: string; bad?: boolean; task?: string } | null>(null);
  let confirming = $state("");

  // A poll that started before an action may answer after it: drop it.
  const guard = newest();
  async function load() {
    const name = app.name;
    const path = { params: { path: { name } } };
    try {
      const answer = await guard(
        Promise.all([
          api.GET("/v0/apps/{name}/backups", path),
          api.GET("/v0/changes", { params: { query: { app: name } } }),
          // Pods and events show what runs inside: for admins only (E-63).
          admin ? api.GET("/v0/apps/{name}/pods", path) : null,
          admin ? api.GET("/v0/apps/{name}/events", path) : null,
        ]),
      );
      if (answer === STALE) return;
      const [b, c, p, e] = answer;
      backups = must(b).sort((x, y) => y.createdAt.localeCompare(x.createdAt));
      changes = must(c).sort((x, y) => y.createdAt.localeCompare(x.createdAt));
      pods = p ? must(p) : null;
      events = e ? must(e).sort((x, y) => y.last.localeCompare(x.last)) : [];
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }

  // Live events reload at once (a burst counts once). Pods are not on the
  // stream: the poll reads them, quickly while the app is not ready.
  const settled = $derived((app.phase === "Ready" || app.phase === "NeedsAttention") && isUp(app));
  $effect(() => {
    load();
    const t = setInterval(load, settled ? 15000 : 5000);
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

  // What all of the app's containers used over the span, for admins,
  // read again every minute.
  let span = $state<Span>("24h");
  let history = $state<{ end: number; usage?: Usage; failed?: string } | null>(null);
  $effect(() => {
    if (!admin) return;
    const name = app.name;
    const range = span;
    let gone = false;
    async function read() {
      const end = Date.now();
      let h: { end: number; usage?: Usage; failed?: string };
      try {
        h = { end, usage: must(await api.GET("/v0/apps/{name}/usage", { params: { path: { name }, query: { range } } })) };
      } catch (e) {
        h = { end, failed: why(e) };
      }
      if (!gone) history = h;
    }
    read();
    const t = setInterval(read, 60000);
    return () => {
      gone = true;
      clearInterval(t);
    };
  });

  const why = (e: unknown) => (e instanceof Error ? e.message : String(e));
  // A deploy that updates the app from its source or makes a personal app
  // a company app; its page shows the rest.
  async function toDeploy(send: () => Promise<Deploy>) {
    note = null;
    try {
      onnavigate(itemPath("/deploys", (await send()).name));
    } catch (e) {
      note = { text: why(e), bad: true };
    }
  }
  // Runs an action, then says what became of it.
  async function act(what: () => Promise<{ text: string; task?: string }>) {
    confirming = "";
    note = null;
    try {
      note = await what();
      onchange();
      await load();
    } catch (e) {
      note = { text: why(e), bad: true };
    }
  }
  // What the API says about the change: it waits for a yes, or it runs.
  // It counts at once: a failed reload must not bring back the button that asked for it.
  function outcome(c: Change) {
    changes = withChange(changes, c);
    return { text: c.approval.required ? "Sent for approval. It runs once someone approves it." : "Running now." };
  }
  const path = $derived({ params: { path: { name: app.name } } });

  // A backup is not a change: it starts at once.
  const backupNow = () => act(async () => (must(await api.POST("/v0/apps/{name}/backups", path)), { text: "Backup started." }));
  const restore = (b: Backup) =>
    act(async () => outcome(must(await api.POST("/v0/apps/{name}/restore", { ...path, body: { backup: b.name, reason: "restored from the console" } }))));
  // A copy is a new app next to this one, so it needs a yes like an install.
  const openCopy = (b: Backup) =>
    act(async () => outcome(must(await api.POST("/v0/apps/{name}/copy", { ...path, body: { backup: b.name, reason: "copied from the console" } }))));
  const remove = (deleteData: boolean) =>
    act(async () => outcome(must(await api.DELETE("/v0/apps/{name}", { params: { path: { name: app.name }, query: { deleteData, reason: "removed from the console" } } }))));
  // A diagnosis is an agent task, not a change: it only reads.
  const diagnose = () =>
    act(async () => {
      const t = must(await api.POST("/v0/tasks", { body: { kind: "diagnose", app: app.name } }));
      return { text: "Ops is looking into it.", task: t.name };
    });

  // Who can open it: the groups ticked, proposed as one change.
  let groups = $state<Group[]>([]);
  let editing = $state<string[] | null>(null);
  async function editAccess() {
    note = null;
    try {
      groups = must(await api.GET("/v0/groups"));
      editing = [...new Set(app.groups)];
    } catch (e) {
      note = { text: why(e), bad: true };
    }
  }
  const toggle = (g: string) => (editing = editing!.includes(g) ? editing!.filter((x) => x !== g) : [...editing!, g]);
  const saveAccess = () =>
    act(async () => {
      const c = must(await api.PUT("/v0/apps/{name}/access", { ...path, body: { groups: editing ?? [], reason: "access changed in the console" } }));
      editing = null;
      return outcome(c);
    });

  // A new version: typed, or the one the catalog offers. It is a change
  // like any other: backup first, rolled back if the health check fails.
  let nextVersion = $state<string | null>(null);
  const wanted = $derived(nextVersion?.trim() ?? "");
  const updating = $derived(changes.some((c) => open(c) && c.action === "update"));
  const restarting = $derived(changes.some((c) => open(c) && c.action === "restart"));
  // One request at a time: a second click must not ask for a second update.
  let asking = $state(false);
  async function askUpdate() {
    if (asking) return;
    asking = true;
    await act(async () => {
      const c = must(await api.PATCH("/v0/apps/{name}", { ...path, body: { patch: { version: wanted }, reason: `version ${wanted} from the console` } }));
      nextVersion = null;
      return outcome(c);
    });
    asking = false;
  }
  // A restart starts new pods; settings and data stay. Shown again only
  // once no restart of this app is on its way.
  async function restart() {
    if (asking) return;
    asking = true;
    await act(async () => outcome(must(await api.POST("/v0/apps/{name}/restart", { ...path, body: { reason: "restarted from the console" } }))));
    asking = false;
  }

  // A second copy of the app's data on another machine (E-244), on cells
  // with Longhorn storage only (the API reports data there). Off by default:
  // it costs the disk again on a second machine, and every write goes to both.
  const data = $derived(app.data);
  // Mail the app sends with a login of its own (E-341).
  const mail = $derived(app.mail);
  const wantsMail = $derived(obj(obj(app.spec).needs).mail === true);
  // Why it has none yet, as the operator says it ("mail: ...").
  const mailWait = $derived(app.conditions.find((c) => c.status === "False" && c.message?.startsWith("mail: "))?.message?.slice(6) ?? "");
  const copyOn = $derived(obj(app.spec).secondCopy === true);
  const copyAsked = $derived(changes.some((c) => open(c) && c.action === "update" && typeof obj(c.patch).secondCopy === "boolean"));
  const size = $derived(data ? data.size.replace(/^([\d.]+)([KMGTP])i$/, "$1 $2B") : "");
  const copyWord = $derived(
    !data ? "" : !copyOn ? "Off" : ({ On: "On", Copying: "Copying", Waiting: "Waiting for a machine", Off: "Starting" } as const)[data.secondCopy],
  );
  async function setCopy(on: boolean) {
    if (asking) return;
    asking = true;
    await act(async () =>
      outcome(
        must(
          await api.PATCH("/v0/apps/{name}", {
            ...path,
            body: { patch: { secondCopy: on }, reason: on ? "second copy of the data turned on in the console" : "second copy of the data turned off in the console" },
          }),
        ),
      ),
    );
    asking = false;
  }

  // Where it runs (E-350): a new placement is a change of the app.
  const placementAsked = $derived(changes.some((c) => open(c) && c.action === "update" && "placement" in obj(c.patch)));
  async function setPlacement(p: { site?: string; sensitive?: boolean }, reason: string) {
    const patch = { placement: { site: p.site ?? null, sensitive: p.sensitive ?? null } };
    await act(async () => outcome(must(await api.PATCH("/v0/apps/{name}", { ...path, body: { patch, reason } }))));
  }

  // Ports besides the web address (E-214). The drawer edits a draft of the
  // whole list, proposed as one change: the patch replaces the list, so a
  // second change made from the same list would drop the first one's ports.
  const asked = $derived(askedPorts(changes));
  const rows = $derived(portRows(app, asked));
  const declared = $derived(portsIn(app.spec) ?? []);
  const address = $derived(rows.find((r) => r.address)?.address);
  const blank = () => ({ port: null as number | null, protocol: "UDP" as Proto, name: "", description: "", targetPort: null as number | null, service: "" });
  let draft = $state<Port[] | null>(null);
  let adding = $state(blank());
  const suggested = $derived(adding.port ? `${adding.protocol.toLowerCase()}-${adding.port}` : "");
  const candidate = $derived.by((): Port | null => {
    if (!adding.port) return null;
    const p: Port = { name: adding.name.trim() || suggested, port: adding.port, protocol: adding.protocol };
    if (adding.description.trim()) p.description = adding.description.trim();
    if (adding.targetPort && adding.targetPort !== adding.port) p.targetPort = adding.targetPort;
    if (adding.service.trim()) p.service = adding.service.trim();
    return p;
  });
  const clash = $derived(candidate && draft?.find((d) => d.name === candidate.name || (d.port === candidate.port && proto(d) === proto(candidate))));
  const drafted = $derived(draft ? portsChange(declared, draft) : "");
  function editPorts() {
    note = null;
    adding = blank();
    draft = declared.map((p) => ({ ...p }));
  }
  function addPort(e: SubmitEvent) {
    e.preventDefault();
    if (!candidate || clash || !draft) return;
    draft = [...draft, candidate];
    adding = blank();
  }
  async function savePorts() {
    if (asking || !draft || !drafted) return;
    asking = true;
    const ports = draft;
    await act(async () => {
      const c = must(await api.PATCH("/v0/apps/{name}", { ...path, body: { patch: { access: { ports } }, reason: `${drafted.charAt(0).toUpperCase()}${drafted.slice(1)}, from the console` } }));
      draft = null;
      return outcome(c);
    });
    asking = false;
  }
  const portTone = (r: PortRow) => (r.closing ? "neutral" : r.state === "Open" ? "ok" : r.state === "Blocked" ? "warn" : "neutral");
  const portWord = (r: PortRow) =>
    r.closing ? "Closing" : ({ Open: "Open", Internal: "Inside the cell", Waiting: "Opening", Blocked: "Blocked", Asked: "Asked for" } as const)[r.state];
  const leadsTo = (p: Port) => (p.service ? `to ${p.service}` : "to the app's web service");
  // The address to hand out, copied in one click.
  let copied = $state("");
  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = text;
      setTimeout(() => copied === text && (copied = ""), 1600);
    } catch (e) {
      note = { text: why(e), bad: true };
    }
  }

  // One container up close, in a panel over the page. The panel keeps the
  // last known state of a pod that ended.
  let inspect = $state.raw<{ pod: Pod; c: Container } | null>(null);
  const inspected = $derived.by(() => {
    if (!inspect) return null;
    const p = pods?.find((x) => x.name === inspect!.pod.name);
    const c = p?.containers.find((x) => x.name === inspect!.c.name);
    return p && c ? { pod: p, c, gone: false } : { ...inspect, gone: true };
  });

  // The menu of rare actions; a pick closes it.
  let menu = $state<HTMLDivElement>();
  const picked = (run: () => void) => () => (menu?.hidePopover(), run());

  const title = $derived(app.title || app.name);
  const s = $derived(appState(app));
  const host = $derived(app.url?.replace(/^https?:\/\//, "").replace(/\/$/, "") ?? "");
  const trouble = $derived(app.conditions.filter((c) => c.status === "False" && c.message));
  const ready = $derived(app.conditions.find((c) => c.type === "Ready"));
  // Readiness: not ready only counts on a settled app, since an install,
  // a change, a restore or the login proxy keep Ready false while they run.
  const readiness = $derived.by(() => {
    if (app.phase === "Removing") return { word: "Waiting", sub: "It is being removed." };
    if (isUp(app)) return { word: "Ready", sub: "It passes its readiness checks. An update that breaks them rolls back by itself." };
    // A restore that failed while replacing data keeps the app stopped.
    if (ready?.reason === "NeedsAttention")
      return { word: "Stopped", sub: ready.message ? `${ready.message[0]?.toUpperCase()}${ready.message.slice(1)}.` : "A restore failed while replacing its data." };
    if (ready?.reason === "LoginProxyPending")
      return { word: app.phase === "NeedsAttention" ? "Not ready" : "Almost", sub: "Its own check passes, but the login proxy in front of it fails its check." };
    if (app.phase === "NeedsAttention" || (ready?.reason === "Unhealthy" && app.phase === "Ready"))
      return { word: "Not ready", sub: "It fails its readiness checks." };
    const why: Partial<Record<App["phase"], string>> = {
      Installing: "It is being installed; the checks run once it starts.",
      Updating: "A change is rolling out.",
      RollingBack: "It is rolling back to the version before.",
      Restoring: "It is coming back from a backup.",
    };
    return { word: "Waiting", sub: why[app.phase] ?? "It has not passed its readiness checks yet." };
  });
  const sentence = $derived.by(() => {
    if (isDown(app)) return `${title} is down.`;
    if (app.phase === "Ready" && !isUp(app)) return `${title} does not answer.`;
    if (app.phase === "NeedsAttention") return `${title} needs a look.`;
    if (app.phase === "Ready") return `${title} is running.`;
    return `${title} is ${s.label.toLowerCase()}.`;
  });
  const runs = $derived(app.runningVersion || app.version);
  const waiting = $derived(changes.filter((c) => c.phase === "WaitingForApproval"));
  const recent = $derived(changes.filter((c) => c.phase !== "WaitingForApproval").slice(0, 8));
  // The newest success by when it finished: a queued backup may finish
  // after one that started later.
  const doneAt = (b: Backup) => b.completedAt ?? b.createdAt;
  const lastOk = $derived(
    backups?.filter((b) => b.phase === "Completed").reduce<Backup | undefined>((n, b) => (!n || doneAt(b) > doneAt(n) ? b : n), undefined),
  );
  const backupTone = (b: Backup) => (b.phase === "Completed" ? "ok" : b.phase === "Failed" ? "warn" : "neutral");
  const count = $derived(pods?.reduce((n, p) => n + p.containers.length, 0) ?? 0);
  // What an admin may want to ask Ops about this app right now.
  const asks = $derived(
    trouble.length || !isUp(app)
      ? [
          { text: `Why does ${title} fail?`, icon: "pulse" as const },
          { text: `Read the logs of ${title}`, icon: "logs" as const },
        ]
      : [{ text: `Is ${title} close to its limits?`, icon: "cpu" as const }],
  );
  const backupWord = (b: Backup) => (b.phase === "Completed" ? "Done" : b.phase === "Failed" ? "Failed" : b.phase === "Running" ? "Running" : "Queued");
</script>

{#snippet confirm(key: string, label: string, run: () => void, danger = false)}
  {#if confirming === key}
    <span class="sure">
      <Button kind={danger ? "warn" : "primary"} size="sm" onclick={run}>Yes, {label.toLowerCase()}</Button>
      <Button kind="plain" size="sm" onclick={() => (confirming = "")}>Cancel</Button>
    </span>
  {:else}
    <Button kind={danger ? "warn" : "outline"} size="sm" onclick={() => (confirming = key)}>{label}</Button>
  {/if}
{/snippet}

<nav class="crumb" aria-label="Breadcrumb"><a href="/apps">Apps</a><span aria-hidden="true">/</span><span>{title}</span></nav>

<header class="hero">
  <Logo {app} {title} size={64} />
  <div class="who">
    <p class="id">
      <span class="name">{title}</span>
      {#if host}<span class="chip mono"><Icon name="globe" size={12} stroke={2} />{host}</span>{/if}
      {#each machines as m (m)}<a class="chip mono" href="/machines"><Icon name="server" size={12} stroke={2} />{m}</a>{/each}
      {#if app.copyOf}<a class="chip" href="/apps/{app.copyOf.app}">Copy of {app.copyOf.app}, backup {app.copyOf.backup}</a>{/if}
    </p>
    <h1>{sentence}</h1>
  </div>
  <div class="acts">
    <!-- Every action is a write: viewers see the state only (E-63). -->
    {#if admin}
      {#if restarting}
        <span class="busy">A restart is on its way</span>
      {:else if !asking}
        {@render confirm("restart", "Restart", restart)}
      {/if}
      <button class="more" popovertarget="app-more" aria-label="More actions" title="More actions"><Icon name="more" size={18} stroke={3} /></button>
      <div
        id="app-more"
        class="menu"
        popover
        bind:this={menu}
        ontoggle={(e) => (e as ToggleEvent).newState === "closed" && (confirming === "remove" || confirming === "purge") && (confirming = "")}
      >
        {#if !trouble.length}
          <button class="item" onclick={picked(diagnose)}><Icon name="spark" size={15} stroke={2} /><span>Let Ops diagnose it<small>It only reads.</small></span></button>
          <hr />
        {/if}
        {#each [["remove", "Remove, keep the data", false], ["purge", "Remove and delete the data", true]] as const as [key, label, danger] (key)}
          {#if confirming === key}
            <div class="ask" class:danger>
              <p>{danger ? `${title} goes, and its data with it.` : `${title} goes; its data stays.`} The removal runs once someone approves it.</p>
              <span class="sure">
                <Button kind={danger ? "warn" : "primary"} size="sm" onclick={picked(() => remove(danger))}>Yes, {label.toLowerCase()}</Button>
                <Button kind="plain" size="sm" onclick={() => (confirming = "")}>Cancel</Button>
              </span>
            </div>
          {:else}
            <button class="item" class:danger onclick={() => (confirming = key)}><Icon name={danger ? "x" : "box"} size={15} stroke={2} /><span>{label}</span></button>
          {/if}
        {/each}
      </div>
    {/if}
    {#if app.url}
      <a class="open" href={app.url} target="_blank" rel="noopener noreferrer">Open {title}<Icon name="external" size={14} stroke={2} /></a>
    {/if}
  </div>
</header>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

{#if note}
  <p class={note.bad ? "fail" : "note"} role={note.bad ? "alert" : "status"}>
    {note.text}
    {#if note.task}<a class="go" href={itemPath("/agents", note.task)}>Follow Ops<Icon name="right" size={13} stroke={2} /></a>{/if}
  </p>
{/if}

{#if trouble.length}
  <section class="trouble" aria-labelledby="h-wrong">
    <Tile icon="pulse" tone="warn" size={30} />
    <div>
      <h2 id="h-wrong">What is wrong</h2>
      {#each trouble as c (c.type)}<p><strong>{c.reason || c.type}</strong> {c.message}</p>{/each}
    </div>
    {#if admin}<Button kind="outline" onclick={diagnose}>Let Ops diagnose it</Button>{/if}
  </section>
{/if}

{#if admin}
  <div class="composer"><Composer app={app.name} {title} big={false} suggestions={asks} /></div>
{/if}

<section class="facts" aria-label="{title} at a glance">
  <div class="fact">
    <h2><Tile icon="pulse" tone={tagTone(s.tone)} size={26} />Readiness</h2>
    <span class="big">{readiness.word}</span>
    <span class="sub">{readiness.sub}</span>
  </div>
  <div class="fact">
    <h2><Tile icon="shield" size={26} />Version</h2>
    <span class="big">{runs}</span>
    <span class="sub">
      {#if app.runningVersion && app.runningVersion !== app.version}Asked for {app.version}{updating ? "; the update waits or runs" : ""}.{:else if updating}An update waits or runs.{:else if admin && offered && offered !== app.version}The catalog has {offered}.{:else}An update backs up first and rolls back by itself if the health check fails.{/if}
    </span>
    {#if admin && (nextVersion === null || source)}
      <span class="more-links">
        {#if nextVersion === null}<button class="go" onclick={() => (nextVersion = offered && offered !== app.version ? offered : app.version)}>Change version<Icon name="arrow" size={13} stroke={2.2} /></button>{/if}
        {#if source && again(source) === "read"}
          <button class="go" onclick={() => toDeploy(async () => must(await api.POST("/v0/deploys/{name}/again", { params: { path: { name: source.name } }, body: {} })))}>Update from source<Icon name="arrow" size={13} stroke={2.2} /></button>
        {/if}
        {#if source}<a class="from" href={itemPath("/deploys", source.name)}>From {given(source)}</a>{/if}
      </span>
    {/if}
  </div>
  <div class="fact">
    <h2><Tile icon="backups" size={26} />Last backup</h2>
    <span class="big">{lastOk ? ago(doneAt(lastOk)) : !backups && app.lastBackup ? ago(app.lastBackup.at) : "none"}</span>
    <span class="sub">{lastOk && backups ? `${plural(backups.length, "backup")} kept.` : app.lastBackup ? (backups ? "No successful backup is kept." : "") : backups?.length ? "No successful backup yet." : "Nothing backed up yet."}</span>
    {#if admin && !app.copyOf}<span class="more-links"><button class="go" onclick={backupNow}>Back up now<Icon name="arrow" size={13} stroke={2.2} /></button><a href="/backups">All backups</a></span>{/if}
  </div>
</section>

{#if waiting.length}
  <section class="sec" aria-labelledby="h-waiting">
    <div class="sec-head">
      <h2 id="h-waiting">Waiting for a decision</h2>
      <span>{`${waiting.length} for ${deciders(waiting)}`}</span>
    </div>
    <ul class="list">
      {#each waiting as c (c.name)}
        <li><Slip change={c} {title} {app} {admin} ondecided={load} /></li>
      {/each}
    </ul>
  </section>
{/if}

<AppDomain {app} {admin} {changes} ask={(patch, reason) => act(async () => outcome(must(await api.PATCH("/v0/apps/{name}", { ...path, body: { patch, reason } }))))} />
<AppClients {app} />

{#if app.hosts.length}
  <section class="sec" aria-labelledby="h-hosts">
    <div class="sec-head">
      <h2 id="h-hosts">Addresses</h2>
      <span>{plural(app.hosts.length, "name")} besides {host}, with its certificate and past the sign-in</span>
    </div>
    <ul class="list ports">
      {#each app.hosts as h (h.name)}
        {@const web = h.address.startsWith("https://")}
        <li class="port ok">
          <span class="plug"><Tag mono>{web ? "HTTPS" : "TLS"}</Tag></span>
          <span class="txt">{h.name}<small>{web ? "A web address of its own" : "Any protocol over TLS, on port 443"}</small></span>
          <span class="where">
            <button class="addr" onclick={() => copy(h.address)} aria-label="Copy {h.address}">
              {h.address}<Icon name={copied === h.address ? "check" : "copy"} size={12} stroke={2} />
            </button>
          </span>
        </li>
      {/each}
    </ul>
  </section>
{/if}

{#if wantsMail}
  <section class="sec" aria-labelledby="h-mail">
    <div class="sec-head">
      <h2 id="h-mail">Mail</h2>
      <span>{title} sends mail with a login of its own, never the cell's</span>
    </div>
    <ul class="list ports">
      <li class="port" class:ok={mail?.sends} class:warn={!mail}>
        <span class="plug"><Icon name="mail" size={16} stroke={2} /></span>
        {#if !mail}
          <span class="txt">{mailWait ? "No mail login yet" : "Getting its mail login"}<small>{mailWait || `${title} starts once the cell's mail server gives it one.`}</small></span>
          <span class="where"><Tag tone="warn">Waiting</Tag></span>
        {:else if mail.sends}
          <span class="txt">
            Sends as {mail.address}
            <small>{mail.relay ? `Relayed through ${mail.relay}, the mail server the cell sends through.` : "Delivered by the cell's mail server."} It can send from this address only.</small>
          </span>
          <span class="where">
            <button class="addr" onclick={() => copy(mail.address)} aria-label="Copy {mail.address}">
              {mail.address}<Icon name={copied === mail.address ? "check" : "copy"} size={12} stroke={2} />
            </button>
            <Tag tone="ok">{mail.relay ? "Relayed" : "Sends"}</Tag>
          </span>
        {:else}
          <span class="txt">
            Sends no mail
            <small>{app.owner ? "A personal app sends nothing as the company. Make it a company app to send mail." : "A copy sends nothing, so people never get its mail twice."}</small>
          </span>
          <span class="where"><Tag>Off</Tag></span>
        {/if}
        {#if mail}
          <details class="raw">
            <summary>Login</summary>
            <dl>
              <dt>Server</dt><dd>mail.cell-system.svc.cluster.local:2525, inside the cell</dd>
              <dt>User</dt><dd>{mail.address}</dd>
              <dt>Password</dt><dd>Secret cell-smtp in app-{app.name}</dd>
            </dl>
          </details>
        {/if}
      </li>
    </ul>
  </section>
{/if}

{#if rows.length || admin}
  <section class="sec" aria-labelledby="h-ports">
    <div class="sec-head">
      <h2 id="h-ports">Ports</h2>
      <span>{declared.length ? `${plural(declared.length, "port")} besides the web address` : "only the web address"}</span>
      {#if admin && !app.owner}
        <span class="end">
          {#if asked}<span class="muted">A port change is on its way.</span>{:else}<button class="go" onclick={editPorts}>Change ports<Icon name="arrow" size={13} stroke={2.2} /></button>{/if}
        </span>
      {/if}
    </div>
    {#if rows.length}
      <ul class="list ports">
        {#each rows as r (`${r.state}:${r.name}`)}
          <li class="port {portTone(r)}" class:closing={r.closing}>
            <span class="plug">
              <Tag mono>{r.protocol}</Tag><b class="num">{r.port}</b>
              {#if r.targetPort && r.targetPort !== r.port}<Icon name="arrow" size={12} stroke={2} /><span class="num inner">{r.targetPort}</span>{/if}
            </span>
            <span class="txt">{r.name}<small>{r.description || leadsTo(r)}</small></span>
            <span class="where">
              {#if r.address && !r.closing}
                <button class="addr" onclick={() => copy(`${r.address}:${r.port}`)} aria-label="Copy {r.address}:{r.port}">
                  {r.address}:{r.port}<Icon name={copied === `${r.address}:${r.port}` ? "check" : "copy"} size={12} stroke={2} />
                </button>
              {/if}
              <Tag tone={portTone(r)}>{portWord(r)}</Tag>
            </span>
            {#if !r.closing && (r.state === "Blocked" || r.state === "Internal" || (r.state === "Waiting" && r.message))}
              <p class="why">{r.message || "An admin sees why."}</p>
            {/if}
          </li>
        {/each}
      </ul>
      {#if rows.some((r) => r.state === "Open")}
        <p class="quiet-note tip">A firewall your provider runs in front of the machine must let open ports through as well.</p>
      {/if}
    {:else if app.owner}
      <p class="empty plain">A personal app opens no ports: only its owner reaches it, through the cell's login. Make it a company app to open one.</p>
    {:else}
      <p class="empty plain">{title} is reached on its web address only. Calls, games, mail or devices that speak past the web need a port of their own.</p>
    {/if}
  </section>
{/if}

{#if nodes.length > 1}
  <Placement {app} {nodes} {admin} asked={placementAsked} propose={setPlacement} />
{/if}

{#if data && data.volumes > 0 && !app.owner}
  <section class="sec" aria-labelledby="h-copy">
    <div class="sec-head">
      <h2 id="h-copy">Second copy</h2>
      <span>{size} of data in {plural(data.volumes, "volume")}</span>
    </div>
    <div class="copy" class:on={copyOn}>
      <!-- Two machines: the copy it runs on, and the second one, filled once made. -->
      <span class="disks" aria-hidden="true">
        <span class="disk held"></span>
        <span class="disk" class:held={copyOn && data.secondCopy === "On"} class:making={copyOn && data.secondCopy === "Copying"}></span>
      </span>
      <span class="txt">
        {#if !copyOn}
          One copy, on the machine {title} runs on. If that machine dies, {title} waits for it or comes back from its last backup.
        {:else if data.secondCopy === "On"}
          Each volume has a copy on two machines. If one machine dies, {title} starts on the other without losing data.
        {:else if data.secondCopy === "Waiting"}
          Waits for a second machine {title} can run on. <a href="/machines">Join one</a>, and the copy starts by itself.
        {:else}
          Making the second copy: {data.copied} of {plural(data.volumes, "volume")} copied.
        {/if}
      </span>
      <span class="where"><Tag tone={copyOn && data.secondCopy === "On" ? "ok" : copyOn && data.secondCopy === "Waiting" ? "warn" : "neutral"}>{copyWord}</Tag></span>
      {#if admin}
        <div class="copy-act">
          {#if copyAsked}
            <span class="muted">A change of the second copy is on its way.</span>
          {:else if confirming === "copy"}
            <p class="cost">
              {#if copyOn}
                Frees {size} on the second machine. If {title}'s machine dies, it waits for it again.
              {:else}
                Costs another {size} of disk on a second machine, and every write goes to both, so writes get a little slower. Most apps do not need it.
              {/if}
            </p>
            <span class="sure">
              <Button kind={copyOn ? "warn" : "primary"} size="sm" onclick={() => setCopy(!copyOn)}>{copyOn ? "Yes, drop the copy" : "Yes, keep a second copy"}</Button>
              <Button kind="plain" size="sm" onclick={() => (confirming = "")}>Cancel</Button>
            </span>
          {:else if !asking}
            <button class="go" onclick={() => (confirming = "copy")}>{copyOn ? "Drop the second copy" : "Keep a second copy"}<Icon name="arrow" size={13} stroke={2.2} /></button>
          {/if}
        </div>
      {/if}
    </div>
  </section>
{/if}

<div class="main" class:solo={!admin}>
  {#if admin}
    <div class="col">
      <section class="sec" aria-labelledby="h-runs">
        <div class="sec-head">
          <h2 id="h-runs">What runs</h2>
          <span>{pods ? `${plural(count, "container")} in ${plural(pods.length, "pod")}` : ""}</span>
          <span class="end"><Spans bind:value={span} /></span>
        </div>
        {#if history?.usage}
          {@const cpu = series(history.usage, "cpu")}
          {@const memory = series(history.usage, "memory")}
          {@const marks = marksOf(history.usage.actions)}
          <div class="history">
            <UsageChart label="Processor, all containers" points={cpu} step={history.usage.step} end={history.end} span={spanMs(span)} max={roof(cpu)} format={(v) => `${cores(v)} cores`} {marks} />
            <UsageChart label="Memory, all containers" points={memory} step={history.usage.step} end={history.end} span={spanMs(span)} max={history.usage.memoryLimit ? Math.max(history.usage.memoryLimit, roof(memory) / 1.15) : roof(memory)} format={mb} {marks} />
            <Reserved usage={history.usage} memory={memory.at(-1)?.v} cpu={cpu.at(-1)?.v} />
            <ReachCharts usage={history.usage} end={history.end} span={spanMs(span)} {marks} />
          </div>
          <ChartActions actions={history.usage.actions ?? []} target="app/{app.name}" />
        {:else if history?.failed}
          <p class="quiet-note">No history: {history.failed}</p>
        {/if}
        {#if pods}
          {#each pods.filter((p) => p.message) as p (p.name)}<p class="quiet-note"><span class="mono">{p.name}</span>: {p.reason ? `${p.reason}, ` : ""}{p.message}</p>{/each}
          {#if count}
            <ul class="cards" aria-label="Containers">
              {#each pods as p (p.name)}
                {#each p.containers as c (c.name)}
                  <li><ContainerCard pod={p} container={c} onopen={() => (inspect = { pod: p, c })} /></li>
                {/each}
              {/each}
            </ul>
            <p class="quiet-note tip">Open a container for its live log.</p>
          {:else}
            <p class="empty plain">Nothing runs right now.</p>
          {/if}
        {/if}
      </section>

      <section class="sec" aria-labelledby="h-events">
        <div class="sec-head">
          <h2 id="h-events">Events</h2>
          <span>the newest first</span>
        </div>
        {#if events.length}
          <EventList events={events.slice(0, 12)} label="Events of {title}" />
        {:else}
          <p class="empty plain">Nothing happened lately.</p>
        {/if}
      </section>
    </div>
  {/if}

  <div class="side">
    <section class="sec" aria-labelledby="h-changes">
      <div class="sec-head">
        <h2 id="h-changes">Changes</h2>
        <span class="end"><a href="/changes">Change log</a></span>
      </div>
      {#if recent.length}
        <ul class="list">
          {#each recent as c (c.name)}
            {@const e = ended(c)}
            <li>
              <a class="line row" href={itemPath("/changes", c.name)}>
                <span class="txt">{headline(c, title)}<small>{c.requester.name}, {ago(c.createdAt)}</small></span>
                <Tag tone={tagTone(e.tone)}>{e.label}</Tag>
              </a>
            </li>
          {/each}
        </ul>
      {:else}
        <p class="empty plain">No change to {title} yet.</p>
      {/if}
    </section>

    <section class="sec" aria-labelledby="h-backups">
      <div class="sec-head">
        <h2 id="h-backups">Backups</h2>
        <span>{backups?.length ? `${backups.length}, newest first` : "none yet"}</span>
      </div>
      {#if backups?.length}
        <ul class="list">
          {#each backups.slice(0, 6) as b (b.name)}
            <li class="line">
              <span class="txt">{ago(b.completedAt ?? b.createdAt)}<small>{b.reason || b.message || b.name}</small></span>
              <Tag tone={backupTone(b)}>{backupWord(b)}</Tag>
              {#if admin && b.phase === "Completed"}
                <span class="sure">
                  {@render confirm(`copy:${b.name}`, "Copy", () => openCopy(b))}
                  {@render confirm(`restore:${b.name}`, "Bring back", () => restore(b))}
                </span>
              {/if}
            </li>
          {/each}
        </ul>
      {:else}
        <p class="empty plain">{app.copyOf ? `A copy keeps no backups: ${title} came from backup ${app.copyOf.backup} of ${app.copyOf.app}.` : `${title} has no backup yet.`}</p>
      {/if}
    </section>

    <section class="sec" aria-labelledby="h-access">
      <div class="sec-head">
        <h2 id="h-access">Who can open it</h2>
        <span>{app.owner ? "its owner only" : authMode(app) === "none" ? "no sign-in of the cell" : app.groups.length ? plural(new Set(app.groups).size, "group") : "everyone with an account"}</span>
      </div>
      <div class="access">
        <p class="chips">
          {#each audience(app) as g (g)}<Tag>{g}</Tag>{/each}
        </p>
        {#if app.owner}
          <p class="hint">Personal app of {app.owner}{app.expiresAt ? `; it goes away after ${new Date(app.expiresAt).toLocaleDateString()} unless opened` : ""}.</p>
          {#if admin}<button class="go" onclick={() => toDeploy(async () => made(must(await api.POST("/v0/deploys", { body: { kind: "app", app: app.name } }))))}>Make it a company app<Icon name="right" size={13} stroke={2} /></button>{/if}
        {/if}
        {#if authMode(app) === "none"}<p class="hint">This app has no sign-in of the cell, so it cannot be limited to groups.</p>{/if}
        {#if admin && authMode(app) !== "none"}<button class="go" onclick={editAccess}>Change who can open it<Icon name="arrow" size={13} stroke={2.2} /></button>{/if}
      </div>
    </section>
  </div>
</div>

{#if !admin}
  <p class="hint sec">Pods, events and logs are for admins: they can hold anything the app prints.</p>
{/if}

{#if admin && inspected}
  <ContainerPanel app={app.name} pod={inspected.pod} container={inspected.c} gone={inspected.gone} {events} onclose={() => (inspect = null)} />
{/if}

{#if admin && nextVersion !== null}
  <Drawer title="Update {title}" subtitle="Runs {runs}. The update backs up first and rolls back by itself if the health check fails." onclose={() => (nextVersion = null)}>
    <form class="form" onsubmit={(e) => (e.preventDefault(), askUpdate())}>
      <label class="field">New version <input class="mono" bind:value={nextVersion} autocomplete="off" spellcheck="false" /></label>
      {#if offered && offered !== app.version && wanted !== offered}<button type="button" class="go" onclick={() => (nextVersion = offered)}>Take {offered} from the catalog</button>{/if}
      {#if updating}<p class="hint">An update of this app is already on its way.</p>{/if}
      {#if note?.bad}<p class="fail" role="alert">{note.text}</p>{/if}
      <p class="hint">The update is a change: it runs once someone approves it.</p>
      <div class="actions">
        <Button type="submit" disabled={!wanted || wanted === app.version || updating || asking}>Ask for the update</Button>
        <Button kind="plain" onclick={() => (nextVersion = null)}>Cancel</Button>
      </div>
    </form>
  </Drawer>
{/if}

{#if admin && editing}
  <Drawer title="Who can open {title}" subtitle="The new groups are a change: they apply once someone approves it." onclose={() => (editing = null)}>
    <div class="form">
      <fieldset class="picks">
        <legend class="vh">Groups</legend>
        {#each groups as g (g.name)}
          <label class="pick row" class:on={editing.includes(g.name)}>
            <input type="checkbox" checked={editing.includes(g.name)} onchange={() => toggle(g.name)} />
            <span>{g.name}</span><small>{plural(g.members.length, "member")}</small>
          </label>
        {:else}
          <p class="hint">There is no group yet.</p>
        {/each}
      </fieldset>
      <p class="hint">{editing.length ? "Only members of the ticked groups." : "No group ticked: everyone with an account of the cell."}</p>
      {#if note?.bad}<p class="fail" role="alert">{note.text}</p>{/if}
      <div class="actions">
        <Button onclick={saveAccess}>Propose</Button>
        <Button kind="plain" onclick={() => (editing = null)}>Cancel</Button>
      </div>
    </div>
  </Drawer>
{/if}

{#if admin && draft}
  <Drawer title="Ports of {title}" subtitle="Each port opens on the cell's address{address ? ` ${address}` : ''} and leads into the app. The new list is a change: it applies once someone approves it." onclose={() => (draft = null)}>
    <div class="form">
      {#if draft.length}
        <ul class="list drafted">
          {#each draft as p (p.name)}
            <li class="line">
              <span class="plug"><Tag mono>{proto(p)}</Tag><b class="num">{p.port}</b></span>
              <span class="txt">{p.name}<small>{p.description || leadsTo(p)}</small></span>
              {#if !declared.some((d) => same(d, p))}<Tag>New</Tag>{/if}
              <button class="x" aria-label="Close port {p.name}" onclick={() => (draft = draft!.filter((d) => d !== p))}><Icon name="x" size={14} stroke={2} /></button>
            </li>
          {/each}
        </ul>
      {:else}
        <p class="hint">No port besides the web address.</p>
      {/if}

      <form class="add" onsubmit={addPort}>
        <h3>Add a port</h3>
        <div class="pair">
          <label class="field">Port <input class="mono" type="number" min="1" max="65535" required bind:value={adding.port} placeholder="7882" /></label>
          <span class="field">Protocol <Segmented label="Protocol" bind:value={adding.protocol} options={[["UDP", "UDP"], ["TCP", "TCP"]]} /></span>
        </div>
        <label class="field">Name <input class="mono" bind:value={adding.name} placeholder={suggested || "media"} pattern={"[a-z]([a-z0-9\\-]{0,13}[a-z0-9])?"} maxlength="15" autocomplete="off" spellcheck="false" /></label>
        <label class="field">What it is for <input bind:value={adding.description} maxlength="200" placeholder="Calls from browsers and phones" autocomplete="off" /></label>
        <details>
          <summary>The app listens on another port or service</summary>
          <div class="pair">
            <label class="field">Port in the app <input class="mono" type="number" min="1" max="65535" bind:value={adding.targetPort} placeholder={adding.port ? String(adding.port) : "same"} /></label>
            <label class="field">Service <input class="mono" bind:value={adding.service} placeholder="the web service" autocomplete="off" spellcheck="false" /></label>
          </div>
          <p class="hint">For an app of several services, such as a chart: the service whose pods take the port. It may read {"{{ .app.name }}"}.</p>
        </details>
        {#if candidate}
          <p class="route" aria-live="polite">
            <span>{address ?? "cell address"}<b>:{candidate.port}</b>/{proto(candidate).toLowerCase()}</span>
            <Icon name="arrow" size={13} stroke={2} />
            <span>{candidate.service ?? title}<b>:{candidate.targetPort ?? candidate.port}</b></span>
          </p>
        {/if}
        {#if clash}<p class="fail" role="alert">The list has {clash.name === candidate?.name ? `a port named ${clash.name}` : `${proto(clash)} ${clash.port}`} already.</p>{/if}
        <Button type="submit" kind="outline" disabled={!candidate || !!clash}><Icon name="plus" size={14} stroke={2} />Add to the list</Button>
      </form>

      {#if drafted}<p class="hint">This {drafted}. A firewall your provider runs in front of the machine must let new ports through as well.</p>{/if}
      {#if note?.bad}<p class="fail" role="alert">{note.text}</p>{/if}
      <div class="actions">
        <Button onclick={savePorts} disabled={!drafted || asking}>Propose</Button>
        <Button kind="plain" onclick={() => (draft = null)}>Cancel</Button>
      </div>
    </div>
  </Drawer>
{/if}

<style>
  .crumb {
    display: flex;
    gap: 8px;
    font-size: 13px;
    color: var(--color-muted);
  }
  .crumb a:hover,
  .crumb span:last-child {
    color: var(--color-ink);
  }

  /* The head: the app's face, the sentence of where it stands, its actions. */
  .hero {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: start;
    gap: 18px 22px;
    margin-top: 24px;
  }
  .who {
    min-width: 0;
  }
  .id {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 10px;
    margin: 4px 0 12px;
    font-size: 13px;
  }
  .name {
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 22px;
    padding: 0 8px;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    color: var(--color-text);
    font-size: 11.5px;
  }
  a.chip:hover {
    color: var(--color-ink);
  }
  h1 {
    margin: 0;
    font-size: 44px;
    line-height: 1.05;
    font-weight: 500;
    letter-spacing: -0.035em;
    text-wrap: balance;
  }
  .acts {
    position: relative;
    display: flex;
    flex-wrap: wrap;
    justify-content: end;
    align-items: center;
    gap: 8px;
    margin-top: 4px;
  }
  .busy {
    font-size: 13px;
    color: var(--color-muted);
  }
  .open {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 40px;
    padding: 0 16px 0 18px;
    border-radius: var(--radius-tile);
    background: var(--color-ink);
    color: var(--color-on-ink);
    font-weight: 500;
    white-space: nowrap;
  }
  .open:hover {
    background: color-mix(in srgb, var(--color-ink) 88%, var(--color-bg));
  }
  .more {
    display: grid;
    place-items: center;
    width: 34px;
    height: 34px;
    border: 0;
    border-radius: var(--radius-control);
    background: var(--color-surface);
    box-shadow: inset 0 0 0 1px var(--color-line);
    color: var(--color-text);
    anchor-name: --app-more;
  }
  .more:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  /* The menu of rare actions, under its button, on the top layer. */
  .menu {
    position-anchor: --app-more;
    position-area: bottom span-left;
    position-try-fallbacks: flip-inline, flip-block, flip-block flip-inline;
    width: 300px;
    margin: 6px 0;
    padding: 6px;
    border: 0;
    border-radius: var(--radius-box);
    background: var(--color-surface);
    box-shadow: var(--shadow-menu);
    color: var(--color-ink);
  }
  @supports not (anchor-name: --a) {
    .menu {
      inset: 120px 24px auto auto;
    }
  }
  .item {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    width: 100%;
    padding: 9px 10px;
    border: 0;
    border-radius: var(--radius-control);
    background: none;
    color: var(--color-ink);
    font-size: 13.5px;
    text-align: left;
  }
  .item :global(svg) {
    margin-top: 2px;
    color: var(--color-muted);
  }
  .item:hover {
    background: var(--color-hover);
  }
  .item small {
    display: block;
    font-size: 12px;
    color: var(--color-muted);
  }
  .item.danger,
  .item.danger :global(svg) {
    color: var(--color-warn-ink);
  }
  .menu hr {
    margin: 6px 4px;
    border: 0;
    border-top: 1px solid var(--color-hairline);
  }
  .ask {
    display: grid;
    gap: 10px;
    padding: 10px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
  }
  .ask.danger {
    background: var(--color-warn-bg);
    box-shadow: inset 0 0 0 1px var(--color-warn-edge);
  }
  .ask p {
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .ask.danger p {
    color: var(--color-warn-text);
  }

  .composer {
    margin-top: 36px;
  }
  .note {
    margin: 16px 0 0;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .note .go,
  .fail .go {
    margin-left: 8px;
  }
  .trouble {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    gap: 14px;
    margin-top: 32px;
    padding: 16px 20px;
    border-radius: var(--radius-panel);
    background: var(--color-warn-bg);
    border: 1px solid var(--color-warn-edge);
    color: var(--color-warn-text);
  }
  .trouble > div {
    flex: 1 1 300px;
  }
  .trouble h2 {
    margin: 0 0 4px;
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .trouble p {
    margin: 0;
  }

  .facts {
    display: flex;
    flex-wrap: wrap;
    margin-top: 36px;
    border-radius: var(--radius-hero);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
    overflow: hidden;
  }
  .fact {
    flex: 1 1 260px;
    display: flex;
    flex-direction: column;
    padding: 22px 24px 18px;
    box-shadow: -1px 0 0 var(--color-hairline);
  }
  .fact h2 {
    display: flex;
    align-items: center;
    gap: 8px;
    margin: 0;
    font-size: 13.5px;
    font-weight: 500;
    color: var(--color-text);
  }
  .big {
    margin-top: 8px;
    font-size: 48px;
    line-height: 1.05;
    letter-spacing: -0.045em;
    font-variant-numeric: tabular-nums;
    overflow-wrap: anywhere;
  }
  .sub {
    flex: 1;
    margin-top: 6px;
    font-size: 13px;
    color: var(--color-text);
  }
  .more-links {
    display: flex;
    align-items: center;
    gap: 16px;
    margin-top: 16px;
    font-size: 13px;
    color: var(--color-text);
  }
  .more-links a:hover {
    color: var(--color-ink);
  }
  .from {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* What runs on the left, the record on the right. */
  .main {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(300px, 380px);
    gap: 0 40px;
    align-items: start;
  }
  .main.solo {
    grid-template-columns: minmax(0, 1fr);
  }
  .solo .side {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0 40px;
    align-items: start;
  }
  .solo .side > :last-child {
    grid-column: 1 / -1;
  }
  .history {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(220px, 100%), 1fr));
    gap: 14px 28px;
    margin-bottom: 14px;
    padding: 18px 20px;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
  }
  .cards {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(280px, 100%), 1fr));
    gap: 12px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .quiet-note {
    margin: 0 0 12px;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .quiet-note.tip {
    margin: 10px 0 0;
  }
  .line {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 12px;
    min-height: 54px;
    padding: 8px 18px;
  }
  .txt {
    flex: 1 1 140px;
    min-width: 0;
  }
  .txt small {
    display: block;
    font-size: 12px;
    color: var(--color-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .empty.plain {
    padding: 0;
  }
  .access {
    display: grid;
    gap: 12px;
    justify-items: start;
    padding: 16px 18px;
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
  }
  /* The second copy: two machines side by side, the second one filled once copied. */
  .copy {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: center;
    gap: 10px 18px;
    padding: 14px 18px 14px 15px;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    border-left: 3px solid var(--color-line-strong);
    background: var(--color-surface);
  }
  .copy.on {
    border-left-color: var(--color-ok);
  }
  .copy .txt {
    font-size: 13.5px;
    color: var(--color-text);
  }
  .disks {
    display: inline-flex;
    gap: 6px;
  }
  .disk {
    width: 22px;
    height: 30px;
    border-radius: 5px;
    border: 1.5px dashed var(--color-muted);
  }
  .disk.held {
    border: 1.5px solid var(--color-ink);
    background: var(--color-ink);
  }
  .disk.making {
    border: 1.5px solid var(--color-ink);
    background: repeating-linear-gradient(135deg, var(--color-ink) 0 3px, transparent 3px 7px);
  }
  .copy-act {
    grid-column: 2 / -1;
    display: grid;
    gap: 8px;
    justify-items: start;
  }
  .cost {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  /* A port: its number on the cell's address, where it leads, how it stands. */
  .port {
    display: grid;
    grid-template-columns: minmax(150px, auto) minmax(0, 1fr) auto;
    align-items: center;
    gap: 6px 18px;
    padding: 12px 18px 12px 15px;
    border-left: 3px solid transparent;
  }
  .port.ok {
    border-left-color: var(--color-ok);
  }
  .port.warn {
    border-left-color: var(--color-warn-edge);
    background: color-mix(in srgb, var(--color-warn-bg) 45%, transparent);
  }
  .plug {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--color-muted);
  }
  .num {
    font-family: var(--font-mono);
    font-size: 20px;
    font-weight: 600;
    letter-spacing: -0.02em;
    font-variant-numeric: tabular-nums;
    color: var(--color-ink);
  }
  .num.inner {
    font-size: 14px;
    font-weight: 500;
    color: var(--color-text);
  }
  .closing .num {
    color: var(--color-muted);
    text-decoration: line-through;
  }
  .where {
    display: inline-flex;
    align-items: center;
    gap: 10px;
    justify-self: end;
  }
  .addr {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 26px;
    padding: 0 10px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-chip);
    background: var(--color-surface);
    color: var(--color-ink);
    font-family: var(--font-mono);
    font-size: 12.5px;
    cursor: copy;
  }
  .addr:hover {
    border-color: var(--color-line-strong);
  }
  .why {
    grid-column: 2 / -1;
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .why::first-letter {
    text-transform: uppercase;
  }
  .warn .why {
    color: var(--color-warn-text);
  }
  .raw {
    grid-column: 2 / -1;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .raw summary {
    cursor: pointer;
    width: max-content;
  }
  .raw dl {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: 2px 12px;
    margin: 6px 0 0;
  }
  .raw dd {
    margin: 0;
    font-family: var(--font-mono);
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .muted {
    color: var(--color-muted);
  }
  .x {
    display: inline-grid;
    place-items: center;
    width: 28px;
    height: 28px;
    border: 0;
    border-radius: var(--radius-control);
    background: none;
    color: var(--color-muted);
  }
  .x:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  .drafted,
  .add {
    justify-self: stretch;
  }
  .add {
    display: grid;
    gap: 12px;
    padding: 16px 18px;
    border: 1px dashed var(--color-line-strong);
    border-radius: var(--radius-panel);
  }
  .add h3 {
    margin: 0;
    font-size: 14px;
    font-weight: 500;
  }
  .add > :global(.btn) {
    justify-self: start;
  }
  .pair {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    align-items: start;
    gap: 12px;
  }
  summary {
    font-size: 13px;
    color: var(--color-text);
    cursor: pointer;
  }
  details[open] summary {
    margin-bottom: 12px;
  }
  details .hint {
    margin-top: 10px;
  }
  .route {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    margin: 0;
    padding: 12px 14px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    font-family: var(--font-mono);
    font-size: 13px;
    color: var(--color-text);
  }
  .route b {
    font-weight: 600;
    color: var(--color-ink);
  }
  @media (max-width: 640px) {
    .port {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .port .txt {
      grid-row: 2;
      grid-column: 1 / -1;
    }
    .port .where {
      grid-row: 3;
      grid-column: 1 / -1;
      justify-self: start;
    }
    .why {
      grid-column: 1 / -1;
    }
  }
  .hint {
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  p.hint.sec {
    margin-top: 48px;
  }
  .sure {
    display: inline-flex;
    gap: 6px;
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }
  .form {
    display: grid;
    gap: 14px;
    justify-items: start;
  }
  .form .field {
    justify-self: stretch;
  }
  .picks {
    display: grid;
    justify-self: stretch;
    margin: 0;
    padding: 0;
    border: 0;
  }
  .pick {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 10px 12px;
    border-radius: var(--radius-control);
    cursor: pointer;
  }
  .pick span {
    flex: 1;
  }
  .pick.on {
    background: var(--color-agent-wash);
  }
  .pick input {
    margin: 0;
    accent-color: var(--color-agent);
  }
  @media (max-width: 1020px) {
    .main {
      grid-template-columns: minmax(0, 1fr);
    }
  }
  @media (max-width: 860px) {
    .hero {
      grid-template-columns: auto minmax(0, 1fr);
    }
    .acts {
      grid-column: 1 / -1;
      justify-content: start;
    }
    h1 {
      font-size: 34px;
    }
    .solo .side {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
