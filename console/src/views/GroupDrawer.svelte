<script module lang="ts">
  import type { components } from "../lib/api/schema";
  type Kind = components["schemas"]["GroupKind"];
  export const KINDS = [
    ["group", "Group"],
    ["department", "Department"],
    ["team", "Team"],
  ] as const satisfies readonly (readonly [Kind, string])[];
  export const kindHint: Record<Kind, string> = {
    group: "Everyone in it gets its apps.",
    department: "Holds teams. Everyone in its teams gets its apps too.",
    team: "Belongs to a department and gets its apps too.",
  };
</script>

<script lang="ts">
  // One group in a drawer: its members (tick to change), the apps it gets
  // and its kind. Changing members or the kind takes effect at once in the
  // identity; it is not an app change, so it needs no approval.
  import { api, must } from "../lib/api/client";
  import { untrack } from "svelte";
  import { begin, changes, saved, snapshot, startOver, stateOf, toggle, type Edit } from "../lib/draft";
  import Avatar from "../lib/ui/Avatar.svelte";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";

  type Group = components["schemas"]["Group"];
  type User = components["schemas"]["User"];

  let {
    group,
    people,
    apps,
    inherited,
    departments,
    teams,
    onclose,
    onchange,
  }: {
    group: Group;
    people: User[];
    apps: string[];
    // The apps it gets through its department, the departments it may join
    // and its own teams.
    inherited: string[];
    departments: string[];
    teams: string[];
    onclose: () => void;
    onchange: (saved?: Group) => void;
  } = $props();
  // The edit and the membership it builds on. Each load hands in a new
  // group object; a failed or dropped reload hands in none.
  // svelte-ignore state_referenced_locally
  let e = $state<Edit>(begin(group.members));
  let note = $state<{ text: string; bad?: boolean } | null>(null);
  let busy = $state(false);
  const members = $derived(e.draft);
  const edit = $derived(stateOf(e));
  const changed = $derived(edit !== "clean");
  // The kind and department as a one-item list, so the members' draft
  // guards them against someone else's change too.
  const placeOf = (k: Kind, p = "") => [JSON.stringify([k, k === "team" ? p : ""])];
  // svelte-ignore state_referenced_locally
  let pe = $state<Edit>(begin(placeOf(group.kind, group.parent)));
  // svelte-ignore state_referenced_locally
  let kind = $state<Kind>(group.kind);
  // svelte-ignore state_referenced_locally
  let parent = $state(group.parent ?? "");
  const place = $derived(stateOf({ ...pe, draft: placeOf(kind, parent) }));
  const moved = $derived(place !== "clean");
  // Takes an edit and shows its pick.
  function adopt(next: Edit) {
    pe = next;
    [kind, parent] = JSON.parse(next.draft[0] ?? "");
  }
  // A department with teams stays one until they move.
  const held = $derived(teams.length > 0 && kind !== "department");
  // svelte-ignore state_referenced_locally
  let last = group;
  $effect(() => {
    const g = group;
    if (g !== last) {
      last = g;
      e = snapshot(untrack(() => e), g.members);
      untrack(() => adopt(snapshot({ ...pe, draft: placeOf(kind, parent) }, placeOf(g.kind, g.parent))));
    }
  });

  async function save() {
    busy = true;
    note = null;
    try {
      const g = must(await api.PATCH("/v0/groups/{name}/members", { params: { path: { name: group.name } }, body: changes(e) }));
      e = saved(g.members);
      note = { text: "Saved. The members get the group's apps at their next sign-in." };
      onchange(g);
    } catch (err) {
      note = { text: err instanceof Error ? err.message : String(err), bad: true };
      // Someone may have changed the group: load it, so the edit shows the conflict.
      onchange();
    } finally {
      busy = false;
    }
  }

  async function setKind() {
    busy = true;
    note = null;
    try {
      const g = must(await api.PATCH("/v0/groups/{name}", { params: { path: { name: group.name } }, body: { kind, parent: kind === "team" ? parent : undefined } }));
      note = {
        text: g.kind === "team" ? `Now a team of ${g.parent}. Its people get ${g.parent}'s apps at their next sign-in.` : g.kind === "department" ? "Now a department. Add teams to it from their own page or as new groups." : "Now a plain group with its own apps only.",
      };
      adopt(saved(placeOf(g.kind, g.parent)));
      onchange(g);
    } catch (err) {
      note = { text: err instanceof Error ? err.message : String(err), bad: true };
      // Someone may have changed the group: load it, so the edit shows the conflict.
      onchange();
    } finally {
      busy = false;
    }
  }
