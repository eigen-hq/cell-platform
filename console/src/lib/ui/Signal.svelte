<script lang="ts" module>
  export type Stroke = "char" | "space" | "break" | "erase" | "paste";
</script>

<script lang="ts">
  // What the ask box answers to input with, drawn on its border. Typing is
  // digital: each keystroke sends packets of light along the border, one
  // dot per step, and stacks a stepped bar out of it next to the caret. A
  // voice is analog: a fog swells out of the border where its pitch band is
  // loud (low at the bottom, high at the top). Nothing is drawn over the
  // box's face. Draws only while something moves; with reduced motion it
  // stays still.
  let { voice = null }: { voice?: AnalyserNode | null } = $props();

  const PAD = 64; // room around the box, matches the CSS below
  const GAP = -0.75; // the dots sit on the middle of the 1.5px border
  const PITCH = 8; // between two dots of the ring
  const TICK = 28; // ms per digital step
  const still = matchMedia("(prefers-reduced-motion: reduce)");

  type Dot = { x: number; y: number; nx: number; ny: number };
  type Packet = { at: number; dir: 1 | -1; left: number };
  type Spike = { at: number; h: number; hold: number };
  let canvas: HTMLCanvasElement;
  let dots: Dot[] = [];
  let top = 0;
  let height = 1;
  let face = { w: 0, h: 0, r: 0 }; // the box inside its border
  let packets: Packet[] = [];
  let spikes: Spike[] = [];
  let bands = new Float32Array(8);
  let raf = 0;
  let last = 0;
  let fog: HTMLCanvasElement | undefined; // the voice fog, drawn at a quarter size
  let paint = { agent: [159, 139, 208], warn: [242, 161, 94] };

  // How far and how high one keystroke reaches.
  const reach: Record<Stroke, { run: number; h: number; packets: number }> = {
    char: { run: 16, h: 3, packets: 1 },
    space: { run: 26, h: 2, packets: 1 },
    break: { run: 44, h: 4, packets: 2 },
    erase: { run: 6, h: 1, packets: 1 },
    paste: { run: 60, h: 4, packets: 3 },
  };

  /** A keystroke at x, y (px in the box). */
  export function stroke(kind: Stroke, x: number, y: number) {
    if (still.matches || !dots.length) return;
    const at = nearest(x + PAD, y + PAD);
    const r = reach[kind];
    spikes.push({ at, h: r.h, hold: 3 });
    for (let i = 0; i < r.packets; i++) {
      packets.push({ at: at - i * 3, dir: 1, left: r.run }, { at: at + i * 3, dir: -1, left: r.run });
    }
    if (packets.length > 160) packets = packets.slice(-160);
    run();
  }

  function nearest(x: number, y: number) {
    let best = 0;
    let d = Infinity;
    dots.forEach((p, i) => {
      const e = (p.x - x) ** 2 + (p.y - y) ** 2;
      if (e < d) [best, d] = [i, e];
    });
    return best;
  }

  // Points every PITCH px on a rounded rectangle, with the outward normal.
  function ring(x: number, y: number, w: number, h: number, r: number): Dot[] {
    const corner = (cx: number, cy: number, a: number): Dot => ({ x: cx + r * Math.cos(a), y: cy + r * Math.sin(a), nx: Math.cos(a), ny: Math.sin(a) });
    const arc = (Math.PI * r) / 2;
    const sides: [number, (u: number) => Dot][] = [
      [w - 2 * r, (u) => ({ x: x + r + u, y, nx: 0, ny: -1 })],
      [arc, (u) => corner(x + w - r, y + r, -Math.PI / 2 + u / r)],
      [h - 2 * r, (u) => ({ x: x + w, y: y + r + u, nx: 1, ny: 0 })],
      [arc, (u) => corner(x + w - r, y + h - r, u / r)],
      [w - 2 * r, (u) => ({ x: x + w - r - u, y: y + h, nx: 0, ny: 1 })],
      [arc, (u) => corner(x + r, y + h - r, Math.PI / 2 + u / r)],
      [h - 2 * r, (u) => ({ x, y: y + h - r - u, nx: -1, ny: 0 })],
      [arc, (u) => corner(x + r, y + r, Math.PI + u / r)],
    ];
    const total = sides.reduce((n, [l]) => n + l, 0);
    const n = Math.max(12, Math.round(total / PITCH));
    return Array.from({ length: n }, (_, i) => {
      let s = (i * total) / n;
      for (const [l, at] of sides) {
        if (s <= l) return at(s);
        s -= l;
      }
      return corner(x + r, y + r, Math.PI * 1.5);
    });
  }

  // The token colors as numbers: the canvas needs them with an alpha.
  function rgb(color: string, fallback: number[]) {
    const c = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
    if (!c || !color) return fallback;
    c.fillStyle = color;
    c.fillRect(0, 0, 1, 1);
    return [...c.getImageData(0, 0, 1, 1).data.slice(0, 3)];
  }

  function measure() {
    const box = canvas.parentElement!;
    const form = box.querySelector("form");
    const w = box.clientWidth;
    const h = form?.offsetHeight ?? box.clientHeight;
    const r = form ? parseFloat(getComputedStyle(form).borderTopLeftRadius) || 22 : 22;
    const dpr = devicePixelRatio || 1;
    canvas.width = Math.round((w + 2 * PAD) * dpr);
    canvas.height = Math.round((h + 2 * PAD) * dpr);
    // The box grows while typing: what runs keeps its place on the new ring.
    const before = dots.length;
    dots = ring(PAD - GAP, PAD - GAP, w + 2 * GAP, h + 2 * GAP, Math.min(r + GAP, (h + 2 * GAP) / 2));
    const moved = (at: number) => (before ? Math.round((at * dots.length) / before) % dots.length : 0);
    for (const p of packets) p.at = moved(p.at);
    for (const s of spikes) s.at = moved(s.at);
    top = PAD - GAP;
    height = h + 2 * GAP;
    face = { w: w - 3, h: h - 3, r: Math.max(0, r - 1.5) };
    colors();
    draw(performance.now());
  }

  // Read again on every start, so a switch of the tone shows.
  function colors() {
    const css = getComputedStyle(canvas);
    paint = { agent: rgb(css.getPropertyValue("--color-agent").trim(), paint.agent), warn: rgb(css.getPropertyValue("--color-warn").trim(), paint.warn) };
  }

  // One digital step: packets move a dot, bars drop a level.
  function step() {
    const n = dots.length;
    for (const p of packets) {
      p.at = (p.at + p.dir + n) % n;
      p.left--;
    }
    packets = packets.filter((p) => p.left > 0);
    for (const s of spikes) if (--s.hold <= 0) [s.h, s.hold] = [s.h - 1, 3];
    spikes = spikes.filter((s) => s.h > 0);
  }

  // Loudness per pitch band, from 90 Hz to 5 kHz on a log scale, smoothed so
  // the fog swells fast and settles slowly.
  function listen(a: AnalyserNode) {
    const bins = new Uint8Array(a.frequencyBinCount);
    a.getByteFrequencyData(bins);
    const hz = a.context.sampleRate / a.fftSize;
    bands.forEach((v, b) => {
      const lo = Math.max(1, Math.floor((90 * (5000 / 90) ** (b / bands.length)) / hz));
      const hi = Math.max(lo + 1, Math.floor((90 * (5000 / 90) ** ((b + 1) / bands.length)) / hz));
      let sum = 0;
      for (let i = lo; i < hi; i++) sum += bins[i] ?? 0;
      const e = Math.min(1, Math.max(0, (sum / (hi - lo) / 255 - 0.2) / 0.5));
      bands[b] = v + (e - v) * (e > v ? 0.4 : 0.07);
    });
  }

  function draw(now: number) {
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    const dpr = canvas.width / (canvas.parentElement!.clientWidth + 2 * PAD) || 1;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, canvas.width, canvas.height);
    const [a, w] = [paint.agent.join(","), paint.warn.join(",")];
    // Everything stays off the face, where the words are.
    ctx.save();
    ctx.beginPath();
    ctx.rect(0, 0, canvas.width / dpr, canvas.height / dpr);
    ctx.roundRect(PAD + 1.5, PAD + 1.5, face.w, face.h, face.r);
    ctx.clip("evenodd");

    if (voice) {
      // The fog: big faint clouds every ~24 px of the ring that overlap into
      // one, drawn small and blurred up; low pitch is the agent's violet,
      // high pitch turns warm.
      const [W, H] = [canvas.width / dpr, canvas.height / dpr];
      fog ??= document.createElement("canvas");
      [fog.width, fog.height] = [Math.ceil(W / 4), Math.ceil(H / 4)];
      const f = fog.getContext("2d");
      if (f) {
        f.setTransform(1 / 4, 0, 0, 1 / 4, 0, 0);
        const k = Math.max(16, Math.round(dots.length / 3));
        for (let j = 0; j < k; j++) {
          const p = dots[Math.round((j * dots.length) / k) % dots.length];
          if (!p) continue;
          const t = Math.min(1, Math.max(0, 1 - (p.y - top) / height));
          const e = bands[Math.round(t * (bands.length - 1))] ?? 0;
          const drift = 3 + 8 * e;
          const cx = p.x + p.nx * (4 + 16 * e) + Math.sin(now / 900 + j * 0.7) * drift;
          const cy = p.y + p.ny * (4 + 16 * e) + Math.cos(now / 1100 + j * 0.9) * drift;
          const r = 30 + 26 * e;
          const c = paint.agent.map((v, i) => Math.round(v + ((paint.warn[i] ?? v) - v) * t)).join(",");
          const g = f.createRadialGradient(cx, cy, 0, cx, cy, r);
          g.addColorStop(0, `rgba(${c},${0.04 + 0.16 * e})`);
          g.addColorStop(1, `rgba(${c},0)`);
          f.fillStyle = g;
          f.fillRect(cx - r, cy - r, 2 * r, 2 * r);
        }
        // No hard edge where the canvas ends: fade the fog out toward it.
        f.globalCompositeOperation = "destination-in";
        for (const [x1, y1] of [[W, 0], [0, H]] as const) {
          const m = f.createLinearGradient(0, 0, x1, y1);
          const edge = 28 / (x1 || y1);
          m.addColorStop(0, "rgba(0,0,0,0)");
          m.addColorStop(edge, "#000");
          m.addColorStop(1 - edge, "#000");
          m.addColorStop(1, "rgba(0,0,0,0)");
          f.fillStyle = m;
          f.fillRect(0, 0, W, H);
        }
        ctx.filter = "blur(6px)";
        ctx.drawImage(fog, 0, 0, W, H);
        ctx.filter = "none";
      }
    }

    // The ring: levels in thirds, so it reads as steps, not a blur.
    const n = dots.length;
    const lit = new Float32Array(n);
    const head = new Uint8Array(n);
    for (const p of packets) {
      const fade = Math.min(4, p.left) / 4;
      for (let k = 0; k < 4; k++) {
        const i = (p.at - k * p.dir + n * 4) % n;
        lit[i] = Math.max(lit[i] ?? 0, Math.ceil(((4 - k) / 4) * fade * 4) / 4);
        if (k === 0 && fade === 1) head[i] = 1;
      }
    }
    const size = 3;
    dots.forEach((p, i) => {
      if (!lit[i]) return;
      ctx.fillStyle = `rgba(${head[i] ? w : a},${lit[i]})`;
      ctx.fillRect(p.x - size / 2, p.y - size / 2, size, size);
    });
    // Bars: whole dots stacked outward from the ring.
    for (const s of spikes) {
      const p = dots[s.at];
      if (!p) continue;
      for (let k = 1; k <= s.h; k++) {
        ctx.fillStyle = `rgba(${k === s.h ? w : a},${1 - (k - 1) * 0.22})`;
        ctx.fillRect(p.x + p.nx * PITCH * k - size / 2, p.y + p.ny * PITCH * k - size / 2, size, size);
      }
    }
    ctx.restore();
  }

  function frame(now: number) {
    for (let i = 0; now - last >= TICK && i < 4; i++) {
      step();
      last += TICK;
    }
    if (now - last >= TICK) last = now;
    if (voice) listen(voice);
    draw(now);
    raf = packets.length || spikes.length || voice ? requestAnimationFrame(frame) : 0;
  }

  function run() {
    if (raf) return;
    colors();
    last = performance.now();
    raf = requestAnimationFrame(frame);
  }

  $effect(() => {
    const seen = new ResizeObserver(measure);
    seen.observe(canvas.parentElement!);
    return () => {
      seen.disconnect();
      cancelAnimationFrame(raf);
      raf = 0;
    };
  });

  // A voice starts the fog; when it ends the fog goes.
  $effect(() => {
    if (voice && !still.matches) {
      bands = new Float32Array(8);
      run();
    } else if (dots.length) {
      colors();
      draw(performance.now());
    }
  });
</script>

<canvas bind:this={canvas} aria-hidden="true"></canvas>

<style>
  canvas {
    position: absolute;
    z-index: 1;
    left: -64px;
    top: -64px;
    width: calc(100% + 128px);
    height: calc(100% + 128px);
    pointer-events: none;
  }
</style>
