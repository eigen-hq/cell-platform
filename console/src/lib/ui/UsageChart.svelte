<script lang="ts">
  // One figure over a span as a line (E-87): the axis runs from 0 to max,
  // a gap in the figures is a gap in the line. Pointer or arrow keys read
  // one point. Marks are moments on the span, such as the changes that ran.
  // A second figure (also) runs as a thin line on the same axis, such as the
  // probe inside the cell next to the public one; warn draws it as needing
  // a look.
  let {
    label,
    points,
    step,
    end,
    span,
    max,
    format,
    marks = [],
    also,
    lowest = false,
  }: {
    label: string;
    points: { at: string; v: number }[];
    step: number; // seconds between points
    end: number; // ms, the right edge
    span: number; // ms
    max: number;
    format: (v: number) => string;
    marks?: { at: number; label: string; tone?: "agent" | "warn" | "plain" }[];
    also?: { label: string; points: { at: string; v: number }[]; warn?: boolean };
    lowest?: boolean; // the head names the lowest point, not the peak (availability)
  } = $props();

  const H = 52;
  let w = $state(0);
  let pick = $state<number | null>(null);

  type Pt = { at: string; v: number; t: number; x: number; y: number };
  const place = (points: { at: string; v: number }[]) =>
    points.map((p): Pt => {
      const t = Date.parse(p.at);
      return { ...p, t, x: (w * (t - (end - span))) / span, y: H - 1 - ((H - 3) * Math.min(p.v, max)) / (max || 1) };
    });
  // A pause of more than one and a half steps breaks the line.
  const split = (pts: Pt[]) => {
    const out: Pt[][] = [];
    let run: Pt[] = [];
    for (const p of pts) {
      const prev = run[run.length - 1];
      if (!prev || p.t - prev.t > 1500 * step) out.push((run = []));
      run.push(p);
    }
    return out;
  };
  const xy = (p: Pt) => `${p.x.toFixed(1)} ${p.y.toFixed(1)}`;
  const path = (runs: Pt[][]) => runs.map((r) => r.map((p, k) => `${k ? "L" : "M"}${xy(p)}`).join("")).join("");
  const pts = $derived(place(points));
  const runs = $derived(split(pts));
  const line = $derived(path(runs));
  const apts = $derived(place(also?.points ?? []));
  const second = $derived(path(split(apts)));
  // Without a figure of its own, say the public probe failing all along,
  // the chart reads the second.
  const onAlso = $derived(!pts.length && apts.length > 0);
  const base = $derived(onAlso ? apts : pts);
  const area = $derived(runs.map((r) => `M${r[0]!.x.toFixed(1)} ${H - 1}${r.map((p) => `L${xy(p)}`).join("")}L${r[r.length - 1]!.x.toFixed(1)} ${H - 1}Z`).join(""));
  const peak = $derived(lowest ? base.reduce((m, p) => Math.min(m, p.v), Infinity) : base.reduce((m, p) => Math.max(m, p.v), 0));
  const top = $derived(lowest ? "lowest" : "peak");
  const last = $derived(base[base.length - 1]);
  const which = $derived(onAlso ? `${also?.label} ` : "");
  // What can be picked: every time either figure was measured.
  type Tick = { at: string; x: number; main?: Pt; second?: Pt };
  const ticks = $derived.by(() => {
    const by = new Map<string, Tick>();
    for (const p of pts) by.set(p.at, { at: p.at, x: p.x, main: p });
    for (const p of apts) {
      const t = by.get(p.at);
      if (t) t.second = p;
      else by.set(p.at, { at: p.at, x: p.x, second: p });
    }
    return [...by.values()].sort((a, b) => a.x - b.x);
  });
  const sel = $derived(pick === null ? undefined : ticks[pick]);
  const dot = $derived(sel?.main ?? sel?.second);
  const read = (t: Tick) => [t.main && format(t.main.v), t.second && `${also?.label} ${format(t.second.v)}`].filter(Boolean).join(" · ");

  const when = (iso: string) =>
    new Date(iso).toLocaleString([], span > 864e5 ? { weekday: "short", hour: "2-digit", minute: "2-digit" } : { hour: "2-digit", minute: "2-digit" });

  function near(e: PointerEvent) {
    const x = e.clientX - (e.currentTarget as HTMLElement).getBoundingClientRect().left;
    let best: number | null = null;
    ticks.forEach((p, i) => (best === null || Math.abs(p.x - x) < Math.abs(ticks[best]!.x - x)) && (best = i));
    pick = best;
  }
  function keys(e: KeyboardEvent) {
    if (!ticks.length) return;
    const n = ticks.length - 1;
    const to = { ArrowLeft: (pick ?? n + 1) - 1, ArrowRight: (pick ?? -1) + 1, Home: 0, End: n }[e.key];
    if (to === undefined) return;
    e.preventDefault();
    pick = Math.max(0, Math.min(n, to));
  }
  const summary = $derived(last ? `${label}: ${top} ${format(peak)}, last ${format(last.v)}` : `${label}: no figures`);