</script>

<Drawer
  title={group.name}
  subtitle="{members.length} {members.length === 1 ? 'person' : 'people'}{apps.length ? `, gets ${apps.join(', ')}` : ''}{inherited.length ? `, from ${group.parent}: ${inherited.join(', ')}` : ''}"
  {onclose}
>
  {#if note}<p class="note" class:fail={note.bad} role="status">{note.text}</p>{/if}
  <section aria-labelledby="g-members">
    <h3 id="g-members">Members <span>{group.kind === "department" ? "tick who belongs directly; its teams keep their own" : "tick who belongs"}</span></h3>
    <ul class="people">
      {#each people as p (p.username)}
        <li>
          <label class="row" class:on={members.includes(p.username)}>
            <input type="checkbox" checked={members.includes(p.username)} disabled={busy} onchange={() => (e = toggle(e, p.username))} />
            <Avatar name={p.name || p.username} size={26} />
            <span><strong>{p.name || p.username}</strong><small>{p.username}</small></span>
          </label>
        </li>
      {:else}
        <li class="empty">No person yet.</li>
      {/each}
    </ul>
    {#if edit === "conflict"}
      <p class="note warn" role="status">Someone else changed this group meanwhile. Saving applies only your ticks; start over to see who is in it now.</p>
    {/if}
    <div class="buttons">
      <Button onclick={save} disabled={!changed || busy}>{busy ? "Saving" : "Save members"}</Button>
      {#if edit !== "clean"}<Button kind="plain" onclick={() => (e = startOver(e))}>Start over</Button>{/if}
    </div>
  </section>
  <section aria-labelledby="g-kind">
    <h3 id="g-kind">Kind <span>{kindHint[kind]}</span></h3>
    <div><Segmented label="Kind" options={KINDS} bind:value={kind} /></div>
    {#if kind === "team"}
      <label class="field">Department
        <select bind:value={parent} disabled={busy}>
          <option value="" disabled>{departments.length ? "Pick one" : "No other department yet"}</option>
          {#each departments as d (d)}<option value={d}>{d}</option>{/each}
        </select>
      </label>
    {/if}
    {#if held}<p class="note warn" role="status">Its teams {teams.join(", ")} belong to it. Move them first.</p>{/if}
    {#if place === "conflict"}
      <p class="note warn" role="status">Someone else changed its kind meanwhile: it is a {group.kind}{group.parent ? ` of ${group.parent}` : ""} now. Saving sets yours; start over to keep theirs.</p>
    {/if}
    <div class="buttons">
      <Button onclick={setKind} disabled={!moved || busy || held || (kind === "team" && !parent)}>{busy ? "Saving" : "Save kind"}</Button>
      {#if moved}<Button kind="plain" onclick={() => adopt(startOver({ ...pe, draft: placeOf(kind, parent) }))}>Start over</Button>{/if}
    </div>
  </section>
</Drawer>

<style>
  section {
    display: grid;
    gap: 12px;
  }
  section + section {
    margin-top: 28px;
    padding-top: 20px;
    border-top: 1px solid var(--color-line);
  }
  h3 {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 10px;
    margin: 0;
    font-size: 15px;
    font-weight: 500;
  }
  h3 span {
    font-size: 13px;
    font-weight: 400;
    color: var(--color-muted);
  }
  .people {
    margin: 0;
    padding: 0;
    list-style: none;
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
    overflow: hidden;
  }
  .people > li + li {
    border-top: 1px solid var(--color-hairline);
  }
  label.row {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 10px 16px;
    cursor: pointer;
  }
  label.row.on {
    background: var(--color-ok-tile);
  }
  input {
    accent-color: var(--color-ok);
  }
  .row strong,
  .row small {
    display: block;
  }
  .row strong {
    font-weight: 500;
  }
  .row small {
    color: var(--color-text);
    font-size: 12.5px;
  }
  .buttons {
    display: flex;
    gap: 8px;
  }
  .note {
    margin: 0 0 16px;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-ok-tile);
  }
  .note.fail,
  .note.warn {
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
  .note.warn {
    margin: 0;
  }
  @media (max-width: 720px) {
    h3 {
      gap: 2px 10px;
    }
    .buttons {
      flex-wrap: wrap;
    }
    label.row {
      min-height: 44px;
    }
  }
</style>
