<script lang="ts">
  // Every change of the cell: what waits for a decision on top, then the
  // change log with who asked, who decided and how it ended; one change
  // opens as its own page under /changes/<name>. Export gives the shown
  // rows of the log as CSV.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { backupOf, checkLine, deciders, checkState, ended, groupsOf, headline, onFail, open as underWay, people, reading, safety, trail, type Change } from "../lib/change";
  import { csv, download } from "../lib/csv";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { plural } from "../lib/text";
  import { ago, byDay, clock24, lastDays } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Slip from "./Slip.svelte";

  type App = components["schemas"]["App"];

  let { open, admin }: { open?: string; admin: boolean } = $props();
  let changes = $state<Change[] | null>(null);
  let apps = $state<App[]>([]);
  let titles = $state<Map<string, string>>(new Map());
  let failed = $state("");
  let filter = $state<"all" | "people" | "agents" | "not">("all");

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(Promise.all([api.GET("/v0/changes"), api.GET("/v0/apps"), api.GET("/v0/catalog")]));
      if (answer === STALE) return;
      const [c, a, k] = answer;
      changes = must(c).sort((x, y) => y.createdAt.localeCompare(x.createdAt));
      apps = must(a);
      // cell-mail is the own mail server, whose store a restore brings back (E-276).
      titles = new Map([["cell-mail", "Mailboxes"], ...must(k).map((e) => [e.name, e.title] as const), ...apps.map((x) => [x.name, x.title || x.name] as const)]);
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }

  // Live events reload at once (a burst counts once); the poll covers a
  // stream that is away.
  $effect(() => {
    load();
    const t = setInterval(load, 15000);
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
      clearInterval(t);
      clearTimeout(soon);
      stop();
    };
  });

  const title = (app: string) => titles.get(app) ?? app;
  const byName = $derived(new Map(apps.map((a) => [a.name, a])));
  const by = (c: Change) => (c.requester.kind === "Agent" ? "agent" : c.requester.kind === "Operator" ? "operator" : "person");
  const who = (c: Change) => (c.requester.kind === "Agent" ? `${c.requester.name.replace(/^./, (x) => x.toUpperCase())} agent` : c.requester.kind === "Operator" ? "Operator" : c.requester.name);
  const tone = (c: Change) => tagTone(ended(c).tone);
  const MONTH = 30;
  const full = (iso: string) => new Date(iso).toLocaleString([], { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });

  let waiting = $derived((changes ?? []).filter((c) => c.phase === "WaitingForApproval"));
  let log = $derived((changes ?? []).filter((c) => c.phase !== "WaitingForApproval"));
  const filters = [
    ["all", "All"],
    ["people", "By people"],
    ["agents", "By agents"],
    ["not", "Not applied"],
  ] as const;
  let filtered = $derived(
    log.filter((c) =>
      filter === "people" ? c.requester.kind === "Human"
      : filter === "agents" ? c.requester.kind === "Agent"
      : filter === "not" ? ["Rejected", "RolledBack", "Failed"].includes(c.phase)
      : true,
    ),
  );
  // A day picked in the chart narrows the log to that day; the chart keeps the month.
  let picked = $state("");
  let shown = $derived(picked ? filtered.filter((c) => new Date(c.createdAt).toDateString() === picked) : filtered);

  // The month as stacked bars, one per day, scaled to the busiest day; bottom up: applied, failed, declined, under way.
  const TONES = [
    ["ok", "applied"],
    ["bad", "failed or rolled back"],
    ["none", "declined"],
    ["wait", "under way"],
  ] as const;
  type Tone = (typeof TONES)[number][0];
  const tally = (list: Change[]) => {
    const n: Record<Tone, number> = { ok: 0, bad: 0, none: 0, wait: 0 };
    for (const c of list) n[ended(c).tone]++;
    return n;
  };
  let month = $derived(lastDays(filtered, (c) => c.createdAt, MONTH).map((d) => ({ ...d, n: tally(d.items) })));
  // The totals count the chart's days, so every change counted has its bar.
  let recent = $derived(month.flatMap((d) => d.items));
  let totals = $derived(tally(recent));
  let peak = $derived(Math.max(1, ...month.map((d) => d.items.length)));
  let hover = $state("");
  const spell = (d: (typeof month)[number]) =>
    d.items.length ? `${d.day}: ${plural(d.items.length, "change")}, ${TONES.filter(([t]) => d.n[t]).map(([t, l]) => `${d.n[t]} ${l}`).join(", ")}` : `${d.day}: no change`;
  let readout = $derived.by(() => {
    const d = month.find((x) => x.key === (hover || picked));
    if (d) return spell(d);
    const done = recent.length - totals.wait;
    return recent.length ? `${plural(recent.length, "change")} in ${MONTH} days${done ? `, ${Math.round((totals.ok / done) * 100)}% applied` : ""}` : `No change in ${MONTH} days`;
  });
  const tick = (key: string) => new Date(key).toLocaleDateString([], { day: "numeric", month: "short" });

  let lede = $derived.by(() => {
    if (!changes) return "";
    const month = changes.filter((c) => Date.now() - new Date(c.createdAt).getTime() < 30 * 86400_000).length;
    const running = changes.filter((c) => underWay(c) && c.phase !== "WaitingForApproval").length;
    const wait = waiting.length ? `${waiting.length === 1 ? "One waits" : `${waiting.length} wait`} for a decision from ${deciders(waiting)}` : "Nothing waits for a decision";
    return `${wait}${running ? `, ${running} under way` : ""}. ${plural(month, "change")} in the last 30 days.`;
  });

  function exportCsv() {
    const body = csv([
      ["change", "app", "action", "what", "requester", "decided by", "decision", "risk", "asked", "finished", "ended", "reason"],
      ...shown.map((c) => [
        c.name, c.app, c.action, headline(c, title(c.app)), `${c.requester.kind}:${c.requester.name}`, c.approval.by ?? "",
        c.approval.decision ?? "", c.risk, c.createdAt, c.finishedAt ?? "", ended(c).label, c.reason,
      ]),
    ]);
    download(`changes-${new Date().toISOString().slice(0, 10)}.csv`, body);
  }

  let current = $derived(open === undefined ? undefined : changes?.find((c) => c.name === open));
  let written = $derived(current?.replace ?? current?.patch);
  let patch = $derived(written && Object.keys(written).length ? JSON.stringify(written, null, 2) : "");
  let groups = $derived(current && groupsOf(current));

  // Undo (E-221): a new update that puts back what this one replaced; the
  // console follows it there.
  let undoing = $state(false);
  async function undo(name: string) {
    undoing = true;
    failed = "";
    try {
      const u = must(await api.POST("/v0/changes/{name}/undo", { params: { path: { name } } }));
      history.pushState(null, "", itemPath("/changes", u.name));
      dispatchEvent(new PopStateEvent("popstate"));
      await load();
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    } finally {
      undoing = false;
    }
  }
