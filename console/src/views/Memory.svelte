<script lang="ts">
  // What the agents remember across tasks (E-105): the notes agents and
  // people keep, the cell's first, then each app's. Every task starts with
  // the notes about what it is about. An admin adds, corrects and forgets
  // notes; a forgotten or replaced note stays 30 days to be restored, and
  // deleting it then deletes it for good.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { newest, STALE } from "../lib/newest";
  import { itemPath } from "../lib/route";
  import { agents, task as line, type Task } from "../lib/task";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";

  type Note = components["schemas"]["Note"];
  type App = components["schemas"]["App"];

  let { tasks, apps, title }: { tasks: Task[]; apps: App[]; title: (app: string) => string } = $props();
  const MAX = 500;

  let notes = $state<Note[] | null>(null);
  let failed = $state("");
  const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(api.GET("/v0/notes"));
      if (answer === STALE) return;
      notes = must(answer);
      failed = "";
    } catch (e) {
      failed = msg(e);
    }
  }
  $effect(() => {
    load();
    const i = setInterval(load, 15000);
    return () => clearInterval(i);
  });

  // One group per scope, in the API's order (cell first, then by app).
  const groups = $derived.by(() => {
    const out: { key: string; app: string; live: Note[]; old: Note[] }[] = [];
    for (const n of notes ?? []) {
      const key = `${n.scope.kind}/${n.scope.name}`;
      let g = out.find((x) => x.key === key);
      if (!g) out.push((g = { key, app: n.scope.name, live: [], old: [] }));
      (n.retiredAt ? g.old : g.live).push(n);
    }
    return out;
  });
  const live = $derived(groups.reduce((s, g) => s + g.live.length, 0));
  const byTask = $derived(new Map(tasks.map((t) => [t.name, t])));
  const byApp = $derived(new Map(apps.map((a) => [a.name, a])));

  // One request at a time; the list is read again after it, so what shows
  // is what the API holds.
  let busy = $state("");
  let actFailed = $state("");
  async function act(id: string, run: () => Promise<unknown>) {
    busy = id;
    actFailed = "";
    try {
      await run();
      await load();
      return true;
    } catch (e) {
      actFailed = msg(e);
      return false;
    } finally {
      busy = "";
    }
  }
  const path = (id: string) => ({ params: { path: { id } } });
  const forget = (n: Note) => act(n.id, async () => must(await api.DELETE("/v0/notes/{id}", path(n.id))));
  const restore = (n: Note) => act(n.id, async () => must(await api.POST("/v0/notes/{id}/restore", path(n.id))));
  // Deleting a retired note is for good, so it asks once more, and it is
  // its own operation: a Forget on a stale row never deletes (409).
  let confirming = $state("");
  const purge = (n: Note) => {
    confirming = "";
    act(n.id, async () => must(await api.POST("/v0/notes/{id}/purge", path(n.id))));
  };

  // The drawer: a new note (about the cell or an app) or a correction.
  // While a save is on its way it neither closes nor reopens, so the answer
  // closes the form it was sent from.
  let form = $state<{ id: string; app: string; text: string } | null>(null);
  const close = () => {
    if (!busy) form = null;
  };
  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (!form) return;
    const { id, app, text } = form;
    const ok = await act(id || "new", async () =>
      must(id ? await api.PUT("/v0/notes/{id}", { ...path(id), body: { text } }) : await api.POST("/v0/notes", { body: app ? { text, app } : { text } })),
    );
    if (ok) form = null;
  }
</script>

