<script lang="ts">
  // The person's own assistant (Claude, ...): where it connects, how many
  // are signed in, and signing them all out (E-140).
  import { api, must } from "../lib/api/client";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";

  let { cell, onclose }: { cell: string; onclose: () => void } = $props();
  const url = $derived(`https://mcp.${cell}/mcp`);
  const command = $derived(`claude mcp add --transport http cell ${url}`);

  let signedIn = $state<number | null>(null);
  let note = $state("");
  let busy = $state(false);

  async function load() {
    try {
      signedIn = must(await api.GET("/v0/me/assistants")).signedIn;
    } catch (e) {
      note = e instanceof Error ? e.message : String(e);
    }
  }
  $effect(() => {
    load();
  });

  async function signOut() {
    busy = true;
    try {
      const n = must(await api.DELETE("/v0/me/assistants")).signedOut;
      note = n ? "Signed out. Each assistant asks you to sign in again; what it holds works for a few minutes more." : "No assistant was signed in.";
      await load();
    } catch (e) {
      note = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }

  let copied = $state("");
  async function copy(value: string, label: string) {
    try {
      await navigator.clipboard.writeText(value);
      copied = label;
    } catch {
      copied = "";
      note = "Copy failed: select the text instead.";
    }
    setTimeout(() => (copied = ""), 1600);
  }
</script>

{#snippet copybox(value: string, label: string)}
  <div class="copy">
    <code class="mono">{value}</code>
    <Button kind="outline" size="sm" aria-label={`Copy ${label}`} onclick={() => copy(value, label)}>
      <Icon name="copy" size={13} stroke={2} />{copied === label ? "Copied" : "Copy"}
    </Button>
  </div>
{/snippet}

<Drawer title="Your assistant" subtitle="Claude or another MCP client works with the cell in your name, with your rights." {onclose}>
  <section>
    <h3>Connect</h3>
    <p>In Claude, add a custom connector with this address. You sign in with your cell account and agree once.</p>
    {@render copybox(url, "address")}
    <p>In Claude Code:</p>
    {@render copybox(command, "command")}
    <p class="small">It reads the cell, asks the cell's agents and works with the apps you may use. Changes it starts wait for you in the console.</p>
  </section>
  <section>
    <h3>Signed in</h3>
    <p class="count"><strong>{signedIn ?? "..."}</strong> {signedIn === 1 ? "assistant" : "assistants"}</p>
    <Button kind="warn" disabled={busy || !signedIn} onclick={signOut}><Icon name="out" size={14} />Sign out all assistants</Button>
    {#if note}<p class="small" role="status">{note}</p>{/if}
  </section>
</Drawer>

<style>
  section {
    display: grid;
    gap: 10px;
    padding: 18px 0;
    border-top: 1px solid var(--color-hairline);
  }
  section:first-of-type {
    border-top: 0;
    padding-top: 0;
  }
  h3 {
    margin: 0;
    font-size: 14px;
  }
  p {
    margin: 0;
  }
  .small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .count strong {
    font-size: 28px;
    letter-spacing: -0.02em;
  }
  section :global(button) {
    justify-self: start;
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
  .copy :global(button) {
    justify-self: auto;
  }
</style>
