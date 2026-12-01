<script lang="ts">
  // Agents outside the cell (A2A): the ones the cell's agents may ask
  // (E-146), and the card an outside agent reads to ask this cell (E-145).
  import type { components } from "../lib/api/schema";
  import { api, must } from "../lib/api/client";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Tag from "../lib/ui/Tag.svelte";

  type Remote = components["schemas"]["RemoteAgent"];
  let { onclose }: { onclose: () => void } = $props();

  let remotes = $state<Remote[] | null>(null);
  // The cell's agents that answer over A2A, with their cards (E-160).
  let cards = $state<{ name: string; card: string }[]>([]);
  let note = $state("");
  let busy = $state(false);
  let removing = $state("");
  // The form: a new remote (editing "") or a change of one.
  let editing = $state<string | null>(null);
  let form = $state({ name: "", url: "", description: "", agents: "", token: "", dropToken: false });
  const credential = $derived(remotes?.find((r) => r.name === editing)?.credential ?? false);

  const fail = (e: unknown) => (note = e instanceof Error ? e.message : String(e));
  async function load() {
    try {
      const [r, a] = await Promise.all([api.GET("/v0/remote-agents"), api.GET("/v0/agents")]);
      remotes = must(r);
      cards = must(a).flatMap((x) => (x.card ? [{ name: x.name, card: x.card }] : []));
    } catch (e) {
      fail(e);
    }
  }
  $effect(() => {
    load();
  });

  function edit(r?: Remote) {
    note = "";
    editing = r?.name ?? "";
    form = { name: r?.name ?? "", url: r?.url ?? "", description: r?.description ?? "", agents: (r?.agents ?? ["ops"]).join(", "), token: "", dropToken: false };
  }

  async function save(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    try {
      const agents = form.agents.split(",").map((a) => a.trim()).filter(Boolean);
      // No token keeps the saved one while the URL stays; an empty one drops it.
      const token = form.dropToken ? "" : form.token || undefined;
      must(await api.PUT("/v0/remote-agents/{name}", { params: { path: { name: form.name.trim() } }, body: { url: form.url.trim(), description: form.description.trim(), agents, token } }));
      editing = null;
      note = "";
      await load();
    } catch (e) {
      fail(e);
    } finally {
      busy = false;
    }
  }

  async function remove(name: string) {
    busy = true;
    try {
      must(await api.DELETE("/v0/remote-agents/{name}", { params: { path: { name } } }));
      removing = "";
      await load();
    } catch (e) {
      fail(e);
    } finally {
      busy = false;
    }
  }

  let copied = $state("");
  async function copy(card: string) {
    try {
      await navigator.clipboard.writeText(card);
      copied = card;
      setTimeout(() => (copied = ""), 1600);
    } catch {
      note = "Copy failed: select the text instead.";
    }
  }
  const askers = (r: Remote) => (r.agents.includes("*") ? "All agents" : r.agents.length ? `Asked by ${r.agents.join(", ")}` : "No agent asks it");
</script>

<Drawer title="Outside agents" subtitle="Agents of other systems that work with the cell's agents over A2A." {onclose}>
  <section>
    <h3>The cell's agents ask</h3>
    {#if remotes === null}
      <p class="small">Loading...</p>
    {:else if !remotes.length && editing === null}
      <p class="small">None yet. Add one so the cell's agents can ask it.</p>
    {/if}
    {#each remotes ?? [] as r (r.name)}
      <article>
        <div class="head">
          <strong>{r.name}</strong>
          <span class="tags"><Tag>{askers(r)}</Tag>{#if r.credential}<Tag><Icon name="key" size={11} />Token</Tag>{/if}</span>
        </div>
        {#if r.description}<p>{r.description}</p>{/if}
        <code class="mono">{r.url}</code>
        <div class="buttons">
          {#if removing === r.name}
            <span class="small">Remove {r.name} and its token?</span>
            <Button kind="warn" size="sm" disabled={busy} onclick={() => remove(r.name)}>Yes, remove</Button>
            <Button kind="plain" size="sm" onclick={() => (removing = "")}>Keep</Button>
          {:else}
            <Button kind="outline" size="sm" onclick={() => edit(r)}>Change</Button>
            <Button kind="plain" size="sm" onclick={() => (removing = r.name)}><Icon name="trash" size={13} />Remove</Button>
          {/if}
        </div>
      </article>
    {/each}
    {#if editing === null}
      <Button kind="outline" onclick={() => edit()}><Icon name="plus" size={14} />Add an agent</Button>
    {:else}
      <form onsubmit={save}>
        <label class="field">Name
          <input bind:value={form.name} disabled={editing !== ""} required placeholder="supplier-desk" />
        </label>
        <label class="field">A2A endpoint
          <input inputmode="url" bind:value={form.url} required placeholder="https://..." />
          <small>Its JSON-RPC address, https. The cell does not read its card.</small>
        </label>
        <label class="field">What it does
          <input bind:value={form.description} placeholder="Stock, delivery dates and order status" />
        </label>
        <label class="field">Which of the cell's agents may ask it
          <input bind:value={form.agents} placeholder="ops" />
          <small>Names, separated by commas; * for all, empty for none. Adding it approves these asks.</small>
        </label>
        <label class="field">Token
          <input type="password" autocomplete="off" bind:value={form.token} disabled={form.dropToken} placeholder={credential ? "Leave empty to keep the saved one" : "Optional"} />
          <small>Goes as a bearer token with each call, only to this address.</small>
        </label>
        {#if credential}<label class="check"><input type="checkbox" bind:checked={form.dropToken} />Drop the saved token</label>{/if}
        <div class="buttons">
          <Button type="submit" disabled={busy || !form.name.trim() || !form.url.trim()}>{editing ? "Save the change" : "Add"}</Button>
          <Button kind="plain" onclick={() => (editing = null)}>Cancel</Button>
        </div>
      </form>
    {/if}
    {#if note}<p class="small" role="status">{note}</p>{/if}
  </section>
  <section>
    <h3>Outside agents ask the cell</h3>
    <p>An outside agent reads one of these cards to ask that agent of the cell. It signs in with an admin account of the cell.</p>
    {#each cards as c (c.name)}
      <div class="copy">
        <Tag tone="agent">{c.name}</Tag>
        <code class="mono">{c.card}</code>
        <Button kind="outline" size="sm" aria-label="Copy the card address of {c.name}" onclick={() => copy(c.card)}
          ><Icon name="copy" size={13} stroke={2} />{copied === c.card ? "Copied" : "Copy"}</Button
        >
      </div>
    {:else}
      <p class="small">{remotes ? "No agent of the cell answers over A2A." : "Reading the agents"}</p>
    {/each}
  </section>
</Drawer>

<style>
  section {
    display: grid;
    gap: 12px;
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
  section > :global(button) {
    justify-self: start;
  }
  article {
    display: grid;
    gap: 6px;
    padding: 12px 14px;
    border-radius: var(--radius-box);
    border: 1px solid var(--color-line);
  }
  .head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }
  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  article code {
    font-size: 12.5px;
    color: var(--color-muted);
    overflow-wrap: anywhere;
  }
  form {
    display: grid;
    gap: 12px;
  }
  .field small {
    color: var(--color-muted);
    font-size: 12.5px;
  }
  .check {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
  }
  .buttons {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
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
</style>