{#snippet by(n: Note)}
  {@const t = n.task ? byTask.get(n.task) : undefined}
  {#if n.writerKind === "person"}{n.writer}{:else if t}{agents[t.kind].name} agent in <a href={itemPath("/agents", t.name)}>{line(t, title(t.app ?? ""))}</a>{:else}An agent{#if n.task}, task <span class="mono">{n.task}</span>{/if}{/if}, {ago(n.createdAt)}
{/snippet}

<section class="sec" aria-labelledby="h-memory">
  <div class="sec-head">
    <h2 id="h-memory">Memory</h2>
    <span>{notes ? `${live} ${live === 1 ? "note" : "notes"} every task starts with` : ""}</span>
    <span class="end"><Button kind="outline" size="sm" disabled={!!busy} onclick={() => { actFailed = ""; form = { id: "", app: "", text: "" }; }}>Add a note</Button></span>
  </div>
  {#if failed}<p class="fail" role="alert">The notes cannot be read: {failed}</p>{/if}
  {#if actFailed && !form}<p class="fail" role="alert">{actFailed}</p>{/if}
  {#if notes}
    <ul class="list">
      {#each groups as g (g.key)}
        <li class="scope">
          <div class="about">
            {#if g.app}<Logo app={byApp.get(g.app) ?? { name: g.app }} title={title(g.app)} size={26} />{:else}<Tile icon="cell" size={26} />{/if}
            <strong>{g.app ? title(g.app) : "The whole cell"}</strong>
            <small>{g.app ? "tasks about this app read these" : "every task reads these"}</small>
          </div>
          <ul class="notes">
            {#each g.live as n (n.id)}
              <li>
                <span class="txt"><span class="text">{n.text}</span><small>{@render by(n)}</small></span>
                <Tag tone={n.writerKind === "agent" ? "agent" : "neutral"}>{n.writerKind === "agent" ? "Agent" : "Person"}</Tag>
                <span class="acts">
                  <Button kind="plain" size="sm" disabled={!!busy} onclick={() => { actFailed = ""; form = { id: n.id, app: g.app, text: n.text }; }}>Correct</Button>
                  <Button kind="plain" size="sm" disabled={!!busy} onclick={() => forget(n)}>Forget</Button>
                </span>
              </li>
            {/each}
            {#if !g.live.length}<li class="none">No live note.</li>{/if}
          </ul>
          {#if g.old.length}
            <details>
              <summary>{g.old.length} forgotten or replaced, kept 30 days</summary>
              <ul class="notes old">
                {#each g.old as n (n.id)}
                  <li>
                    <span class="txt"><span class="text">{n.text}</span><small>{@render by(n)}; {n.retiredBy ? `retired by ${n.retiredBy}` : "retired"} {ago(n.retiredAt)}</small></span>
                    <span class="acts">
                      <Button kind="plain" size="sm" disabled={!!busy} onclick={() => restore(n)}>Restore</Button>
                      {#if confirming === n.id}
                        <Button kind="warn" size="sm" disabled={!!busy} onclick={() => purge(n)}>Yes, delete for good</Button>
                        <Button kind="plain" size="sm" onclick={() => (confirming = "")}>Cancel</Button>
                      {:else}
                        <Button kind="warn" size="sm" disabled={!!busy} onclick={() => (confirming = n.id)}>Delete for good</Button>
                      {/if}
                    </span>
                  </li>
                {/each}
              </ul>
            </details>
          {/if}
        </li>
      {/each}
      {#if !groups.length}
        <li class="empty">No note yet. Agents keep what they learn here, and every later task about the same app starts with it.</li>
      {/if}
    </ul>
  {:else if !failed}
    <p class="empty plain">Reading the notes</p>
  {/if}
</section>

{#if form}
  <Drawer title={form.id ? "Correct a note" : "Add a note"} subtitle="Agents read it at the start of every task about what it is about. An agent cannot change a note a person wrote." onclose={close}>
    <form class="form" onsubmit={save}>
      {#if actFailed}<p class="fail" role="alert">{actFailed}</p>{/if}
      {#if !form.id}
        <label class="field">About
          <select bind:value={form.app}>
            <option value="">The whole cell</option>
            {#each apps as a (a.name)}<option value={a.name}>{title(a.name)}</option>{/each}
          </select>
        </label>
      {/if}
      <label class="field">Note
        <textarea bind:value={form.text} required maxlength={MAX} rows="5" placeholder="One fact, with its evidence: e.g. Backups go to the office NAS; restarts only after 18:00."></textarea>
        <small>{form.text.trim().length} of {MAX} characters</small>
      </label>
      <div class="buttons">
        <Button type="submit" disabled={!!busy || !form.text.trim()}>{form.id ? "Save the correction" : "Keep the note"}</Button>
        <Button kind="plain" disabled={!!busy} onclick={close}>Cancel</Button>
      </div>
    </form>
  </Drawer>
{/if}

<style>
  .scope {
    display: grid;
    gap: 10px;
    padding: 14px 16px;
  }
  .about {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .about small,
  .txt small,
  .none,
  summary {
    color: var(--color-muted);
    font-size: 12.5px;
  }
  .notes {
    display: grid;
    gap: 2px;
    margin: 0;
    padding: 0 0 0 36px;
    list-style: none;
  }
  .notes > li {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 6px 0;
  }
  .notes > li + li {
    border-top: 1px solid var(--color-line);
  }
  .txt {
    display: grid;
    flex: 1;
    gap: 2px;
    min-width: 0;
  }
  .text {
    overflow-wrap: anywhere;
    white-space: pre-line;
  }
  .old .text {
    color: var(--color-muted);
    text-decoration: line-through;
  }
  .acts {
    display: flex;
    flex: none;
    gap: 4px;
  }
  details {
    padding-left: 36px;
  }
  summary {
    cursor: pointer;
  }
  .form {
    display: grid;
    gap: 16px;
  }
  .field small {
    color: var(--color-muted);
  }
  .field textarea {
    resize: vertical;
    font-family: inherit;
  }
  .buttons {
    display: flex;
    gap: 8px;
    margin-top: 4px;
  }
  @media (max-width: 640px) {
    .notes > li {
      flex-wrap: wrap;
    }
    .notes,
    details {
      padding-left: 0;
    }
  }
  @media (max-width: 720px) {
    /* Text on the full width; the chip and the buttons on a line below. */
    .txt {
      flex: 1 1 100%;
    }
    .acts {
      flex-wrap: wrap;
    }
    .notes > li {
      gap: 6px 10px;
    }
  }
</style>