</script>

<div class="chart">
  <p class="head">
    <span>{label}{#if also}<span class="key"><i class:warn={also.warn}></i>{also.label}</span>{/if}</span>
    {#if sel}
      <span class="mono"><b>{read(sel)}</b> {when(sel.at)}</span>
    {:else if last}
      <span class="mono">{top} {which}<b>{format(peak)}</b></span>
    {/if}
  </p>
  <div
    class="plot"
    bind:clientWidth={w}
    role="slider"
    aria-label={summary}
    aria-valuemin={0}
    aria-valuemax={Math.max(0, ticks.length - 1)}
    aria-valuenow={pick ?? Math.max(0, ticks.length - 1)}
    aria-valuetext={sel ? `${read(sel)} at ${when(sel.at)}` : summary}
    tabindex="0"
    onpointermove={near}
    onpointerleave={() => (pick = null)}
    onkeydown={keys}
    onblur={() => (pick = null)}
  >
    {#if w && (base.length || marks.length)}
      <svg width={w} height={H} aria-hidden="true">
        <line class="grid" x1="0" x2={w} y1="0.5" y2="0.5" />
        <line class="grid" x1="0" x2={w} y1={H - 0.5} y2={H - 0.5} />
        {#each marks as m, i (i)}
          {@const x = (w * (m.at - (end - span))) / span}
          <g class="m {m.tone ?? 'agent'}">
            <line class="mark" x1={x} x2={x} y1="4" y2={H} />
            <rect class="flag" x={x - 3} y="0" width="6" height="6" rx="1.5" transform="rotate(45 {x} 3)" />
          </g>
        {/each}
        <path class="area" d={area} />
        <path class="line" d={line} />
        {#if second}<path class="also" class:warn={also?.warn} d={second} />{/if}
        {#if sel && dot}
          <line class="cross" x1={sel.x} x2={sel.x} y1="0" y2={H} />
          <circle class="dot" cx={sel.x} cy={dot.y} r="4" />
        {/if}
      </svg>
      {#if !base.length}<span class="none over">No figures in this span yet.</span>{/if}
    {:else if w}
      <span class="none">No figures in this span yet.</span>
    {/if}
  </div>
</div>

<style>
  .chart {
    min-width: 0;
  }
  .head {
    display: flex;
    justify-content: space-between;
    gap: 8px;
    margin: 0 0 6px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .key {
    margin-left: 10px;
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .key i {
    display: inline-block;
    width: 12px;
    margin-right: 5px;
    vertical-align: middle;
    border-top: 1.25px dashed var(--color-muted);
  }
  .key i.warn {
    border-top: 1.5px solid var(--color-warn);
  }
  .head .mono {
    font-size: 12px;
    color: var(--color-muted);
    white-space: nowrap;
  }
  .head b {
    font-weight: 500;
    color: var(--color-ink);
  }
  .plot {
    position: relative;
    height: 52px;
    border-radius: 4px;
    outline-offset: 3px;
    touch-action: pan-y;
  }
  svg {
    display: block;
    overflow: visible;
  }
  .grid {
    stroke: var(--color-hairline);
    stroke-width: 1;
  }
  .area {
    fill: color-mix(in srgb, var(--color-ok) 12%, transparent);
  }
  .line {
    fill: none;
    stroke: var(--color-ok);
    stroke-width: 2;
    stroke-linejoin: round;
    stroke-linecap: round;
  }
  .also {
    fill: none;
    stroke: var(--color-muted);
    stroke-width: 1.25;
    stroke-dasharray: 3 2;
    stroke-linejoin: round;
  }
  .also.warn {
    stroke: var(--color-warn);
    stroke-dasharray: none;
  }
  .mark {
    stroke: var(--color-agent);
    stroke-width: 1;
    stroke-dasharray: 2 3;
  }
  .flag {
    fill: var(--color-agent);
  }
  .m.plain .mark {
    stroke: var(--color-muted);
  }
  .m.plain .flag {
    fill: var(--color-ink);
  }
  .m.warn .mark {
    stroke: var(--color-warn);
  }
  .m.warn .flag {
    fill: var(--color-warn);
  }
  .cross {
    stroke: var(--color-line-strong);
    stroke-width: 1;
  }
  .dot {
    fill: var(--color-ok);
    stroke: var(--color-surface);
    stroke-width: 2;
  }
  .none.over {
    position: absolute;
    inset: 0;
    background: none;
    pointer-events: none;
  }
  .none {
    display: grid;
    place-items: center;
    height: 100%;
    border-radius: inherit;
    background: repeating-linear-gradient(90deg, var(--color-hairline) 0 4px, transparent 4px 8px) bottom / 100% 1px no-repeat;
    color: var(--color-muted);
    font-size: 12px;
  }
</style>
