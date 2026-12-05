<script lang="ts">
  // How well an app was reached over the span (E-310): its probes through
  // the public address (the line) and straight at its service (the dashed
  // line), their response times, the requests the ingress counted with the
  // server errors among them, and how long the app took to answer them.
  import UsageChart from "./UsageChart.svelte";
  import { perMinute, percent, roof, seconds, series, type Usage } from "../usage";

  let { usage, end, span, marks = [] }: { usage: Usage; end: number; span: number; marks?: { at: number; label: string; tone?: "agent" | "warn" | "plain" }[] } = $props();

  const step = $derived(usage.step);
  const time = $derived(series(usage, "responseTime"));
  const timeInside = $derived(series(usage, "responseTimeInside"));
  const requests = $derived(perMinute(series(usage, "requests")));
  const errors = $derived(perMinute(series(usage, "errors")));
  const answer = $derived(series(usage, "requestTime"));
</script>

<UsageChart label="Reached, public address" points={series(usage, "available")} {step} {end} {span} max={1} lowest format={percent} {marks}
  also={{ label: "inside", points: series(usage, "availableInside") }} />
<UsageChart label="Response time" points={time} {step} {end} {span} max={roof([...time, ...timeInside])} format={seconds} {marks}
  also={{ label: "inside", points: timeInside }} />
<UsageChart label="Requests per minute" points={requests} {step} {end} {span} max={roof(requests)} {marks} format={(v) => (v > 0 && v < 0.05 ? "<0.1" : v.toFixed(v < 10 ? 1 : 0))}
  also={{ label: "errors", points: errors, warn: true }} />
<UsageChart label="Answer time at the ingress" points={answer} {step} {end} {span} max={roof(answer)} format={seconds} {marks} />
