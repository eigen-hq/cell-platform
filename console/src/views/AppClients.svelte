<script lang="ts">
  // The app's own clients on people's devices (E-331): its phone or desktop
  // app, its CLI. The manifest declares them; the cell gives each a login
  // client of its own. Nothing to set up: shown for whoever configures one.
  import type { components } from "../lib/api/schema";
  import Icon from "../lib/ui/Icon.svelte";

  type App = components["schemas"]["App"];
  let { app }: { app: App } = $props();

  const title = $derived(app.title || app.name);
  const issuer = $derived(app.clients[0]?.issuer ?? "");
  const who = $derived(app.groups.length ? `members of ${app.groups.join(", ")}` : "everyone with a cell account");
  let copied = $state("");
  async function copy(text: string) {
    await navigator.clipboard.writeText(text);
    copied = text;
    setTimeout(() => copied === text && (copied = ""), 1600);
  }
</script>

{#if app.clients.length}
  <section class="sec" aria-labelledby="h-clients">
    <div class="sec-head">
      <h2 id="h-clients">On people's devices</h2>
      <span>{title}'s own apps and tools sign in with the cell's accounts: {who}, as on the web</span>
    </div>
    <ul class="list">
      {#each app.clients as c (c.name)}
        <li class="client">
          <span class="name"><Icon name="phone" size={15} />{c.name}</span>
          <span class="muted">Client ID</span>
          <button class="addr" onclick={() => copy(c.clientId)} aria-label="Copy the client ID {c.clientId}">
            {c.clientId}<Icon name={copied === c.clientId ? "check" : "copy"} size={12} stroke={2} />
          </button>
        </li>
      {/each}
    </ul>
    <p class="foot">
      Asked for an address, they take {app.url?.replace(/^https:\/\//, "") ?? title}. Sign-in at
      <button class="addr" onclick={() => copy(issuer)} aria-label="Copy the sign-in address">
        {issuer}<Icon name={copied === issuer ? "check" : "copy"} size={12} stroke={2} />
      </button>
    </p>
  </section>
{/if}

<style>
  .client {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 12px;
    padding: 12px 18px;
  }
  .name {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    margin-right: auto;
    font-weight: 500;
    color: var(--color-ink);
  }
  .muted {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .addr {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    max-width: 100%;
    min-height: 26px;
    padding: 0 10px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-chip);
    background: var(--color-surface);
    color: var(--color-ink);
    font-family: var(--font-mono);
    font-size: 12.5px;
    overflow-wrap: anywhere;
    cursor: copy;
  }
  .addr:hover {
    border-color: var(--color-line-strong);
  }
  .foot {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 8px;
    margin: 10px 0 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
</style>
