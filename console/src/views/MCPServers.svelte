<script lang="ts">
  // Outside MCP servers (E-163): the tools of other systems that the cell's
  // agents call. An agent calls only the tools an admin marked read-only.
  import type { components } from "../lib/api/schema";
  import { api, must } from "../lib/api/client";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import { plural } from "../lib/text";
  import { ago } from "../lib/time";

  type Server = components["schemas"]["MCPServer"];
  type Tool = { name: string; description?: string; annotations?: { readOnlyHint?: boolean } };
  let { onclose }: { onclose: () => void } = $props();

  let servers = $state<Server[] | null>(null);
  let note = $state("");
  let busy = $state(false);
  let removing = $state("");
  // The form: a new server (editing "") or a change of one, and the server
  // as the form read it: a save names that version and keeps those marks.
  let editing = $state<string | null>(null);
  let read: Server | undefined;
  let form = $state({ name: "", url: "", description: "", agents: "", token: "", dropToken: false });
  const credential = $derived(servers?.find((r) => r.name === editing)?.credential ?? false);
  // The server whose tools are open, the version its marks were read from,
  // its tools and the marks being set.
  let open = $state("");
  let openVersion = "";
  let tools = $state<Tool[] | null>(null);
  let marks = $state<string[]>([]);

  const fail = (e: unknown) => (note = e instanceof Error ? e.message : String(e));
  async function load() {
    try {
      servers = must(await api.GET("/v0/mcp-servers"));
    } catch (e) {
      fail(e);
    }
  }
  $effect(() => {
    load();
  });

  function edit(r?: Server) {
    note = "";
    editing = r?.name ?? "";
    read = r;
    form = { name: r?.name ?? "", url: r?.url ?? "", description: r?.description ?? "", agents: (r?.agents ?? ["ops"]).join(", "), token: "", dropToken: false };
  }

  // No token keeps the saved one while the URL stays; an empty one drops it.
  // version is the one read: a save from an older read answers 409.
  const put = (name: string, body: { url: string; description: string; agents: string[]; readOnly: string[]; token?: string; version: string }) =>
    api.PUT("/v0/mcp-servers/{name}", { params: { path: { name } }, body });

  async function save(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    try {
      if (editing === "" && servers?.some((r) => r.name === form.name.trim())) throw new Error(`A server named ${form.name.trim()} exists: change it instead.`);
      const agents = form.agents.split(",").map((a) => a.trim()).filter(Boolean);
      // A new endpoint may name other tools alike: its marks start empty.
      const old = read;
      const url = form.url.trim();
      const readOnly = old && old.url === url ? old.readOnly : [];
      const name = form.name.trim();
      const res = await put(name, { url, description: form.description.trim(), agents, readOnly, token: form.dropToken ? "" : form.token || undefined, version: old?.version ?? "" });
      // Changed meanwhile: the form shows what it says now, so a retry does not undo that.
      if (res.response.status === 409) {
        await load();
        edit(servers?.find((r) => r.name === name));
      }
      must(res);
      if (open === form.name.trim()) open = "";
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
      must(await api.DELETE("/v0/mcp-servers/{name}", { params: { path: { name } } }));
      removing = "";
      if (open === name) open = "";
      await load();
    } catch (e) {
      fail(e);
    } finally {
      busy = false;
    }
  }

  // An admin sees every tool. An answer counts only while its server's
  // tools are still the open ones.
  async function show(r: Server) {
    if (open === r.name) return void (open = "");
    const name = r.name;
    open = name;
    openVersion = r.version;
    tools = null;
    marks = [...r.readOnly];
    try {
      const all = must(await api.GET("/v0/mcp-servers/{name}/tools", { params: { path: { name } } })).tools as Tool[];
      if (open !== name) return;
      // A mark of a tool the server no longer offers stays visible, so it can be dropped.
      const gone = r.readOnly.filter((n) => !all.some((t) => t.name === n));
      tools = [...all, ...gone.map((name) => ({ name, description: "The server does not offer it now." }))];
    } catch (e) {
      if (open !== name) return;
      open = "";
      fail(e);
    }
  }
  // Each box sets its own tool's mark; marks of tools not listed stay.
  const toggle = (tool: string, on: boolean) => (marks = on ? [...marks, tool] : marks.filter((x) => x !== tool));

  async function mark(r: Server) {
    busy = true;
    try {
      // The version the marks were read from: a change since answers 409.
      const res = await put(r.name, { url: r.url, description: r.description, agents: r.agents, readOnly: marks, version: openVersion });
      // Changed meanwhile: the tools and marks are read again from what it says now.
      if (res.response.status === 409) {
        open = "";
        await load();
        const fresh = servers?.find((x) => x.name === r.name);
        if (fresh) await show(fresh);
      }
      must(res);
      open = "";
      note = "";
      await load();
    } catch (e) {
      fail(e);
    } finally {
      busy = false;
    }
  }

  const callers = (r: Server) => (r.agents.includes("*") ? "All agents" : r.agents.length ? `Called by ${r.agents.join(", ")}` : "No agent calls it");
