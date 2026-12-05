<script lang="ts">
  // The machines of the cell: each one with its load, its apps and its
  // facts, a few key figures, and adding one more (E-44). Shows only what
  // the API delivers.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { healthOf, known, onMachine, told, what, type Health } from "../lib/health";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { itemPath } from "../lib/route";
  import { machineName, plural } from "../lib/text";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import type { IconName } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Spans from "../lib/ui/Spans.svelte";
  import Tile from "../lib/ui/Tile.svelte";
  import UsageChart from "../lib/ui/UsageChart.svelte";
  import ChartActions from "./ChartActions.svelte";
  import { marksOf } from "../lib/audit";
  import { series, spanMs, type Span, type Usage } from "../lib/usage";

  type App = components["schemas"]["App"];
  type Node = components["schemas"]["Node"];
  type Join = components["schemas"]["Join"];
  type Plan = components["schemas"]["RemovalPlan"];
  type Capacity = components["schemas"]["Capacity"];
  type Room = components["schemas"]["Room"];

  let { cell, admin }: { cell: string; admin: boolean } = $props();
  let nodes = $state<Node[] | null>(null);
  let apps = $state<Map<string, App>>(new Map());
  let health = $state<Health | null>(null);
  let failed = $state("");
  let join = $state<Join | null>(null);
  let capacity = $state<Capacity | null>(null);
  let joinError = $state("");
  let joining = $state(false);

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(Promise.all([api.GET("/v0/nodes"), api.GET("/v0/apps"), healthOf(), api.GET("/v0/capacity")]));
      if (answer === STALE) return;
      const [n, a, h, cap] = answer;
      nodes = must(n);
      // The machines show without the room when it fails.
      capacity = cap.data ?? null;
      apps = new Map(must(a).map((x) => [x.name, x]));
      // The machines show without the findings when those fail.
      health = h;
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }

  async function addMachine() {
    if (joining) return;
    joining = true;
    joinError = "";
    try {
      join = must(await api.POST("/v0/nodes/joins"));
    } catch (e) {
      joinError = e instanceof Error ? e.message : String(e);
    } finally {
      joining = false;
    }
  }

  // A machine away for good: the cell moves its apps off it and restores
  // from the last backup what was on it alone (E-229). Irreversible for
  // what no backup holds, so it asks first.
  let confirming = $state("");
  let goneError = $state("");
  const AWAY = 30 * 60_000;
  const canDeclare = (m: Node) => admin && m.role !== "server" && !m.ready && Date.now() - Date.parse(m.since) >= AWAY;
  async function declareGone(name: string) {
    confirming = "";
    goneError = "";
    try {
      must(await api.POST("/v0/nodes/{name}/gone", { params: { path: { name } } }));
      await load();
    } catch (e) {
      goneError = e instanceof Error ? e.message : String(e);
    }
  }

  // What an admin says about a machine (E-350): its site and whether it is
  // trusted. Apps that stay in a site, or hold sensitive data, run by it.
  let describing = $state("");
  let draftSite = $state("");
  let draftTrusted = $state(false);
  let describeError = $state("");
  const sites = $derived([...new Set((nodes ?? []).map((m) => m.site).filter(Boolean))].sort() as string[]);
  function describe(m: Node) {
    describing = m.name;
    draftSite = m.site ?? "";
    draftTrusted = !!m.trusted;
    describeError = "";
  }
  async function saveDescription(name: string) {
    describeError = "";
    try {
      must(await api.PATCH("/v0/nodes/{name}", { params: { path: { name } }, body: { site: draftSite.trim(), trusted: draftTrusted } }));
      describing = "";
      await load();
    } catch (e) {
      describeError = e instanceof Error ? e.message : String(e);
    }
  }

  // Removing a machine that still runs (E-352): the plan first, in plain
  // words, then the cell moves everything off it and lets it go.
  let plan = $state<Plan | null>(null);
  let removeError = $state("");
  const canRemove = (m: Node) => admin && m.role !== "server" && m.ready && !m.gone && !m.leaving;
  async function planRemoval(name: string) {
    removeError = "";
    try {
      plan = must(await api.GET("/v0/nodes/{name}/removal", { params: { path: { name } } }));
    } catch (e) {
      removeError = e instanceof Error ? e.message : String(e);
    }
  }
  async function remove(name: string) {
    removeError = "";
    try {
      must(await api.POST("/v0/nodes/{name}/removal", { params: { path: { name } } }));
      plan = null;
      await load();
    } catch (e) {
      removeError = e instanceof Error ? e.message : String(e);
    }
  }
  async function keep(name: string) {
    removeError = "";
    try {
      must(await api.DELETE("/v0/nodes/{name}/removal", { params: { path: { name } } }));
      await load();
    } catch (e) {
      removeError = e instanceof Error ? e.message : String(e);
    }
  }

  // A bar of the cell's room (E-357): what the pods reserve, filled; the
  // week's peak, a tick; the line the cell should stay under, dashed.
  type Bar = { label: string; icon: IconName; size: number; fill: number; tick?: number; line: number; text: string };
  const bars = $derived.by((): Bar[] => {
    if (!capacity) return [];
    const of = (r: Room, fmt: (v: number) => string, unit = "") =>
      `${fmt(r.reserved)}${unit} reserved${r.peak !== undefined ? `, ${fmt(r.peak)}${unit} at the peak` : ""}, of ${fmt(r.size)}${unit}`;
    const out: Bar[] = [
      { label: "Memory", icon: "mem", size: capacity.memory.size, fill: capacity.memory.reserved, tick: capacity.memory.peak, line: 0.8, text: of(capacity.memory, gb) },
      { label: "Processor", icon: "cpu", size: capacity.cpu.size, fill: capacity.cpu.reserved, tick: capacity.cpu.peak, line: 0.8, text: of(capacity.cpu, num, " cores") },
    ];
    const d = capacity.disk;
    if (d) out.push({ label: "Disk", icon: "disk", size: d.size, fill: d.used, line: 0.75, text: `${gb(d.used)} of ${gb(d.size)} full${d.growth > 2 ** 20 ? `, growing ${gb(d.growth)} a day` : ""}` });
    return out;
  });
  const share = (v: number | undefined, size: number) => (v === undefined || size <= 0 ? 0 : Math.min(100, (100 * v) / size));

  // One copy button per value; the label says which value it copied.
  let copied = $state<{ label: string; text: string } | null>(null);
  async function copy(value: string, label: string) {
    try {
      await navigator.clipboard.writeText(value);
      copied = { label, text: "Copied" };
    } catch {
      copied = { label, text: "Copy failed" };
    }
    setTimeout(() => (copied = null), 1600);
  }

  // Live events reload at once (a burst counts once). Machines are not on
  // the stream: the poll finds them, quickly while a join key is out.
  $effect(() => {
    load();
    const t = setInterval(load, join ? 5000 : 15000);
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

  // What each machine used over the span, read again every minute.
  let span = $state<Span>("24h");
  let history = $state<Map<string, { end: number; usage?: Usage; failed?: string }>>(new Map());
  const names = $derived(nodes?.map((m) => m.name).join(" ") ?? "");
  $effect(() => {
    const list = names ? names.split(" ") : [];
    const range = span;
    let gone = false;
    async function read() {
      const end = Date.now();
      const got = await Promise.all(
        list.map(async (name): Promise<[string, { end: number; usage?: Usage; failed?: string }]> => {
          try {
            return [name, { end, usage: must(await api.GET("/v0/nodes/{name}/usage", { params: { path: { name }, query: { range } } })) }];
          } catch (e) {
            return [name, { end, failed: e instanceof Error ? e.message : String(e) }];
          }
        }),
      );
      if (!gone) history = new Map(got);
    }
    read();
    const t = setInterval(read, 60000);
    return () => {
      gone = true;
      clearInterval(t);
    };
  });

  const gb = (b: number) => {
    const v = b / 2 ** 30;
    return v >= 1000 ? `${(v / 1024).toFixed(2)} TB` : `${v < 10 ? v.toFixed(1) : Math.round(v)} GB`;
  };
  const num = (v: number) => (v < 10 ? v.toFixed(1) : String(Math.round(v)));
  const pct = (used: number | undefined, size: number) => (used === undefined || size === 0 ? undefined : Math.round((100 * used) / size));
  const until = (t: string) => new Date(t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  const short = machineName;
  const title = (name: string) => apps.get(name)?.title || name;
  // The same rule as the overview: not ready, or a disk at 85% or more.
  const look = (m: Node) => !m.ready || (pct(m.diskUsed, m.disk) ?? 0) >= 85 || onMachine(health, m.name).some((f) => f.confirmed);

  // How fast the disk fills, and when it passes Longhorn's line at 75% (E-266).
  function filling(m: Node): string {
    const g = m.diskGrowth;
    if (g === undefined || Math.abs(g) < 1024 ** 2) return g === undefined ? "" : "Disk use steady over the last day.";
    if (g < 0) return `Disk use shrinks by ${gb(-g)} a day.`;
    const left = m.diskUsed === undefined ? undefined : 0.75 * m.disk - m.diskUsed;
    const days = left === undefined || left <= 0 ? undefined : left / g;
    return `Disk grows ${gb(g)} a day` + (days === undefined ? "." : days < 2 ? `, past 75% in about ${Math.max(1, Math.round(days * 24))} hours.` : days < 60 ? `, past 75% in about ${Math.round(days)} days.` : ".");
  }
  const soon = (m: Node) => m.diskGrowth !== undefined && m.diskUsed !== undefined && m.diskGrowth > 0 && (0.75 * m.disk - m.diskUsed) / m.diskGrowth < 7;

  type Meter = { label: string; icon: IconName; p?: number; used: string; all: string };
  const meters = (m: Node): Meter[] => [
    { label: "Processor", icon: "cpu", p: pct(m.cpuUsed, m.cpu), used: m.cpuUsed === undefined ? "" : num(m.cpuUsed), all: `${m.cpu} cores` },
    { label: "Memory", icon: "mem", p: pct(m.memoryUsed, m.memory), used: m.memoryUsed === undefined ? "" : gb(m.memoryUsed), all: gb(m.memory) },
    { label: "Disk", icon: "disk", p: pct(m.diskUsed, m.disk), used: m.diskUsed === undefined ? "" : gb(m.diskUsed), all: gb(m.disk) },
  ];

  let server = $derived(nodes?.find((m) => m.role === "server"));
  let ready = $derived(nodes?.filter((m) => m.ready).length ?? 0);
  let needs = $derived(nodes?.filter(look).length ?? 0);
  let lede = $derived.by(() => {
    if (!nodes) return "";
    if (!nodes.length) return "No machine reports yet.";
    const state = needs ? `${needs === 1 ? "one needs" : `${needs} need`} a look` : nodes.length === 1 ? "ready" : "all ready";
    return `${nodes.length === 1 ? "One machine" : `${nodes.length} machines`}, ${state}. Apps and the console answer at *.${cell}.`;
  });
  let figures = $derived.by(() => {
    if (!nodes) return null;
    const cores = nodes.reduce((s, m) => s + m.cpu, 0);
    const memory = nodes.reduce((s, m) => s + m.memory, 0);
    const measured = nodes.length > 0 && nodes.every((m) => m.cpuUsed !== undefined && m.memoryUsed !== undefined);
    const usedCores = nodes.reduce((s, m) => s + (m.cpuUsed ?? 0), 0);
    const usedMemory = nodes.reduce((s, m) => s + (m.memoryUsed ?? 0), 0);
    const fullest = nodes
      .map((m) => ({ m, p: pct(m.diskUsed, m.disk) }))
      .filter((x) => x.p !== undefined)
      .sort((x, y) => y.p! - x.p!)[0];
    return { cores, memory, measured, usedCores, usedMemory, fullest };
  });
</script>

{#snippet copybox(value: string, label: string)}
  <div class="copy">
    <code class="mono">{value}</code>
    <Button kind="outline" size="sm" aria-label={`Copy ${label}`} onclick={() => copy(value, label)}>
      <Icon name="copy" size={13} stroke={2} />{copied?.label === label ? copied.text : "Copy"}
    </Button>
  </div>
{/snippet}

<header class="page-head">
  <div>
    <h1>Machines</h1>
    {#if lede}<p>{lede}</p>{/if}
  </div>
  <!-- A join key is for admins only (E-63). -->
  {#if admin && nodes}
    <Button kind="outline" size="lg" onclick={addMachine} disabled={joining}><Icon name="plus" size={14} stroke={2} />Add a machine</Button>
  {/if}
</header>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}
{#if joinError}<p class="fail" role="alert">{joinError}</p>{/if}
{#if goneError}<p class="fail" role="alert">{goneError}</p>{/if}
{#if removeError}<p class="fail" role="alert">{removeError}</p>{/if}

{#if capacity}
  <section class="sec" aria-labelledby="h-room">
    <div class="sec-head">
      <h2 id="h-room">Room</h2>
      <span>What the apps reserve and use at their peak, against what the machines have.</span>
    </div>
    <div class="room" class:grow={!capacity.enough}>
      <p class="verdict">{capacity.summary}</p>
      <div class="bars">
        {#each bars as b (b.label)}
          <div class="bar">
            <span class="bl"><Icon name={b.icon} size={12} stroke={2} />{b.label}</span>
            <span class="btrack" aria-hidden="true">
              <span class="bfill" class:hot={b.fill > b.line * b.size || (b.tick ?? 0) > b.line * b.size} style:width="{share(b.fill, b.size)}%"></span>
              {#if b.tick !== undefined}<span class="btick" style:left="{share(b.tick, b.size)}%"></span>{/if}
              <span class="bline" style:left="{b.line * 100}%"></span>
            </span>
            <span class="bt">{b.text}</span>
          </div>
        {/each}
      </div>
      {#if capacity.reasons.length > 1 || capacity.spare}
        <ul class="reasons">
          {#each capacity.reasons.slice(1) as r (r)}<li>{r}</li>{/each}
        </ul>
      {/if}
      {#if !capacity.enough && admin}
        <div><Button size="sm" onclick={addMachine} disabled={joining}><Icon name="plus" size={13} stroke={2} />Add a machine</Button></div>
      {/if}
    </div>
  </section>
{/if}

{#if nodes && figures}
  <section class="sec" aria-labelledby="h-where">
    <div class="sec-head">
      <h2 id="h-where">What runs where</h2>
      <span>Each machine, its load and its apps.</span>
      <span class="end"><Spans bind:value={span} /></span>
    </div>
    <div class="board">
      <div class="map">
        {#each nodes as m (m.name)}
          {@const hot = look(m)}
          <article class="plate" class:look={hot} aria-labelledby="m-{m.name}">
            <header class="ph">
              <Tile icon="server" size={36} />
              <span class="pn">
                <strong id="m-{m.name}">{short(m.name)}</strong>
                <small>{m.role === "server" ? "runs the cell" : "runs apps"}, {plural(m.apps.length, "app")}</small>
              </span>
              {#if m.leaving}<Tag>leaving</Tag>{:else if m.gone}<Tag tone="warn">gone</Tag>{:else if !m.ready}<Tag tone="warn">not ready</Tag>{:else if hot}<Tag tone="warn">needs a look</Tag>{:else}<span class="okdot pulse-ok" role="img" aria-label="ready"></span>{/if}
            </header>

            <div class="said">
              {#if describing === m.name}
                <div class="said-form">
                  <label>
                    <span>Site</span>
                    <input class="mono" list="sites" bind:value={draftSite} placeholder="e.g. frankfurt" maxlength="63" />
                  </label>
                  <label class="check">
                    <input type="checkbox" bind:checked={draftTrusted} />
                    <span>Trusted: we own it or trust its hoster with sensitive data</span>
                  </label>
                  {#if describeError}<p class="said-err" role="alert">{describeError}</p>{/if}
                  <span class="sure">
                    <Button size="sm" onclick={() => saveDescription(m.name)}>Save</Button>
                    <Button kind="plain" size="sm" onclick={() => (describing = "")}>Cancel</Button>
                  </span>
                </div>
              {:else}
                <span class="said-chip"><Icon name="globe" size={12} stroke={2} />{m.site ?? "No site"}</span>
                {#if m.trusted}<span class="said-chip"><Icon name="shield" size={12} stroke={2} />Trusted</span>{/if}
                <span class="said-chip quiet mono">{m.arch}</span>
                {#if admin}<button class="said-edit" onclick={() => describe(m)}>Edit</button>{/if}
                {#if canRemove(m) && plan?.machine !== m.name}<button class="said-edit remove" onclick={() => planRemoval(m.name)}>Remove</button>{/if}
              {/if}
            </div>

            {#if m.leaving}
              <div class="leave">
                {#if m.leaving.stage === "stopping"}
                  <p>Everything moved off. k3s stops on it now, and it leaves the cell in a minute or two. Then you can cancel it at your hoster.</p>
                {:else}
                  <p>
                    Leaving, since <time datetime={m.leaving.since}>{ago(m.leaving.since)}</time>: {m.apps.length
                      ? `${plural(m.apps.length, "app")} still here`
                      : "no app left here"}{m.leaving.data ? `, ${gb(m.leaving.data)} of data still to copy` : ""}.
                  </p>
                  {#if admin}<Button kind="plain" size="sm" onclick={() => keep(m.name)}>Keep this machine</Button>{/if}
                {/if}
              </div>
            {/if}
            {#if plan && plan.machine === m.name}
              <div class="leave plan">
                {#if plan.refusal}
                  <p><strong>It cannot leave yet.</strong> {plan.refusal}.</p>
                  <span class="sure"><Button kind="plain" size="sm" onclick={() => (plan = null)}>Close</Button></span>
                {:else}
                  <p>
                    <strong>Removing {short(m.name)}</strong> takes about {plan.minutes < 90 ? plural(plan.minutes, "minute") : plural(Math.round(plan.minutes / 60), "hour")}{plan.data ? `; ${gb(plan.data)} of data is copied to the other machines` : ""}.
                    Afterwards it holds nothing of the cell.
                  </p>
                  {#if plan.apps.length}
                    <ul class="moves">
                      {#each plan.apps as a (a.name)}
                        <li><strong>{title(a.name)}</strong> moves to {a.to.map(short).join(" or ")}</li>
                      {/each}
                    </ul>
                  {/if}
                  {#if plan.risks.length}
                    <ul class="risks">
                      {#each plan.risks as r (r)}<li>{r}</li>{/each}
                    </ul>
                  {/if}
                  <span class="sure">
                    <Button kind="warn" size="sm" onclick={() => remove(m.name)}>Yes, remove {short(m.name)}</Button>
                    <Button kind="plain" size="sm" onclick={() => (plan = null)}>Cancel</Button>
                  </span>
                {/if}
              </div>
            {/if}
            <div class="meters">
              {#each meters(m) as x (x.label)}
                {@const full = x.p !== undefined && x.p >= 85}
                <div class="meter">
                  <span class="ml">
                    <span><Icon name={x.icon} size={12} stroke={2} />{x.label}</span>
                    {#if x.p === undefined}
                      <span class="mono quiet">{x.all}, not measured</span>
                    {:else}
                      <span class="mono" class:hot={full}>{x.used} of {x.all} <b>{x.p}%</b></span>
                    {/if}
                  </span>
                  <span class="track" class:none={x.p === undefined}><span class:hot={full} style:width="{x.p ?? 0}%"></span></span>
                </div>
              {/each}
            </div>
            {#if filling(m)}<p class="filling" class:soon={soon(m)}><Icon name="disk" size={12} stroke={2} />{filling(m)}</p>{/if}

            {#if history.get(m.name)}
              {@const h = history.get(m.name)!}
              {#if h.usage}
                <div class="history">
                  <UsageChart label="Processor" points={series(h.usage, "cpu")} step={h.usage.step} end={h.end} span={spanMs(span)} max={m.cpu} format={(v) => `${num(v)} cores`} marks={marksOf(h.usage.actions)} />
                  <UsageChart label="Memory" points={series(h.usage, "memory")} step={h.usage.step} end={h.end} span={spanMs(span)} max={m.memory} format={gb} marks={marksOf(h.usage.actions)} />
                  {#if series(h.usage, "disk").length}
                    <UsageChart label="Disk" points={series(h.usage, "disk")} step={h.usage.step} end={h.end} span={spanMs(span)} max={series(h.usage, "diskSize").at(-1)?.v ?? m.disk} format={gb} marks={marksOf(h.usage.actions)} />
                  {/if}
                </div>
                <ChartActions actions={h.usage.actions ?? []} target="node/{m.name}" opens={admin} />
              {:else}
                <p class="quiet-note">No history: {h.failed}</p>
              {/if}
            {/if}

            {#if m.gone}
              <p class="hint">
                Declared gone. Its apps start on the other machines; what was on it alone comes back from the last backup, and what no backup holds starts empty. Should it come back, it takes work again.
              </p>
            {/if}
            {#if canDeclare(m)}
              <div class="hint gone">
                <p>
                  {#if m.gone}
                    If moving an app off it failed, declare it gone again to retry.
                  {:else}
                    If this machine is dead for good, declare it gone: its apps move to the other machines, and what was on it alone comes back from the last backup. What no backup holds is lost.
                  {/if}
                </p>
                {#if confirming === m.name}
                  <span class="sure">
                    <Button kind="warn" size="sm" onclick={() => declareGone(m.name)}>Yes, it is gone</Button>
                    <Button kind="plain" size="sm" onclick={() => (confirming = "")}>Cancel</Button>
                  </span>
                {:else}
                  <Button kind="warn" size="sm" onclick={() => (confirming = m.name)}>{m.gone ? "Declare gone again" : "Machine is gone"}</Button>
                {/if}
              </div>
            {/if}

            {#if m.unmeasured}
              <p class="hint">
                No load from this machine: its collector sends nothing to the cell's store. It starts with the machine; if it does not run, the machine lacks room or cannot reach {server ? short(server.name) : "the server"}.
              </p>
            {/if}

            {#each onMachine(health, m.name) as f (f.id)}
              <p class="hint">
                <strong>{what(f)}</strong>{f.detail ? `: ${f.detail}` : ""}.
                {#if known(f)}Found <time datetime={f.since}>{ago(f.since)}</time>{f.confirmed ? "" : f.severity === "warn" ? (told(f) ? `, ${told(f)}` : "") : ", the platform waits whether it passes"}.{/if}
              </p>
            {/each}

            <div class="apps">
              {#if m.apps.length}
                <ul class="tiles">
                  {#each m.apps as name (name)}
                    <li>
                      <a class="t" href={itemPath("/apps", name)}>
                        <Logo app={apps.get(name) ?? { name }} title={title(name)} size={42} />
                        <small>{title(name)}</small>
                      </a>
                    </li>
                  {/each}
                </ul>
              {:else if !m.system}
                <span class="none">No app runs here yet.</span>
              {/if}
              {#if m.system}<Tag>cell services</Tag>{/if}
            </div>

            <dl class="facts">
              <div><dt>Address</dt><dd class="mono">{m.address}</dd></div>
              <div><dt>System</dt><dd>{m.os}</dd></div>
              <div><dt>Kubernetes</dt><dd class="mono">{m.version}</dd></div>
              <div><dt>Joined</dt><dd><time datetime={m.joined}>{ago(m.joined)}</time></dd></div>
              <div><dt>{m.ready ? "Ready since" : "Not ready since"}</dt><dd><time datetime={m.since}>{ago(m.since)}</time></dd></div>
            </dl>
          </article>
        {:else}
          <p class="empty">No machine reports yet.</p>
        {/each}
      </div>

      <div class="stats">
        <div class="stat">
          <span class="sl"><Icon name="server" size={14} stroke={2} />Machines</span>
          <span class="big"><span>{ready}</span>ready</span>
          <span class="sub" class:hot={ready < nodes.length}>{ready === nodes.length ? `${plural(nodes.length, "machine")} in all` : `${nodes.length - ready} not ready`}</span>
        </div>
        <div class="stat">
          <span class="sl"><Icon name="cpu" size={14} stroke={2} />Processor</span>
          <span class="big"><span>{figures.measured ? num(figures.usedCores) : figures.cores}</span>{figures.measured ? `of ${figures.cores} cores` : "cores"}</span>
          <span class="sub">{figures.measured ? "in use now" : "Not every machine reports its load"}</span>
        </div>
        <div class="stat">
          <span class="sl"><Icon name="mem" size={14} stroke={2} />Memory</span>
          <span class="big"><span>{figures.measured ? gb(figures.usedMemory) : gb(figures.memory)}</span>{figures.measured ? `of ${gb(figures.memory)}` : ""}</span>
          <span class="sub">{figures.measured ? "in use now" : "Not every machine reports its load"}</span>
        </div>
        <div class="stat">
          <span class="sl"><Icon name="disk" size={14} stroke={2} />Fullest disk</span>
          {#if figures.fullest}
            <span class="big"><span>{figures.fullest.p}%</span>full</span>
            <span class="sub" class:hot={figures.fullest.p! >= 85}>on {short(figures.fullest.m.name)}</span>
          {:else}
            <span class="big"><span>none</span></span>
            <span class="sub">No disk measured</span>
          {/if}
        </div>
      </div>
    </div>
  </section>
{:else if !failed}
  <p class="empty plain">Reading the machines</p>
{/if}

<datalist id="sites">{#each sites as s (s)}<option value={s}></option>{/each}</datalist>

{#if join}
  <Drawer title="Add a machine" subtitle="More room for apps, on a machine you choose." onclose={() => (join = null)}>
    <ol class="steps">
      <li>
        <p>Run this as root on an Ubuntu machine (at least 2 GB of memory and 15 GB of free disk) that can reach {server ? short(server.name) : "the cell's server"}. It joins, links up and shows up on this page.</p>
        {@render copybox(join.command, "the command")}
      </li>
      <li>
        <p>Paste this join key when the command asks for it. It works for one machine, until {until(join.expiresAt)}: add machines one after another.</p>
        {@render copybox(join.key, "the join key")}
      </li>
    </ol>
    <div><Button onclick={() => (join = null)}>Done</Button></div>
  </Drawer>
{/if}

<style>
  .room {
    display: grid;
    gap: 16px;
    padding: 20px 22px;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    border-left: 3px solid var(--color-ok);
    background: var(--color-surface);
  }
  .room.grow {
    border-left-color: var(--color-warn);
  }
  .verdict {
    margin: 0;
    font-size: 16px;
    color: var(--color-ink);
  }
  .bars {
    display: grid;
    gap: 12px;
  }
  .bar {
    display: grid;
    grid-template-columns: 110px minmax(120px, 1fr) minmax(0, 1.3fr);
    align-items: center;
    gap: 14px;
    font-size: 12.5px;
  }
  .bl {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--color-text);
  }
  .btrack {
    position: relative;
    height: 8px;
    border-radius: 999px;
    background: var(--color-track);
  }
  .bfill {
    position: absolute;
    inset: 0 auto 0 0;
    border-radius: inherit;
    background: var(--color-ok-dot);
  }
  .bfill.hot {
    background: var(--color-warn);
  }
  .btick {
    position: absolute;
    top: -3px;
    bottom: -3px;
    width: 2px;
    margin-left: -1px;
    background: var(--color-ink);
  }
  .bline {
    position: absolute;
    top: -5px;
    bottom: -5px;
    border-left: 1.5px dashed var(--color-muted);
  }
  .bt {
    color: var(--color-muted);
  }
  .reasons {
    margin: 0;
    padding-left: 18px;
    font-size: 13px;
    color: var(--color-warn-text);
  }
  @media (max-width: 700px) {
    .bar {
      grid-template-columns: 1fr;
      gap: 6px;
    }
  }
  .board {
    margin-top: 4px;
    border-radius: var(--radius-hero);
    border: 1px solid var(--color-line);
    overflow: hidden;
    background: var(--color-surface);
  }
  .map {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(min(360px, 100%), 1fr));
    gap: 22px;
    padding: 28px 24px;
    background-color: var(--color-surface-2);
    background-image: radial-gradient(var(--color-line) 1px, transparent 1.3px);
    background-size: 16px 16px;
  }
  .plate {
    display: flex;
    flex-direction: column;
    gap: 18px;
    min-width: 0;
    padding: 20px 22px;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    box-shadow: 0 0 0 1px var(--color-line), var(--shadow-raised);
  }
  @supports (corner-shape: squircle) {
    .plate {
      border-radius: 40px;
      corner-shape: squircle;
    }
  }
  .plate.look {
    box-shadow: 0 0 0 1px var(--color-warn-edge), var(--shadow-raised);
  }
  .ph {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .pn {
    flex: 1;
    min-width: 0;
  }
  .pn strong,
  .pn small {
    display: block;
  }
  .pn strong {
    font-size: 16px;
    font-weight: 500;
    overflow-wrap: anywhere;
  }
  .pn small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .okdot {
    flex: none;
    width: 9px;
    height: 9px;
    border-radius: 50%;
    background: var(--color-ok);
  }
  .meters {
    display: grid;
    gap: 14px;
  }
  .said {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
    margin-top: -6px;
  }
  .said-chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 3px 9px;
    border-radius: 999px;
    border: 1px solid var(--color-line);
    font-size: 12px;
    color: var(--color-ink);
  }
  .said-chip.quiet {
    color: var(--color-muted);
  }
  .said-edit {
    margin-left: auto;
    padding: 0;
    border: 0;
    background: none;
    font: inherit;
    font-size: 12.5px;
    color: var(--color-muted);
    cursor: pointer;
  }
  .said-edit:hover {
    color: var(--color-ink);
    text-decoration: underline;
  }
  .said-edit.remove {
    margin-left: 12px;
  }
  .leave {
    display: grid;
    gap: 10px;
    justify-items: start;
    padding: 12px 14px;
    border-radius: var(--radius-control);
    border: 1px solid var(--color-line);
    border-left: 3px solid var(--color-ink);
    background: var(--color-surface-2);
    font-size: 13px;
    color: var(--color-text);
  }
  .leave.plan {
    border-left-color: var(--color-warn);
  }
  .leave p {
    margin: 0;
  }
  .moves,
  .risks {
    margin: 0;
    padding-left: 18px;
    display: grid;
    gap: 4px;
  }
  .risks {
    color: var(--color-warn-text);
  }
  .said-form {
    display: grid;
    gap: 10px;
    justify-items: start;
    width: 100%;
    font-size: 13px;
  }
  .said-form label {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--color-text);
  }
  .said-form input:not([type]) {
    font-size: 13px;
    padding: 5px 8px;
    border-radius: var(--radius-control);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    color: var(--color-ink);
  }
  .said-err {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-warn-text);
  }
  .ml {
    display: flex;
    justify-content: space-between;
    gap: 12px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .ml > span:first-child {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .ml .mono {
    font-size: 12px;
    color: var(--color-ink);
    text-align: right;
  }
  .ml .mono b {
    margin-left: 8px;
    font-weight: 400;
    color: var(--color-muted);
  }
  .ml .quiet {
    color: var(--color-muted);
  }
  .ml .hot,
  .ml .hot b {
    color: var(--color-warn-ink);
  }
  .track {
    display: block;
    margin-top: 7px;
    height: 5px;
    border-radius: 999px;
    background: var(--color-track);
    overflow: hidden;
  }
  .track.none {
    background: repeating-linear-gradient(90deg, var(--color-hairline) 0 4px, transparent 4px 8px);
  }
  .track span {
    display: block;
    height: 100%;
    border-radius: inherit;
    background: var(--color-ok-dot);
  }
  .track span.hot {
    background: var(--color-warn);
  }
  .history {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(140px, 1fr));
    gap: 14px 18px;
  }
  .filling {
    display: flex;
    align-items: center;
    gap: 6px;
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .filling.soon {
    color: var(--color-warn-text);
  }
  .quiet-note {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .hint.gone {
    display: grid;
    gap: 10px;
    justify-items: start;
  }
  .hint.gone p {
    margin: 0;
  }
  .sure {
    display: inline-flex;
    gap: 6px;
  }
  .hint {
    margin: 0;
    padding: 10px 12px;
    border-radius: var(--radius-control);
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
    font-size: 13px;
  }
  .apps {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
  }
  .tiles {
    flex: 1 1 100%;
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(72px, 1fr));
    gap: 12px 8px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .t {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 6px;
    min-width: 0;
    padding: 6px 2px;
    border-radius: var(--radius-tile);
  }
  .t:hover {
    background: var(--color-hover);
  }
  .t small {
    max-width: 100%;
    font-size: 11.5px;
    color: var(--color-text);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .none {
    color: var(--color-muted);
    font-size: 13px;
  }
  .facts {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(140px, 1fr));
    gap: 10px 16px;
    margin: auto 0 0;
    padding-top: 16px;
    border-top: 1px solid var(--color-hairline);
  }
  .facts div {
    min-width: 0;
  }
  .facts dt {
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .facts dd {
    margin: 2px 0 0;
    font-size: 13px;
    overflow-wrap: anywhere;
  }
  .facts dd.mono {
    font-size: 12px;
  }
  .stats {
    display: flex;
    flex-wrap: wrap;
    border-top: 1px solid var(--color-hairline);
  }
  .stat {
    flex: 1 1 220px;
    padding: 18px 24px 20px;
    box-shadow: -1px 0 0 var(--color-hairline);
  }
  .sl {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    font-weight: 500;
    color: var(--color-text);
  }
  .big {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 4px 10px;
    margin-top: 4px;
    color: var(--color-text);
  }
  .big span {
    font-size: 48px;
    line-height: 1.05;
    letter-spacing: -0.045em;
    font-variant-numeric: tabular-nums;
    color: var(--color-ink);
  }
  .sub {
    display: block;
    margin-top: 4px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .sub.hot {
    color: var(--color-warn-ink);
  }
  .empty.plain {
    padding: 0;
    margin-top: 32px;
  }
  .steps {
    display: grid;
    gap: 22px;
    margin: 0;
    padding: 0 0 0 20px;
  }
  .steps li::marker {
    color: var(--color-muted);
  }
  .steps p {
    margin: 0 0 10px;
    color: var(--color-text);
  }
  .copy {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 10px 10px 10px 14px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .copy code {
    flex: 1;
    min-width: 0;
    overflow-wrap: anywhere;
    font-size: 13px;
    line-height: 1.5;
  }
  @media (max-width: 860px) {
    .map {
      padding: 18px 14px;
      gap: 16px;
    }
    .plate {
      padding: 18px;
    }
    .copy {
      flex-direction: column;
      align-items: stretch;
    }
  }
</style>
