<script lang="ts">
  // What people share with each other and the agents (E-147): how-tos,
  // policies, decisions, links to documents. A person reads what is shared
  // with everyone or their groups, and what they own; only the owner
  // changes or deletes an entry. Agents read what admins shared with
  // everyone or the admins, and what admins or the person who opened
  // their task shared with that person (E-227).
  import { api, must, type Caller } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { newest, STALE } from "../lib/newest";
  import { asStored, bytes, opens, plural, storedBody, trimSpace, utf8 } from "../lib/text";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";

  type Entry = components["schemas"]["ContextEntry"];
  type App = components["schemas"]["App"];
  // updatedAt: the version a change starts from, so a stale one is refused.
  type Form = { id: string; title: string; body: string; ref: string; app: string; readers: string[]; reviewBy: string; updatedAt: string };

  // seesApps: whether the caller may list the apps (a console role).
  let { me, seesApps }: { me: Caller; seesApps: boolean } = $props();
  const MAX = 20000; // bytes of a body, as the API allows
  const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

  let q = $state("");
  let entries = $state<Entry[] | null>(null);
  let apps = $state<App[] | null>(null);
  let appsFailed = $state("");
  let failed = $state("");

  // The apps only name entries and the About choices: the list works without them.
  $effect(() => {
    if (seesApps) api.GET("/v0/apps").then((a) => (apps = must(a))).catch((e: unknown) => (appsFailed = msg(e)));
  });

  const guard = newest();
  async function load() {
    try {
      const text = q.trim();
      const answer = await guard(api.GET("/v0/context", { params: { query: { q: text || undefined, limit: 20 } } }));
      if (answer === STALE) return;
      entries = must(answer);
      failed = "";
    } catch (e) {
      failed = msg(e);
    }
  }
  // A search runs a moment after the last key.
  $effect(() => {
    void q;
    const t = setTimeout(load, 200);
    return () => clearTimeout(t);
  });

  const byApp = $derived(new Map((apps ?? []).map((a) => [a.name, a])));
  const title = (app: string) => byApp.get(app)?.title ?? app;
  const mine = (e: Entry) => e.mine;
  // An app's entries (E-239) change only in the app; its author or the app.
  const who = (e: Entry) => (mine(e) ? "You" : e.owner.startsWith("app:") ? title(e.owner.slice(4)) : e.owner);
  const from = (e: Entry) => `${(e.kind ?? "document").replace(/^./, (c) => c.toUpperCase())} from ${title(e.app ?? "")}`;
  const reader = (r: string, names?: Record<string, string>) => (r === "*" ? "Everyone" : r === "check" ? "As the app allows" : (names?.[r] ?? r.replace(/^(group|user):/, "")));

  // One request at a time; the list is read again after it.
  let busy = $state(false);
  let actFailed = $state("");
  async function act(run: () => Promise<unknown>) {
    busy = true;
    actFailed = "";
    try {
      await run();
      await load();
      return true;
    } catch (e) {
      actFailed = msg(e);
      return false;
    } finally {
      busy = false;
    }
  }

  // An entry opened in the drawer: the search gave no body, so it is read.
  let shown = $state<{ id: string; entry?: Entry; failed?: string } | null>(null);
  let confirming = $state(false);
  const reading = newest();
  async function show(id: string) {
    shown = { id };
    confirming = false;
    actFailed = "";
    try {
      const answer = await reading(api.GET("/v0/context/{id}", { params: { path: { id } } }));
      if (answer === STALE || shown?.id !== id) return;
      shown = { id, entry: must(answer) };
    } catch (e) {
      if (shown?.id === id) shown = { id, failed: msg(e) };
    }
  }
  async function remove(id: string) {
    if (await act(async () => must(await api.DELETE("/v0/context/{id}", { params: { path: { id } } })))) shown = null;
  }

  // The form: a new entry or a change to one's own. Groups to share with
  // are the person's own, and those the entry was shared with when opened,
  // so one unchecked can be checked again.
  let form = $state<Form | null>(null);
  let sharedWith = $state<string[]>([]);
  // Single people, by username, comma separated; those the entry was
  // shared with stay the accounts read (E-161).
  let people = $state("");
  let known: Record<string, string> = {};
  const groups = $derived([...new Set([...me.groups, ...sharedWith])]);
  // Everyone and groups exclude each other: picking a group narrows who reads it.
  const pick = (r: string, on: boolean) => {
    if (!form) return;
    form.readers = !on ? form.readers.filter((x) => x !== r) : r === "*" ? ["*"] : [...form.readers.filter((x) => x !== "*"), r];
  };
  const size = $derived(form ? bytes(storedBody(form.body)) : 0);
  // Characters, as the API counts them: code points, not UTF-16 units.
  const titleLength = $derived(form ? [...trimSpace(form.title)].length : 0);
  const refBytes = $derived(form ? bytes(trimSpace(form.ref)) : 0);
  // Past its review-by day: worth a look before anyone relies on it.
  const today = new Date().toISOString().slice(0, 10);
  const due = (e: { reviewBy?: string }) => !!e.reviewBy && e.reviewBy <= today;
  function edit(e?: Entry) {
    actFailed = "";
    shown = null;
    sharedWith = (e?.readers ?? []).filter((r) => r.startsWith("group:")).map((r) => r.slice(6));
    known = e?.names ?? {};
    people = (e?.readers ?? []).filter((r) => known[r]).map((r) => known[r]).join(", ");
    form = e ? { id: e.id, title: e.title, body: e.body ?? "", ref: e.ref ?? "", app: e.app ?? "", readers: [...e.readers], reviewBy: e.reviewBy ?? "", updatedAt: e.updatedAt } : { id: "", title: "", body: "", ref: "", app: "", readers: ["*"], reviewBy: "", updatedAt: "" };
  }
  const close = () => {
    if (!busy) form = null;
  };
  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (!form || busy) return;
    const { id, updatedAt, ...body } = asStored(form);
    // Everyone includes them.
    const named = body.readers.includes("*") ? [] : people.split(",").map((p) => p.trim()).filter(Boolean).map((p) => Object.keys(known).find((r) => known[r] === p) ?? `user:${p}`);
    body.readers = [...body.readers.filter((r) => !r.startsWith("user:")), ...named];
    const ok = await act(async () => must(id ? await api.PUT("/v0/context/{id}", { params: { path: { id } }, body: { ...body, updatedAt } }) : await api.POST("/v0/context", { body })));
    if (ok) form = null;
  }
  // A text file becomes the body; its name the title, if there is none.
  async function file(e: Event & { currentTarget: HTMLInputElement }) {
    const f = e.currentTarget.files?.[0];
    e.currentTarget.value = "";
    const open = form;
    if (!f || !open) return;
    busy = true; // nothing is saved or loaded meanwhile
    try {
      const text = await utf8(f);
      if (form !== open) return;
      // Counted as the API stores it: a trailing newline does not count.
      if (bytes(storedBody(text)) > MAX) {
        actFailed = `${f.name} has more than ${MAX.toLocaleString("en")} bytes: put it where the team keeps documents and link it.`;
        return;
      }
      open.body = text;
      if (!open.title.trim()) open.title = f.name.replace(/\.(md|markdown|txt)$/i, "");
      actFailed = "";
    } catch (err) {
      actFailed = msg(err);
    } finally {
      busy = false;
    }
  }
