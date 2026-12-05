<script lang="ts">
  // The app on people's devices: the vendor's apps to install, with where
  // to get them and the address to type in (E-358), and the app's own
  // clients' login clients (E-331), shown for whoever configures one. The
  // server runs in the cell; the apps come from the vendor.
  import type { components } from "../lib/api/schema";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";

  type App = components["schemas"]["App"];
  let { app }: { app: App } = $props();

  const title = $derived(app.title || app.name);
  const address = $derived(app.url?.replace(/^https?:\/\//, "").replace(/\/$/, "") ?? "");
  const platforms = { desktop: ["desktop", "Windows, macOS and Linux"], ios: ["mobile", "iPhone and iPad"], android: ["mobile", "Android"] } as const;
  // The site a link leads to, so nobody follows one blind.
  const site = (url: string) => new URL(url).host.replace(/^www\./, "");
  const issuer = $derived(app.clients[0]?.issuer ?? "");
  const who = $derived(app.groups.length ? `members of ${app.groups.join(", ")}` : "everyone with a cell account");
  let copied = $state("");
  async function copy(text: string) {
    await navigator.clipboard.writeText(text);
    copied = text;
    setTimeout(() => copied === text && (copied = ""), 1600);
  }
</script>

{#if app.clients.length || app.downloads.length}
  <section class="sec" aria-labelledby="h-clients">
    <div class="sec-head">
      <h2 id="h-clients">On people's devices</h2>
      <span>{title}'s own apps {app.downloads.length ? "for computers and phones " : "and tools "}sign in with the cell's accounts: {who}, as on the web</span>
    </div>
    <ul class="list">
      {#each app.downloads as d (d.url)}
        <li class="client">
          <span class="name">
            <Icon name={platforms[d.platform][0]} size={16} />
            <span>{d.name}<small>{platforms[d.platform][1]}</small></span>
          </span>
          <span class="muted mono">{site(d.url)}</span>
          <Button kind="outline" size="sm" href={d.url} external>Get it<Icon name="external" size={13} stroke={2} /></Button>
        </li>
      {/each}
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
      Asked for the server's address, they type
      {#if address}
        <button class="addr" onclick={() => copy(address)} aria-label="Copy the address {address}">
          {address}<Icon name={copied === address ? "check" : "copy"} size={12} stroke={2} />
        </button>
      {:else}
        {title}'s address once it runs
      {/if}
      {#if issuer}
        Sign-in at
        <button class="addr" onclick={() => copy(issuer)} aria-label="Copy the sign-in address">
          {issuer}<Icon name={copied === issuer ? "check" : "copy"} size={12} stroke={2} />
        </button>
      {/if}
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
  .name small {
    display: block;
    font-size: 12.5px;
    font-weight: 400;
    color: var(--color-muted);
  }
  .name :global(svg) {
    flex: none;
    color: var(--color-muted);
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
