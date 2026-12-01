<script lang="ts">
  // The evidence of an answer, drawn with the console's own components
  // (E-126). Each block shows what one step of the task read: the API says
  // which operation it was, and the console reads it again with the
  // viewer's rights, once. A chart shows the span that ended at the step;
  // the other blocks show the present and say so.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { checkLine, checkState, ended, headline, reading, type Change } from "../lib/change";
  import { cores, mb, type Pod } from "../lib/container";
  import { appState } from "../lib/home";
  import { lineOf } from "../lib/logtail";
  import { tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { machineName, textOf } from "../lib/text";
  import { ago, clock24, day } from "../lib/time";
  import { series, spanMs, spans, type Span, type Usage } from "../lib/usage";
  import ContainerCard from "../lib/ui/ContainerCard.svelte";
  import EventList from "../lib/ui/EventList.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import type { IconName } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import UsageChart from "../lib/ui/UsageChart.svelte";

  type App = components["schemas"]["App"];
  type Block = NonNullable<components["schemas"]["TaskAnswer"]["blocks"]>[number];
  type Got =
    | { kind: "usage"; usage: Usage; end: number; span: Span; marks: { at: number; label: string }[] }
    | { kind: "app"; app: App }
    | { kind: "pods"; pods: Pod[] }
    | { kind: "log"; lines: string[] }
    | { kind: "events"; events: components["schemas"]["AppEvent"][] }
    | { kind: "change"; change: Change };
  type Shown = { got?: Got; failed?: string; now: boolean; busy: boolean };

  let {
    task,
    blocks,
    title,
    byName,
    onstep,
    onask,
  }: { task: string; blocks: Block[]; title: (app: string) => string; byName: Map<string, App>; onstep: (n: number) => void; onask?: (about: string) => void } = $props();

  // True as the API reads a flag (Go's strconv.ParseBool).
  const yes = (v?: string) => ["1", "t", "T", "TRUE", "true", "True"].includes(v ?? "");
  // A reading again of what the step read; now drops a chart's end.
  async function read(b: Block, now: boolean): Promise<Got> {
    const r = b.read;
    if (!r) throw new Error("The step this block shows is not in the task.");
    const p = r.params;
    const name = p.name ?? "";
    const path = { params: { path: { name } } };
    switch (r.operation) {
      case "appUsage":
      case "nodeUsage": {
        const span = (spans.find((s) => s[0] === p.range)?.[0] ?? "24h") as Span;
        // An empty end is no end: the API read up to the step.
        const at = now ? undefined : p.end || r.at;
        const params = { path: { name }, query: { range: span, ...(at ? { end: at } : {}) } };
        const [u, cs] = await Promise.all([
          r.operation === "appUsage" ? api.GET("/v0/apps/{name}/usage", { params }) : api.GET("/v0/nodes/{name}/usage", { params }),
          r.operation === "appUsage" ? api.GET("/v0/changes", { params: { query: { app: name } } }) : null,
        ]);
        const end = at ? Date.parse(at) : Date.now();
        const from = end - spanMs(span);
        // The changes that started in the span, where they started.
        const marks = (cs ? must(cs) : []).flatMap((c) => {
          const t = Date.parse(c.startedAt ?? "");
          return t >= from && t <= end ? [{ at: t, label: `${headline(c, title(c.app))}, ${ago(c.startedAt)}` }] : [];
        });
        return { kind: "usage", usage: must(u), end, span, marks };
      }
      case "getApp":
        return { kind: "app", app: must(await api.GET("/v0/apps/{name}", path)) };
      case "listPods":
        return { kind: "pods", pods: must(await api.GET("/v0/apps/{name}/pods", path)) };
      case "appLogs": {
        const query = {
          ...(p.pod ? { pod: p.pod } : {}),
          ...(p.container ? { container: p.container } : {}),
          ...(Number(p.tail) > 0 ? { tail: Number(p.tail) } : {}),
          ...(yes(p.previous) ? { previous: true } : {}),
        };
        const text = textOf(await api.GET("/v0/apps/{name}/logs", { params: { path: { name }, query }, parseAs: "text" }));
        return { kind: "log", lines: text.split("\n").filter((l, i, all) => l || i < all.length - 1) };
      }
      case "appEvents":
        return { kind: "events", events: must(await api.GET("/v0/apps/{name}/events", path)) };
      case "getChange":
        return { kind: "change", change: must(await api.GET("/v0/changes/{name}", path)) };
    }
    throw new Error(`This console cannot show ${r.operation} yet.`);
  }

  // Each block is read once per task: a page that reloads its task every
  // few seconds must not read the evidence again.
  let shown = $state<Record<string, Shown>>({});
  const asked = new Set<string>();
  // A follow-up answer may give an id to another step.
  const keyOf = (b: Block) => `${task}/${b.id}/${b.step}`;
  async function load(b: Block, now: boolean) {
    const key = keyOf(b);
    // The data and its label change together, once the new read is there;
    // a failed read keeps the last chart and its toggle.
    const was = shown[key] ?? { now };
    shown[key] = { ...was, failed: undefined, busy: true };
    try {
      shown[key] = { got: await read(b, now), now, busy: false };
    } catch (e) {
      shown[key] = { ...was, failed: e instanceof Error ? e.message : String(e), busy: false };
    }
  }
  $effect(() => {
    for (const b of blocks) {
      if (asked.has(keyOf(b))) continue;
      asked.add(keyOf(b));
      void load(b, false);
    }
  });

  const icons: Record<Block["component"], IconName> = {
    UsageChart: "pulse",
    AppState: "apps",
    Containers: "box",
    LogExcerpt: "logs",
    Events: "server",
    Change: "changes",
  };
  function nameOf(b: Block): string {
    if (b.title) return b.title;
    const p = b.read?.params ?? {};
    switch (b.component) {
      case "UsageChart": {
        const what = b.figure === "memory" ? "Memory" : b.figure === "cpu" ? "Processor" : "Processor and memory";
        return b.read?.operation === "nodeUsage" ? `${what} of ${machineName(p.name ?? "")}` : what;
      }
      case "AppState":
        return `State of ${title(p.name ?? "")}`;
      case "Containers":
        return b.container ? `Container ${b.container}` : "Containers";
      case "LogExcerpt":
        return `Log of ${p.container ?? p.pod ?? title(p.name ?? "")}${yes(p.previous) ? ", the run before" : ""}`;
      case "Events":
        return "What the cluster said";
      case "Change":
        return "The change";
    }
  }

  // A log in short: with find, the lines that have it and two around each;
  // without, the end.
  const AROUND = 2;
  const MOST = 40;
  function excerpt(lines: string[], find: string | undefined): { lines: { n: number; text: string }[]; hits: number } {
    const at = (n: number) => ({ n, text: lines[n] ?? "" });
    const f = find?.toLowerCase();
    const hits = f ? lines.flatMap((l, n) => (l.toLowerCase().includes(f) ? [n] : [])) : [];
    if (!hits.length) return { lines: lines.slice(-30).map((_, i, s) => at(lines.length - s.length + i)), hits: 0 };
    const keep = new Set(hits.flatMap((n) => Array.from({ length: 2 * AROUND + 1 }, (_, k) => n - AROUND + k)).filter((n) => n >= 0 && n < lines.length));
    return { lines: [...keep].sort((a, b) => a - b).slice(-MOST).map(at), hits: hits.length };
  }
  // A line in pieces, the found text marked.
  function pieces(text: string, find: string | undefined): { t: string; hit: boolean }[] {
    if (!find) return [{ t: text, hit: false }];
    const out: { t: string; hit: boolean }[] = [];
    const low = text.toLowerCase();
    const f = find.toLowerCase();
    let i = 0;
    for (let j = low.indexOf(f); j >= 0; j = low.indexOf(f, i)) {
      if (j > i) out.push({ t: text.slice(i, j), hit: false });
      out.push({ t: text.slice(j, j + f.length), hit: true });
      i = j + f.length;
    }
    if (i < text.length) out.push({ t: text.slice(i), hit: false });
    return out;
  }
  // The end of a span: its time, and its day unless today.
  function until(end: number): string {
    const iso = new Date(end).toISOString();
    const d = day(iso);
    return d === "Today" ? clock24(iso) : `${d}, ${clock24(iso)}`;
  }
  const roof = (pts: { v: number }[]) => 1.15 * pts.reduce((m, p) => Math.max(m, p.v), 0) || 1;
  // A chart and a log need the width; the rest pair up.
  const wide = (b: Block) => b.component === "UsageChart" || b.component === "LogExcerpt" || (b.component === "Containers" && !b.container);
  // A block with no partner beside it takes the whole row: no hole.
  const full = $derived.by(() => {
    const out = blocks.map(wide);
    let run = 0;
    out.forEach((w, i) => {
      if (w) run = 0;
      else if (++run % 2 && (i === out.length - 1 || out[i + 1])) out[i] = true;
    });
    return out;
  });
</script>

<div class="blocks" aria-label="What the agent shows">
  {#each blocks as b, i (b.id)}
    {@const s = shown[keyOf(b)]}
    {@const g = s?.got}
    <figure class="block" class:wide={full[i]} aria-busy={!s || s.busy}>
      <figcaption>
        <span class="ic" aria-hidden="true"><Icon name={b.component === "UsageChart" && b.figure ? (b.figure === "memory" ? "mem" : "cpu") : icons[b.component]} size={14} stroke={2} /></span>
        <span class="name">{nameOf(b)}</span>
        {#if g?.kind === "usage"}
          <button
            type="button"
            class="when"
            class:live={s?.now}
            disabled={s?.busy}
            title={s?.now ? "Show the span the agent read" : "Show the span up to now"}
            onclick={() => load(b, !s?.now)}
          >
            <Icon name="clock" size={12} stroke={2} />{s?.now ? "Up to now" : `Until ${until(g.end)}`}
          </button>
        {:else if b.read && b.component !== "UsageChart"}
          <span class="when" title="Read again now; the agent read it at {clock24(b.read.at)}"><span class="dot" aria-hidden="true"></span>Now</span>
        {/if}
        <button type="button" class="step mono" title="The step the agent read this in" onclick={() => onstep(b.step)}>step {b.step}</button>
        {#if onask}<button type="button" class="step" title="Ask the agent about this" onclick={() => onask(`About ${nameOf(b)} (step ${b.step}): `)}>Ask</button>{/if}
      </figcaption>

      {#if s?.failed}
        <p class="failed"><Icon name="alert" size={14} stroke={2} />{s.failed}</p>
      {/if}
      {#if !g}
        {#if !s?.failed}<div class="wait" aria-label="Reading"><span></span><span></span><span></span></div>{/if}
      {:else if g.kind === "usage"}
        {@const cpu = series(g.usage, "cpu")}
        {@const memory = series(g.usage, "memory")}
        <div class="charts">
          {#if b.figure !== "memory"}
            <UsageChart label="Processor" points={cpu} step={g.usage.step} end={g.end} span={spanMs(g.span)} max={roof(cpu)} format={(v) => `${cores(v)} cores`} marks={g.marks} />
          {/if}
          {#if b.figure !== "cpu"}
            <UsageChart label="Memory" points={memory} step={g.usage.step} end={g.end} span={spanMs(g.span)} max={roof(memory)} format={mb} marks={g.marks} />
          {/if}
        </div>
        {#if g.marks.length}
          <ul class="marks">
            {#each g.marks as m, i (i)}<li><span class="flag" aria-hidden="true"></span>{m.label}</li>{/each}
          </ul>
        {/if}
      {:else if g.kind === "app"}
        {@const st = appState(g.app)}
        <div class="app">
          <Logo app={g.app} title={title(g.app.name)} size={36} />
          <span class="id"><strong>{title(g.app.name)}</strong><span class="mono">{g.app.runningVersion || g.app.version}</span></span>
          <Tag tone={tagTone(st.tone)}>{st.label}</Tag>
        </div>
        <ul class="conds">
          {#each g.app.conditions as c (c.type)}
            <li class:bad={c.status === "False"}>
              <Icon name={c.status === "True" ? "check" : c.status === "False" ? "alert" : "clock"} size={13} stroke={2.2} />
              <span class="ct">{c.type}</span>
              {#if c.message}<span class="cm">{c.message}</span>{/if}
            </li>
          {/each}
        </ul>
      {:else if g.kind === "pods"}
        {@const list = g.pods.flatMap((pod) => pod.containers.filter((c) => !b.container || c.name === b.container).map((c) => ({ pod, c })))}
        {#if list.length}
          <ul class="cards">
            {#each list as x (`${x.pod.name}/${x.c.name}`)}<li><ContainerCard pod={x.pod} container={x.c} /></li>{/each}
          </ul>
        {:else}
          <p class="none">{b.container ? `No container ${b.container} runs now.` : "No containers run now."}</p>
        {/if}
      {:else if g.kind === "log"}
        {@const x = excerpt(g.lines, b.find)}
        {#if b.find}
          <p class="found">
            {#if x.hits}<mark>{b.find}</mark> in {x.hits === 1 ? "1 line" : `${x.hits} lines`}{:else}No line has <mark>{b.find}</mark> now; the end of the log{/if}
          </p>
        {/if}
        {#if x.lines.length}
          <div class="log mono">
            {#each x.lines as l, i (l.n)}
              {#if i && l.n !== x.lines[i - 1]!.n + 1}<div class="gap" aria-label="Lines left out"></div>{/if}
              {@const ln = lineOf(l.text)}
              <div class="ln" class:warn={ln.warn}>
                <time>{ln.time}</time><span>{#each pieces(ln.text, b.find) as p, j (j)}{#if p.hit}<mark>{p.t}</mark>{:else}{p.t}{/if}{/each}</span>
              </div>
            {/each}
          </div>
        {:else}
          <p class="none">The log is empty now.</p>
        {/if}
      {:else if g.kind === "events"}
        {@const f = b.find?.toLowerCase()}
        {@const hit = f ? g.events.filter((e) => `${e.reason} ${e.message}`.toLowerCase().includes(f)) : []}
        {#if g.events.length}
          {#if b.find}<p class="found">{#if hit.length}<mark>{b.find}</mark> in {hit.length === 1 ? "1 event" : `${hit.length} events`}{:else}No event has <mark>{b.find}</mark> now{/if}</p>{/if}
          <EventList events={(hit.length ? hit : g.events).slice(0, 8)} label={nameOf(b)} />
        {:else}
          <p class="none">The cluster has nothing to say about it now.</p>
        {/if}
      {:else if g.kind === "change"}
        {@const c = g.change}
        {@const e = ended(c)}
        <a class="change" href={itemPath("/changes", c.name)}>
          <Logo app={byName.get(c.app) ?? { name: c.app }} title={title(c.app)} size={28} />
          <span class="ct">{headline(c, title(c.app))}</span>
          <Tag tone={tagTone(e.tone)}>{e.label}</Tag>
          <Icon name="right" size={14} stroke={2} />
        </a>
        {#if c.checks?.length}
          <ul class="checks">
            {#each c.checks as k, i (i)}
              {@const ks = checkState(c, k)}
              <li>
                <span>{checkLine(k)}</span>
                {#if reading(k)}<span class="mono">{reading(k)}</span>{/if}
                <Tag tone={tagTone(ks.tone)}>{ks.label}</Tag>
              </li>
            {/each}
          </ul>
        {/if}
      {/if}
    </figure>
  {/each}
</div>

<style>
  .blocks {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 300px), 1fr));
    gap: 12px;
    margin: 18px 0 4px;
  }
  .block {
    display: grid;
    gap: 14px;
    align-content: start;
    min-width: 0;
    margin: 0;
    padding: 14px 16px 16px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
    animation: rise 0.32s ease both;
  }
  .block.wide {
    grid-column: 1 / -1;
  }
  @keyframes rise {
    from {
      opacity: 0;
      transform: translateY(4px);
    }
  }
  figcaption {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    font-size: 13px;
  }
  .ic {
    display: grid;
    place-items: center;
    flex: none;
    width: 24px;
    height: 24px;
    border-radius: 7px;
    background: var(--color-agent-wash);
    color: var(--color-agent);
  }
  .name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-weight: 500;
    color: var(--color-ink);
  }
  .when,
  .step {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 22px;
    padding: 0 8px;
    border: 0;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    color: var(--color-text);
    font: inherit;
    font-size: 11.5px;
    white-space: nowrap;
  }
  button.when,
  .step {
    cursor: pointer;
  }
  button.when:hover:not(:disabled),
  .step:hover {
    color: var(--color-ink);
    background: var(--color-hover);
    box-shadow: inset 0 0 0 1px var(--color-line-strong);
  }
  button.when.live {
    color: var(--color-ok);
  }
  .when .dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-ok);
  }
  .step {
    font-family: var(--font-mono);
    color: var(--color-agent);
  }
  .failed {
    display: flex;
    align-items: baseline;
    gap: 8px;
    margin: 0;
    font-size: 13px;
    color: var(--color-warn-ink);
  }
  .none,
  .found {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  mark {
    padding: 0 2px;
    border-radius: 3px;
    background: color-mix(in srgb, var(--color-agent) 28%, transparent);
    color: var(--color-ink);
  }
  .wait {
    display: flex;
    gap: 6px;
    height: 52px;
    align-items: end;
  }
  .wait span {
    flex: 1;
    height: 100%;
    border-radius: 6px;
    background: linear-gradient(90deg, var(--color-tile), var(--color-hover), var(--color-tile)) 0 0 / 200% 100%;
    animation: sheen 1.4s ease-in-out infinite;
  }
  .wait span:nth-child(2) {
    height: 70%;
  }
  .wait span:nth-child(3) {
    height: 40%;
  }
  @keyframes sheen {
    to {
      background-position: -200% 0;
    }
  }
  .charts {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 240px), 1fr));
    gap: 14px 22px;
  }
  .marks {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 14px;
    margin: -4px 0 0;
    padding: 0;
    list-style: none;
    font-size: 12px;
    color: var(--color-text);
  }
  .marks li {
    display: inline-flex;
    align-items: center;
    gap: 7px;
  }
  .flag {
    width: 6px;
    height: 6px;
    border-radius: 1.5px;
    background: var(--color-agent);
    transform: rotate(45deg);
  }
  .app {
    display: flex;
    align-items: center;
    gap: 12px;
    min-width: 0;
  }
  .app .id {
    flex: 1;
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .app strong {
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .app .mono {
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .conds,
  .checks,
  .cards {
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .conds {
    display: grid;
    gap: 6px;
    padding-top: 12px;
    border-top: 1px solid var(--color-hairline);
    font-size: 12.5px;
  }
  .conds li {
    display: grid;
    grid-template-columns: auto auto minmax(0, 1fr);
    align-items: baseline;
    gap: 8px;
    color: var(--color-ok);
  }
  .conds li.bad {
    color: var(--color-warn-ink);
  }
  .ct {
    color: var(--color-ink);
  }
  .cm {
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .cards {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(min(100%, 280px), 1fr));
    gap: 10px;
  }
  .log {
    max-height: 340px;
    padding: 8px 0;
    overflow: auto;
    border-radius: var(--radius-tile);
    background: var(--color-bg);
    box-shadow: inset 0 0 0 1px var(--color-line);
    font-size: 12px;
    line-height: 1.65;
  }
  .ln {
    display: grid;
    grid-template-columns: 76px minmax(0, 1fr);
    padding-right: 14px;
  }
  .ln time {
    padding-left: 12px;
    color: var(--color-muted);
    user-select: none;
  }
  .ln span {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    color: var(--color-ink);
  }
  .ln.warn {
    background: color-mix(in srgb, var(--color-warn-bg) 55%, transparent);
    box-shadow: inset 2px 0 0 var(--color-warn);
  }
  .ln.warn span {
    color: var(--color-warn-text);
  }
  .gap {
    height: 1px;
    margin: 6px 12px;
    background: repeating-linear-gradient(90deg, var(--color-line-strong) 0 3px, transparent 3px 7px);
  }
  .change {
    display: flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
    color: var(--color-muted);
    text-decoration: none;
  }
  .change .ct {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: 14px;
  }
  .change:hover .ct {
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  .checks {
    display: grid;
    gap: 6px;
    padding-top: 12px;
    border-top: 1px solid var(--color-hairline);
    font-size: 12.5px;
  }
  .checks li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 10px;
    color: var(--color-ink);
  }
  .checks li .mono {
    flex: 1;
    color: var(--color-muted);
    font-size: 11.5px;
  }
  /* On a phone a title wraps instead of losing its end, and a check's
     reading goes under its line. */
  @media (max-width: 720px) {
    /* A narrow block puts its time and step under the name. */
    figcaption {
      flex-wrap: wrap;
    }
    .name {
      flex-basis: 140px;
      white-space: normal;
    }
    .checks li > span:first-child {
      flex-basis: 100%;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .block,
    .wait span {
      animation: none;
    }
  }
</style>