</script>

{#snippet about(app: string | undefined, size: number)}
  {#if app}<Logo app={byApp.get(app) ?? { name: app }} title={title(app)} {size} />{:else}<Tile icon="cell" {size} />{/if}
{/snippet}

{#snippet readers(e: Entry)}
  {#if e.externalId}<Tag>{from(e)}</Tag>{/if}
  {#if !e.readers.length}<Tag>Only you</Tag>{/if}
  {#each e.readers as r (r)}<Tag>{reader(r, e.names)}</Tag>{/each}
{/snippet}

<header class="page-head">
  <div>
    <h1>Knowledge</h1>
    <p>What people share with each other and the agents: how-tos, policies, decisions, links to documents. You read what is shared with everyone or your groups; agents read what admins shared with everyone or the admins, and while they work for you, what you or an admin shared with you.</p>
  </div>
</header>

<section class="sec" aria-labelledby="h-knowledge">
  <div class="bar">
    <label class="search">
      <Icon name="search" size={16} />
      <input type="search" bind:value={q} placeholder="Search titles and text, e.g. backup restore" aria-label="Search" />
    </label>
    <Button onclick={() => edit()} disabled={busy}><Icon name="plus" size={14} stroke={2} />Share something</Button>
  </div>
  <div class="sec-head">
    <h2 id="h-knowledge">{q.trim() ? "Best matches" : "Newest"}</h2>
    <span>{entries ? plural(entries.length, "entry", "entries") : ""}</span>
  </div>
  {#if failed}<p class="fail" role="alert">The knowledge cannot be read: {failed}</p>{/if}
  {#if actFailed && !form && !shown}<p class="fail" role="alert">{actFailed}</p>{/if}
  {#if entries?.length}
    <ul class="list">
      {#each entries as e (e.id)}
        <li class="row">
          <button class="entry" onclick={() => show(e.id)}>
            {@render about(e.app, 30)}
            <span class="txt">
              <strong>{e.title}</strong>
              <small>{e.snippet || (e.app ? `About ${title(e.app)}` : "About the whole cell")}{#if e.ref}<Icon name="external" size={12} />{/if}</small>
            </span>
            <span class="tags">{@render readers(e)}</span>
            <small class="by">{#if due(e)}<span class="due">Review due</span>{:else}{who(e)}, {ago(e.updatedAt)}{/if}</small>
          </button>
        </li>
      {/each}
    </ul>
  {:else if entries}
    <p class="empty plain">{q.trim() ? "Nothing shared with you matches." : "Nothing shared yet. Share a how-to, a policy or a link to a document, and the people you pick and their assistants find it here."}</p>
  {:else if !failed}
    <p class="empty plain">Reading</p>
  {/if}
</section>

{#if shown}
  {@const e = shown.entry}
  <Drawer title={e?.title ?? "Reading the entry"} subtitle={e ? `${who(e)} shared it ${ago(e.createdAt)}${e.updatedAt !== e.createdAt ? `, changed ${ago(e.updatedAt)}` : ""}${e.reviewBy ? `; review ${due(e) ? "due since" : "by"} ${e.reviewBy}` : ""}` : ""} onclose={() => !busy && (shown = null)}>
    {#if shown.failed}<p class="fail" role="alert">{shown.failed}</p>{/if}
    {#if e}
      <div class="read">
        <div class="meta">
          {@render about(e.app, 24)}<span>{e.app ? title(e.app) : "The whole cell"}</span>
          <span class="tags">{@render readers(e)}</span>
        </div>
        {#if opens(e.ref)}<a class="go" href={opens(e.ref)} target="_blank" rel="noreferrer">{e.ref}<Icon name="external" size={13} /></a>
        {:else if e.ref}<code class="go">{e.ref}</code>{/if}
        {#if e.body}<div class="body">{e.body}</div>{/if}
        {#if actFailed}<p class="fail" role="alert">{actFailed}</p>{/if}
        {#if mine(e)}
          <div class="buttons">
            <Button kind="outline" disabled={busy} onclick={() => edit(e)}>Change</Button>
            {#if confirming}
              <Button kind="warn" disabled={busy} onclick={() => remove(e.id)}>Yes, delete for good</Button>
              <Button kind="plain" onclick={() => (confirming = false)}>Cancel</Button>
            {:else}
              <Button kind="warn" disabled={busy} onclick={() => (confirming = true)}>Delete</Button>
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </Drawer>
{/if}

{#if form}
  <Drawer title={form.id ? "Change what you shared" : "Share something"} subtitle="A text, a link to where the rest lives, or both. You alone change or delete it." onclose={close}>
    <form onsubmit={save}>
      <fieldset class="form" disabled={busy}>
      {#if actFailed}<p class="fail" role="alert">{actFailed}</p>{/if}
      <label class="field">Title
        <input bind:value={form.title} required placeholder="e.g. How we restore a deleted file" />
        {#if titleLength > 200}<small class="over">At most 200 characters; this has {titleLength}.</small>{/if}
      </label>
      <label class="field">About
        <select bind:value={form.app}>
          <option value="">The whole cell</option>
          {#each apps ?? [] as a (a.name)}<option value={a.name}>{a.title || a.name}</option>{/each}
          {#if form.app && !byApp.has(form.app)}<option value={form.app}>{title(form.app)}</option>{/if}
        </select>
        {#if appsFailed}<span class="fail">The apps could not be listed: {appsFailed}</span>{/if}
      </label>
      <div class="field">
        <span class="label-row">
          <label for="k-body">Text</label>
          <label class="load"><input type="file" accept=".md,.markdown,.txt,text/plain,text/markdown" onchange={file} />Load a text file</label>
        </span>
        <textarea id="k-body" bind:value={form.body} rows="10" placeholder="Steps, rules, the decision and why. Markdown stays as it is."></textarea>
        <small class:over={size > MAX}>{size.toLocaleString("en")} of {MAX.toLocaleString("en")} bytes; link a longer document below</small>
      </div>
      <label class="field">Link
        <input inputmode="url" bind:value={form.ref} placeholder="https://..." />
        {#if refBytes > 2048}<small class="over">At most 2,048 bytes; this has {refBytes.toLocaleString("en")}.</small>{/if}
      </label>
      <label class="field">Review by
        <input type="date" bind:value={form.reviewBy} />
        <small>Optional. From that day the entry shows as due for a look, to you and its readers.</small>
      </label>
      <fieldset class="who">
        <legend>Who reads it besides you</legend>
        <label><input type="checkbox" checked={form.readers.includes("*")} onchange={(e) => pick("*", e.currentTarget.checked)} />Everyone in the cell</label>
        {#each groups as g (g)}
          <label><input type="checkbox" checked={form.readers.includes(`group:${g}`)} onchange={(e) => pick(`group:${g}`, e.currentTarget.checked)} />{g}<small>and its teams</small></label>
        {/each}
        {#if !form.readers.includes("*")}
          <label class="field">People<input bind:value={people} placeholder="Usernames, comma separated" autocomplete="off" /></label>
        {/if}
        <small>{form.readers.some((r) => !r.startsWith("user:")) || people.trim() ? "Their assistants read it too." : "Nobody: only you read it."}{me.role === "admin" ? " Agents read it if it is for everyone or cell-admins, or while they work for someone who reads it; their task's transcript is open to every admin." : ""}</small>
      </fieldset>
      <div class="buttons">
        <Button type="submit" disabled={busy || !titleLength || titleLength > 200 || (!storedBody(form.body) && !trimSpace(form.ref)) || size > MAX || refBytes > 2048}>{form.id ? "Save the change" : "Share"}</Button>
        <Button kind="plain" disabled={busy} onclick={close}>Cancel</Button>
      </div>
      </fieldset>
    </form>
  </Drawer>
{/if}

<style>
  .bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px;
    margin-bottom: 28px;
  }
  .search {
    flex: 1 1 320px;
    display: flex;
    align-items: center;
    gap: 10px;
    height: 44px;
    padding: 0 14px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-control);
    background: var(--color-surface);
    color: var(--color-muted);
  }
  .search:focus-within {
    outline: 2px solid var(--color-agent);
    outline-offset: -1px;
  }
  .search input {
    flex: 1;
    min-width: 0;
    border: 0;
    outline: 0;
    background: none;
    color: var(--color-ink);
    font-size: 15px;
  }
  .entry {
    display: flex;
    align-items: center;
    gap: 14px;
    width: 100%;
    padding: 12px 16px;
    border: 0;
    background: none;
    color: inherit;
    text-align: left;
  }
  .txt {
    display: grid;
    flex: 1;
    gap: 2px;
    min-width: 0;
  }
  .txt strong {
    font-weight: 500;
  }
  .txt small,
  .by,
  .meta,
  .who small,
  .field small {
    color: var(--color-muted);
    font-size: 12.5px;
  }
  .txt small {
    display: flex;
    align-items: center;
    gap: 6px;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
  }
  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }
  .due {
    color: var(--color-warn-text);
    font-weight: 600;
  }
  .by {
    flex: none;
    width: 140px;
    text-align: right;
  }
  .read {
    display: grid;
    gap: 16px;
  }
  .meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }
  .go {
    overflow-wrap: anywhere;
  }
  code.go {
    white-space: pre-wrap;
  }
  .body {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    line-height: 1.6;
  }
  .form {
    display: grid;
    gap: 16px;
    min-width: 0;
    margin: 0;
    padding: 0;
    border: 0;
  }
  .label-row {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
  }
  .load {
    color: var(--color-agent-ink);
    font-weight: 500;
    cursor: pointer;
  }
  .load:focus-within {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .load input {
    position: absolute;
    opacity: 0;
    width: 1px;
    height: 1px;
  }
  .field small.over {
    color: var(--color-warn-text);
  }
  .who {
    display: grid;
    gap: 8px;
    margin: 0;
    padding: 0;
    border: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .who legend {
    margin-bottom: 6px;
    padding: 0;
  }
  .who label {
    display: flex;
    align-items: center;
    gap: 8px;
    color: var(--color-ink);
  }
  .buttons {
    display: flex;
    gap: 8px;
    margin-top: 4px;
  }
  .empty.plain {
    padding: 0;
  }
  @media (max-width: 720px) {
    .entry {
      flex-wrap: wrap;
    }
    .by {
      width: auto;
      text-align: left;
    }
  }
</style>
