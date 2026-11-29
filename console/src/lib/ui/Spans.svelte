<script lang="ts">
  // Picks the span a usage history covers.
  import { spans, type Span } from "../usage";
  import Segmented from "./Segmented.svelte";
  let { value = $bindable() }: { value: Span } = $props();
  const options = spans.map(([key, name]) => [key, key, name] as const);
</script>

<Segmented label="Span" {options} bind:value />