</script>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

{#if open !== undefined}
  <a class="go back" href="/changes"><span class="flip"><Icon name="right" size={13} stroke={2} /></span>All changes</a>
  {#if current}
    {@const c = current}
    {@const e = ended(c)}
    <header class="page-head">
      <div>
        <h1>{headline(c, title(c.app))}</h1>
        <p>{people(c).replace(/^./, (x) => x.toUpperCase())}{c.approval.at ? `, decided ${ago(c.approval.at)}` : ""}.</p>
        {#if admin && c.action === "update" && c.phase === "Succeeded"}
          <div class="undo"><Button kind="outline" size="sm" disabled={undoing} onclick={() => undo(c.name)}><Icon name="restore" size={14} stroke={2} />Undo this change</Button><small>Puts back what it replaced, with a backup first.</small></div>
        {/if}
      </div>
      <Logo app={byName.get(c.app) ?? { name: c.app }} title={title(c.app)} size={48} />
    </header>

    {#if c.phase === "WaitingForApproval"}
      <section class="sec" aria-labelledby="h-wait">
        <div class="sec-head"><h2 id="h-wait">Waiting for a decision</h2></div>
        <ul class="list">
          {#key c.name}<li><Slip change={c} title={title(c.app)} app={byName.get(c.app)} {admin} ondecided={load} /></li>{/key}
        </ul>
      </section>
    {/if}

    <section class="sec" aria-labelledby="h-state">
      <div class="sec-head">
        <h2 id="h-state">Where it stands</h2>
        <span>{c.finishedAt ? `ended ${ago(c.finishedAt)}` : c.startedAt ? `started ${ago(c.startedAt)}` : `asked ${ago(c.createdAt)}`}</span>
      </div>
      <div class="sheet">
        <ol class="trail" aria-label="Steps">
          {#each trail(c) as s, i (i)}
            <li class={s.state}>
              <span class="mark" aria-hidden="true">{#if s.state === "done"}<Icon name="check" size={12} stroke={2.4} />{:else if s.state === "failed"}<Icon name="x" size={12} stroke={2.4} />{/if}</span>
              {s.step}{s.state === "skipped" ? ": nothing to back up" : ""}
            </li>
          {/each}
        </ol>
        {#if c.checks.length}
          <ul class="checks" aria-label="Checks">
            {#each c.checks as k, i (i)}
              {@const s = checkState(c, k)}
              <li>
                <span>{checkLine(k)}</span>
                <Tag tone={tagTone(s.tone)}>{s.label}</Tag>
                <span class="rd">{reading(k)}{#if k.message}<small>{k.message}</small>{/if}</span>
              </li>
            {/each}
          </ul>
        {/if}
        <dl class="facts">
          <div><dt>State</dt><dd><Tag tone={tone(c)}>{e.label}</Tag></dd></div>
          <div><dt>Risk</dt><dd><Tag tone={c.risk === "low" ? "neutral" : "warn"}>{c.risk} risk</Tag></dd></div>
          <div><dt>What protects it</dt><dd>{safety(c)}</dd></div>
          {#if onFail(c)}<div><dt>If a check fails</dt><dd>{onFail(c)}</dd></div>{/if}
          {#if c.checkedFrom}<div><dt>Checks from</dt><dd>{full(c.checkedFrom)}</dd></div>{/if}
          {#if c.reason}<div><dt>Why</dt><dd>{c.reason}</dd></div>{/if}
          {#if c.approval.reason}<div><dt>Why declined</dt><dd>{c.approval.reason}</dd></div>{/if}
          {#if c.message}<div><dt>Message</dt><dd>{c.message}</dd></div>{/if}
          {#if c.action === "restore"}<div><dt>Brings back</dt><dd class="mono">{backupOf(c)}</dd></div>{/if}
          {#if groups}<div><dt>Open to</dt><dd>{groups.length ? groups.join(", ") : "everyone"}</dd></div>{/if}
          {#if c.backup}<div><dt>Backup before</dt><dd class:mono={c.backup !== "none"}>{c.backup === "none" ? "nothing to back up" : c.backup}</dd></div>{/if}
          {#if c.restore}<div><dt>Restore</dt><dd class="mono">{c.restore}</dd></div>{/if}
          <div><dt>Asked</dt><dd>{full(c.createdAt)}</dd></div>
          {#if c.finishedAt}<div><dt>Ended</dt><dd>{full(c.finishedAt)}</dd></div>{/if}
          <div><dt>Reference</dt><dd class="mono">{c.name}</dd></div>
        </dl>
        {#if patch}
          <details><summary>{current?.replace ? "Show the whole manifest it writes (a null stays a null)" : "Show the details"}</summary><pre class="mono">{patch}</pre></details>
        {/if}
        {#if c.task && admin}<a class="go" href={itemPath("/agents", c.task)}>How the agent got there<Icon name="right" size={13} stroke={2} /></a>{/if}
      </div>
    </section>
  {:else if changes}
    <p class="empty plain">No change is called {open}. It may be older than the log keeps.</p>
  {:else if !failed}
    <p class="empty plain">Reading the change</p>
  {/if}
{:else if changes}
  <header class="page-head">
    <div>
      <h1>Changes</h1>
      <p>{lede}</p>
    </div>
  </header>

  <section class="sec" aria-labelledby="h-waiting">
    <div class="sec-head">
      <h2 id="h-waiting">Waiting for a decision</h2>
      <span>{waiting.length ? `${waiting.length} for ${deciders(waiting)}, newest first` : ""}</span>
    </div>
    <ul class="list">
      {#each waiting as c (c.name)}
        <!-- keyed by the change: a newer request must not inherit a half-made decision -->
        <li><Slip change={c} title={title(c.app)} app={byName.get(c.app)} {admin} ondecided={load} /></li>
      {:else}
        <li class="empty">Nothing waits for a decision. New requests from people and agents show up here.</li>
      {/each}
    </ul>
  </section>

  <section class="sec" aria-labelledby="h-log">
    <div class="sec-head">
      <h2 id="h-log">Change log</h2>
      <span>{shown.length} of {log.length}</span>
    </div>
    <div class="bar">
      <div class="tabs" role="tablist" aria-label="Which changes">
        {#each filters as [key, label] (key)}
          <button role="tab" aria-selected={filter === key} onclick={() => (filter = key)}>{label}</button>
        {/each}
      </div>
      {#if picked}
        <button class="chip" onclick={() => (picked = "")} title="Show every day">{month.find((d) => d.key === picked)?.day ?? tick(picked)}<Icon name="x" size={12} stroke={2.2} /></button>
      {/if}
      <span class="fill"></span>
      <Button kind="outline" size="sm" onclick={exportCsv} disabled={!shown.length}><Icon name="download" size={14} stroke={2} />Export</Button>
    </div>
    {#if filtered.length}
      <!-- The month at a glance: how many changes ended how, then a bar per day; a bar picks its day for the log. -->
      <div class="pulse">
        <div class="sum">
          {#each TONES as [t, l] (t)}
            <div class="fig {t}" class:zero={!totals[t]}><b>{totals[t]}</b><span><i></i>{l}</span></div>
          {/each}
          <p class="read" aria-live="polite">{readout}</p>
        </div>
        <div class="plot" style="--peak: {peak}">
          <span class="top" aria-hidden="true">{peak}</span>
          {#each month as d (d.key)}
            <button
              class="day"
              class:on={picked === d.key}
              class:dim={picked && picked !== d.key}
              style="--n: {d.items.length}"
              aria-pressed={picked === d.key}
              aria-label={spell(d)}
              disabled={!d.items.length}
              onclick={() => (picked = picked === d.key ? "" : d.key)}
              onpointerenter={() => (hover = d.key)}
              onpointerleave={() => (hover = "")}
              onfocus={() => (hover = d.key)}
              onblur={() => (hover = "")}
            >
              <span class="stack">
                {#each TONES as [t] (t)}{#if d.n[t]}<span class={t} style="flex-grow: {d.n[t]}"></span>{/if}{/each}
              </span>
            </button>
          {/each}
        </div>
        <div class="axis" aria-hidden="true">
          {#each month as d, i (d.key)}<span>{i === MONTH - 1 ? "Today" : (MONTH - 1 - i) % 7 === 0 ? tick(d.key) : ""}</span>{/each}
        </div>
      </div>
    {/if}
    {#if shown.length}
      <ul class="log" aria-labelledby="h-log">
        {#each byDay(shown, (c) => c.createdAt) as g (g.key)}
          {#each g.items as c, i (c.name)}
            <li class:first={i === 0}>
              <a class="row" href={itemPath("/changes", c.name)}>
                <span class="d">{i === 0 ? g.day : ""}</span>
                <time class="mono" datetime={c.createdAt} title={full(c.createdAt)}>{clock24(c.createdAt)}</time>
                <Logo app={byName.get(c.app) ?? { name: c.app }} title={title(c.app)} size={24} />
                <span class="dt">{headline(c, title(c.app))}</span>
                <span class="by {by(c)}"><span aria-hidden="true"></span>{who(c)}</span>
                <span class="how"><Tag tone={tone(c)}>{ended(c).label}</Tag></span>
                <Icon name="right" size={13} stroke={2} />
              </a>
            </li>
          {/each}
        {/each}
      </ul>
    {:else}
      <p class="empty plain">No changes here.</p>
    {/if}
  </section>
{:else if !failed}
  <p class="empty plain">Reading the change log</p>
{/if}

<style>
  .back {
    margin-bottom: 20px;
    font-size: 13px;
  }
  .flip {
    display: inline-flex;
    transform: scaleX(-1);
  }
  .bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 8px;
  }
  .tabs {
    display: flex;
    flex-wrap: wrap;
    gap: 2px;
    padding: 3px;
    border-radius: var(--radius-control);
    background: var(--color-tile);
  }
  .tabs button {
    height: 28px;
    padding: 0 12px;
    border: 0;
    border-radius: calc(var(--radius-control) - 2px);
    background: none;
    color: var(--color-text);
    font-size: 13px;
  }
  .tabs button:hover {
    color: var(--color-ink);
  }
  .tabs [aria-selected="true"] {
    background: var(--color-surface);
    color: var(--color-ink);
    box-shadow: var(--shadow-tab);
  }
  .log {
    margin: 0;
    padding: 0;
    list-style: none;
  }
  /* A ledger: the day stands once, left of its first change; a full line
     parts the days, a hairline the changes of one day. */
  .log li {
    border-top: 1px solid var(--color-hairline);
  }
  .log li.first {
    border-top-color: var(--color-line);
  }
  .log li:last-child {
    border-bottom: 1px solid var(--color-line);
  }
  .d {
    flex: none;
    width: 104px;
    font-weight: 500;
  }
  .how {
    flex: none;
    display: flex;
    justify-content: flex-end;
    width: 96px;
  }
  .fill {
    flex: 1;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 28px;
    padding: 0 8px 0 11px;
    border: 1px solid var(--color-chip-line);
    border-radius: 999px;
    background: var(--color-surface);
    color: var(--color-ink);
    font-size: 12.5px;
  }
  .chip :global(svg) {
    color: var(--color-muted);
  }
  /* The month: four figures with one color each, then a bar per day scaled
     to the busiest day, stacked bottom up in the same colors. */
  .pulse {
    display: grid;
    gap: 14px;
    margin: 6px 0 14px;
    padding: 18px 20px 14px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
    --ok: var(--color-ok-dot);
    --bad: var(--color-warn);
    --none: var(--color-operator);
  }
  .sum {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-end;
    gap: 10px 36px;
  }
  .fig {
    display: grid;
    gap: 2px;
  }
  .fig b {
    font-size: 26px;
    font-weight: 600;
    line-height: 1.1;
    letter-spacing: -0.02em;
    font-variant-numeric: tabular-nums;
    color: var(--color-ink);
  }
  .fig.zero b {
    color: var(--color-muted);
  }
  .fig span {
    display: inline-flex;
    align-items: center;
    gap: 7px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .fig i,
  .stack span {
    background: var(--c);
  }
  .fig i {
    width: 8px;
    height: 8px;
    border-radius: 2px;
  }
  .ok {
    --c: var(--ok);
  }
  .bad {
    --c: var(--bad);
  }
  .none {
    --c: var(--none);
  }
  .wait {
    --c: transparent;
  }
  .fig.wait i,
  .stack .wait {
    box-shadow: inset 0 0 0 1.5px var(--color-line-strong);
  }
  .read {
    flex: 1 1 220px;
    margin: 0;
    text-align: right;
    font-size: 12.5px;
    color: var(--color-text);
    font-variant-numeric: tabular-nums;
  }
  .plot {
    position: relative;
    display: grid;
    grid-template-columns: repeat(30, 1fr);
    align-items: end;
    gap: 3px;
    height: 112px;
    padding-top: 14px;
    border-top: 1px dashed var(--color-hairline);
    border-bottom: 1px solid var(--color-line);
  }
  .top {
    position: absolute;
    top: 2px;
    right: 0;
    font-size: 10.5px;
    color: var(--color-muted);
    font-variant-numeric: tabular-nums;
    line-height: 1;
    transform: translateY(-100%);
  }
  .day {
    display: flex;
    align-items: flex-end;
    justify-content: center;
    height: 100%;
    padding: 0;
    border: 0;
    border-radius: 4px 4px 0 0;
    background: none;
    cursor: pointer;
  }
  .day:hover:not(:disabled),
  .day:focus-visible {
    background: var(--color-hairline);
  }
  .day:disabled {
    cursor: default;
  }
  .stack {
    display: flex;
    flex-direction: column-reverse;
    gap: 1px;
    width: min(100%, 18px);
    height: max(6px, calc(var(--n) / var(--peak) * 100%));
    border-radius: 3px 3px 1px 1px;
    overflow: hidden;
    transition: opacity 0.15s;
  }
  .day:disabled .stack {
    height: 3px;
    background: var(--color-track);
    border-radius: 2px;
  }
  .stack span {
    flex-basis: 0;
    min-height: 2px;
  }
  .day.dim .stack {
    opacity: 0.3;
  }
  .day.on {
    background: var(--color-hairline);
  }
  .axis {
    display: grid;
    grid-template-columns: repeat(30, 1fr);
    gap: 3px;
    margin-top: -8px;
    font-size: 11px;
    color: var(--color-muted);
    white-space: nowrap;
  }
  .axis span:last-child {
    direction: rtl;
  }
  .log a {
    display: flex;
    align-items: center;
    gap: 12px;
    height: 46px;
    margin: 0 -10px;
    padding: 0 10px;
    border-radius: var(--radius-control);
    font-size: 13px;
    color: var(--color-ink);
  }
  .log a > :global(svg) {
    flex: none;
    color: var(--color-muted);
  }
  .log time {
    flex: none;
    width: 52px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .dt {
    flex: 1;
    min-width: 0;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .by {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    width: 140px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .by span {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-operator);
  }
  .by.agent span {
    background: var(--color-agent);
  }
  .by.person span {
    background: var(--color-ink);
  }
  .empty.plain {
    padding: 0;
  }
  .sheet {
    display: grid;
    gap: 24px;
    padding: 22px 24px;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
  }
  .trail {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .trail li {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 32px;
    padding: 0 12px 0 7px;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-control);
    font-size: 13px;
  }
  .mark {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 18px;
    height: 18px;
    border-radius: 50%;
    border: 1.5px solid var(--color-line-strong);
  }
  .trail .done .mark {
    border-color: var(--color-ok);
    background: var(--color-ok);
    color: var(--color-on-ink);
  }
  .trail .failed {
    border-color: var(--color-warn-edge);
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
  .trail .failed .mark {
    border-color: var(--color-warn);
    background: var(--color-warn);
    color: var(--color-on-ink);
  }
  .trail .open,
  .trail .skipped {
    color: var(--color-muted);
  }
  .trail .skipped .mark {
    border-style: dashed;
  }
  /* The checks as a ledger: what, verdict, what the store saw. */
  .checks {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
    border-top: 1px solid var(--color-hairline);
  }
  .checks li {
    display: grid;
    grid-template-columns: minmax(0, 1.2fr) auto minmax(0, 1fr);
    align-items: center;
    gap: 6px 18px;
    padding: 11px 0;
    border-bottom: 1px solid var(--color-hairline);
    font-size: 13.5px;
  }
  .checks .rd {
    color: var(--color-text);
    font-size: 13px;
  }
  .checks small {
    display: block;
    color: var(--color-muted);
    font-size: 12px;
    overflow-wrap: anywhere;
  }
  @media (max-width: 640px) {
    .checks li {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .checks .rd {
      grid-column: 1 / -1;
    }
  }
  .facts {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(min(240px, 100%), 1fr));
    gap: 18px 32px;
    margin: 0;
  }
  .facts dt {
    font-size: 12px;
    color: var(--color-muted);
  }
  .facts dd {
    margin: 4px 0 0;
    font-size: 14px;
    overflow-wrap: anywhere;
  }
  .facts dd.mono {
    font-size: 12.5px;
  }
  details {
    font-size: 13px;
    color: var(--color-text);
  }
  summary {
    cursor: pointer;
  }
  pre {
    margin: 10px 0 0;
    padding: 12px 14px;
    max-height: 320px;
    overflow: auto;
    border-radius: var(--radius-tile);
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 12px;
  }
  @media (max-width: 860px) {
    .by {
      display: none;
    }
    /* On a phone the day stands above its first change, not beside every one. */
    .log a {
      flex-wrap: wrap;
      height: auto;
      min-height: 46px;
      padding-block: 8px;
      row-gap: 6px;
    }
    .d {
      width: 100%;
    }
    .d:empty {
      display: none;
    }
    .how {
      width: auto;
    }
    .sheet {
      padding: 18px;
    }
  }
  .undo {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-top: 12px;
  }
  .undo small {
    color: var(--muted);
    font-size: 12px;
  }
</style>
