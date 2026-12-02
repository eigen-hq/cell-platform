<script lang="ts">
  // One agent in a drawer (E-201): its model, its added instructions,
  // how many tasks it works on at once and which of its changes wait for
  // a person where they would apply themselves (E-205). A model counts from its next call,
  // the rest from its next task.
  // What it takes and may call comes with the release.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";

  type Agent = components["schemas"]["Agent"];
  let { agent, title, onclose, onsaved }: { agent: Agent; title: string; onclose: () => void; onsaved: (a: Agent) => void } = $props();

  const MAX = 8192;
  const values = (a: Agent) => ({
    model: a.model ?? "",
    instructions: a.instructions,
    maxTasks: a.maxTasks ?? 3,
    askUpdate: !!a.askFirst?.includes("update"),
    askRestart: !!a.askFirst?.includes("restart"),
  });
  type Kind = "update" | "restart";
  const asks = (f: { askUpdate: boolean; askRestart: boolean }): Kind[] => [...(f.askUpdate ? (["update"] as const) : []), ...(f.askRestart ? (["restart"] as const) : [])];
  // A save sends what changed since the drawer opened or last saved, not
  // since the roster last refreshed: another admin's change stays.
  // svelte-ignore state_referenced_locally
  let base = $state(values(agent));
  // svelte-ignore state_referenced_locally
  let form = $state(values(agent));
  let note = $state<{ text: string; bad?: boolean } | null>(null);
  let busy = $state(false);
  // The cell's model, as the empty field's hint. No list of models: a price
  // list holds retired ones too.
  let cellModel = $state("");
  $effect(() => {
    api
      .GET("/v0/models")
      .then((m) => (cellModel = must(m).model ?? ""))
      .catch(() => {}); // Only the hint.
  });

  const body = $derived({
    ...(form.model.trim() !== base.model && { model: form.model.trim() }),
    ...(form.instructions !== base.instructions && { instructions: form.instructions }),
    ...(form.maxTasks !== base.maxTasks && { maxTasks: form.maxTasks }),
    ...((form.askUpdate !== base.askUpdate || form.askRestart !== base.askRestart) && { askFirst: asks(form) }),
  });
  const changed = $derived(Object.keys(body).length > 0);

  async function save(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    note = null;
    try {
      const a = must(await api.PATCH("/v0/agents/{name}", { params: { path: { name: agent.name } }, body }));
      note = { text: "Saved. A model counts from the agent's next call, the rest from its next task." };
      base = values(a);
      form = values(a);
      onsaved(a);
    } catch (err) {
      note = { text: err instanceof Error ? err.message : String(err), bad: true };
    } finally {
      busy = false;
    }
  }
</script>

<Drawer title="Edit {title}" subtitle="Its model, what it is told and how much it does at once. A model counts from its next call, the rest from its next task." {onclose}>
  <form class="form" onsubmit={save}>
    {#if note}<p class="note" class:fail={note.bad} role="status">{note.text}</p>{/if}
    <label class="field">Model
      <input class="mono" bind:value={form.model} maxlength="128" pattern="[A-Za-z0-9._:\/@\-]+" placeholder={cellModel ? `${cellModel}, the cell's model` : "The cell's model"} disabled={busy} />
      <small>Empty for the cell's model. A model of the same provider; while a budget is set, it needs a price under Organization, Models.</small>
    </label>
    <label class="field">Instructions
      <textarea bind:value={form.instructions} maxlength={MAX} rows="6" placeholder="Added to what it is told for every task: e.g. Answer in German; restarts only after 18:00." disabled={busy}></textarea>
      <small>{form.instructions.length} of {MAX} characters</small>
    </label>
    <label class="field">Tasks at once
      <input type="number" bind:value={form.maxTasks} min="1" max="20" required disabled={busy} />
      <small>1 to 20. More runs work in parallel and spends faster.</small>
    </label>
    <fieldset class="field asks">
      <legend>Ask first</legend>
      <label><input type="checkbox" bind:checked={form.askUpdate} disabled={busy} /> Updates</label>
      <label><input type="checkbox" bind:checked={form.askRestart} disabled={busy} /> Restarts</label>
      <small>A restart, or an update of only the version, tag, digest, title or resources, can apply itself when an admin asked for it. Ticked, it waits for a person. Configuration, installs, removals and restores always wait.</small>
    </fieldset>
    <div class="buttons">
      <Button type="submit" disabled={!changed || busy}>{busy ? "Saving" : "Save"}</Button>
      <Button kind="plain" disabled={busy} onclick={onclose}>Close</Button>
    </div>
  </form>
</Drawer>

<style>
  .form {
    display: grid;
    gap: 16px;
  }
  .field small {
    color: var(--color-muted);
  }
  .asks {
    display: grid;
    gap: 6px;
    border: 0;
    margin: 0;
    padding: 0;
  }
  .asks label {
    display: flex;
    gap: 8px;
    align-items: center;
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
  .note {
    margin: 0;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-ok-tile);
  }
  .note.fail {
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
</style>