</script>

<Drawer title="Outside tools" subtitle="MCP servers of other systems whose tools the cell's agents call." {onclose}>
  <section>
    {#if servers === null}
      <p class="small">Loading...</p>
    {:else if !servers.length && editing === null}
      <p class="small">None yet. Add one so the cell's agents can call its tools.</p>
    {/if}
    {#each servers ?? [] as r (r.name)}
      <article>
        <div class="head">
          <strong
            ><span
              class="dot"
              class:ok={r.lastCall?.ok}
              class:warn={r.lastCall && !r.lastCall.ok}
              title={r.lastCall ? `${r.lastCall.ok ? "Answered" : "Failed"} ${ago(r.lastCall.at)}${r.lastCall.error ? `: ${r.lastCall.error}` : ""}` : "Not called since its last save"}
              aria-label={r.lastCall ? (r.lastCall.ok ? "Last call worked" : "Last call failed") : "Not called yet"}
            ></span>{r.name}</strong
          >
          <span class="tags"
            ><Tag>{callers(r)}</Tag><Tag>{r.readOnly.length ? plural(r.readOnly.length, "read-only tool") : "No tool marked"}</Tag
            >{#if r.credential}<Tag><Icon name="key" size={11} />Token</Tag>{/if}</span
          >
        </div>
        {#if r.lastCall && !r.lastCall.ok}<p class="failed">Last call failed {ago(r.lastCall.at)}{r.lastCall.error ? `: ${r.lastCall.error}` : ""}</p>{/if}
        {#if r.description}<p>{r.description}</p>{/if}
        <code class="mono">{r.url}</code>
        {#if open === r.name}
          <div class="tools">
            {#if tools === null}
              <p class="small">Asking {r.name} for its tools...</p>
            {:else}
              <p class="small">Agents call only the tools marked here. Calls of any other tool are a person's.</p>
              {#each tools as t (t.name)}
                <label class="check tool">
                  <input type="checkbox" checked={marks.includes(t.name)} onchange={(e) => toggle(t.name, e.currentTarget.checked)} />
                  <span><code class="mono">{t.name}</code>{#if t.annotations?.readOnlyHint}<Tag>Server says read-only</Tag>{/if}{#if t.description}<small>{t.description}</small>{/if}</span>
                </label>
              {:else}
                <p class="small">{r.name} offers no tools.</p>
              {/each}
              <div class="buttons">
                <Button size="sm" disabled={busy} onclick={() => mark(r)}>Save the marks</Button>
                <Button kind="plain" size="sm" onclick={() => (open = "")}>Cancel</Button>
              </div>
            {/if}
          </div>
        {/if}
        <div class="buttons">
          {#if removing === r.name}
            <span class="small">Remove {r.name} and its token?</span>
            <Button kind="warn" size="sm" disabled={busy} onclick={() => remove(r.name)}>Yes, remove</Button>
            <Button kind="plain" size="sm" onclick={() => (removing = "")}>Keep</Button>
          {:else}
            <Button kind="outline" size="sm" onclick={() => show(r)}>Tools</Button>
            <Button kind="outline" size="sm" disabled={busy} onclick={() => edit(r)}>Change</Button>
            <Button kind="plain" size="sm" onclick={() => (removing = r.name)}><Icon name="trash" size={13} />Remove</Button>
          {/if}
        </div>
      </article>
    {/each}
    {#if editing === null}
      <Button kind="outline" disabled={busy} onclick={() => edit()}><Icon name="plus" size={14} />Add a server</Button>
    {:else}
      <form onsubmit={save}>
        <label class="field">Name
          <input bind:value={form.name} disabled={editing !== ""} required placeholder="wiki" />
        </label>
        <label class="field">MCP endpoint
          <input inputmode="url" bind:value={form.url} required placeholder="https://..." />
          <small>Its streamable HTTP address, https. The cell keeps it in a Secret, so it may carry a key. A new one drops the token and the tool marks.</small>
        </label>
        <label class="field">What it does
          <input bind:value={form.description} placeholder="Search and read the company wiki" />
        </label>
        <label class="field">Which of the cell's agents may call it
          <input bind:value={form.agents} placeholder="ops" />
          <small>Names, separated by commas; * for all, empty for none. They call only the tools you mark read-only.</small>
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
  .head strong {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }
  .dot {
    flex: none;
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--color-muted);
  }
  .dot.ok {
    background: var(--color-ok);
  }
  .dot.warn {
    background: var(--color-warn);
  }
  .failed {
    color: var(--color-warn-ink);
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
  .tools {
    display: grid;
    gap: 8px;
    padding: 10px 12px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
  }
  .tool {
    align-items: start;
  }
  .tool span {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 8px;
  }
  .tool small {
    flex-basis: 100%;
    color: var(--color-muted);
  }
</style>
