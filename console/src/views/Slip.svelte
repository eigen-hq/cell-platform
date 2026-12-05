<script lang="ts">
  // One change waiting for a yes, as a row: who asked, what happens to which
  // app, why; the plan (steps, risk, what protects it) opens below. Who
  // decides is the API's to say (mayDecide): anyone else sees the plan alone.
  import { api, must } from "../lib/api/client";
  import { backupOf, checkLine, grants, groupsOf, headline, onFail, rollbackLine, safety, steps, triedLine, type Change } from "../lib/change";
  import { itemPath } from "../lib/route";
  import { ago } from "../lib/time";
  import type { components } from "../lib/api/schema";
  import Avatar from "../lib/ui/Avatar.svelte";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import { agentIcon } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";
  import CheckEditor from "./CheckEditor.svelte";

  let {
    change: c,
    title,
    admin,
    app,
    ondecided,
  }: { change: Change; title: string; admin: boolean; app?: { name: string; spec?: unknown }; ondecided: () => void } = $props();
  let busy = $state(false);
  let declining = $state(false);
  let plan = $state(false);
  let failed = $state("");
  // Why the person declines, if they say: the agent hears it (E-178).
  let reason = $state("");
  // The checks as the decider edits them, sent with the approval (E-313);
  // null keeps the proposed ones.
  let draft = $state<components["schemas"]["Check"][] | null>(null);
  let draftOk = $state(true);
  const editable = $derived(c.mayDecide && ["update", "install", "restart"].includes(c.action));

  async function decide(verb: "approve" | "reject") {
    busy = true;
    failed = "";
    try {
      const path = { params: { path: { name: c.name } } };
      const why = reason.trim();
      must(
        await (verb === "approve"
          ? api.POST("/v0/changes/{name}/approve", { ...path, body: { revision: c.revision ?? "", ...(draft ? { checks: draft } : {}) } })
          : api.POST("/v0/changes/{name}/reject", why ? { ...path, body: { reason: why } } : path)),
      );
      ondecided();
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
      declining = false;
    }
  }

  const agent = $derived(c.requester.kind === "Agent");
  const who = $derived(agent ? `${c.requester.name[0]!.toUpperCase()}${c.requester.name.slice(1)}` : c.requester.name);
  const groups = $derived(groupsOf(c));
  const version = $derived(c.action === "update" && c.patch && typeof (c.patch as Record<string, unknown>).version === "string" ? String((c.patch as Record<string, unknown>).version) : "");
  const shown = $derived(c.replace ?? c.patch);
  const patch = $derived(shown && Object.keys(shown).length ? JSON.stringify(shown, null, 2) : "");
  const loss = $derived(rollbackLine(draft ? { ...c, checks: draft as Change["checks"] } : c));
  const tried = $derived(triedLine(c));
</script>

<article class="slip" aria-label={headline(c, title)}>
  <div class="in">
  <div class="who">
    {#if agent}<Tile icon={agentIcon(c.requester.name)} tone="agent" size={30} />{:else}<Avatar name={who} size={30} />{/if}
    <span>
      <strong>{agent ? `${who} agent` : who}</strong>
      <small>{c.mayDecide ? "Waiting for you" : "Waiting for an admin"}</small>
    </span>
  </div>
  <div class="what">
    <Logo app={app ?? { name: c.app }} {title} />
    <span class="txt">
      <span class="head">{headline(c, title).replace(/ to \S+$/, version ? "" : "$&")}{#if version}<span class="mono ver">to {version}</span>{/if}</span>
      <span class="why">{c.reason || `${agent ? "Proposed" : "Asked for"} ${ago(c.createdAt)}.`}</span>
    </span>
  </div>
  <div class="act">
    {#if c.mayDecide && declining}
      <Button kind="warn" disabled={busy} onclick={() => decide("reject")}>Yes, decline</Button>
      <Button kind="plain" disabled={busy} onclick={() => (declining = false)}>Keep it</Button>
    {:else if c.mayDecide}
      <Button disabled={busy || (draft !== null && !draftOk)} onclick={() => decide("approve")}>{draft ? "Approve with these checks" : "Approve"}</Button>
      <Button kind="outline" disabled={busy} onclick={() => (declining = true)}>Decline</Button>
    {/if}
    <Button kind="plain" aria-expanded={plan} onclick={() => (plan = !plan)}>{plan ? "Hide the plan" : "See the plan"}</Button>
  </div>
  {#if c.mayDecide && declining}
    <label class="field reason">Why, optional{c.task && admin ? ": the agent that proposed it hears it" : ""}
      <textarea bind:value={reason} maxlength={1000} rows="2" disabled={busy} placeholder="e.g. Not during office hours; try after 18:00."></textarea>
    </label>
  {/if}
  {#if failed}<p class="fail" role="alert">{failed}</p>{/if}
  {#if plan}
    <div class="plan">
      <ol aria-label="What happens after a yes">
        {#each steps(c) as s, i (s)}<li><span class="mono">{i + 1}</span>{s}</li>{/each}
      </ol>
      <p class="facts">
        <Tag tone={c.risk === "low" ? "neutral" : "warn"}>{c.risk} risk</Tag>
        <span><Icon name="shield" size={13} stroke={2} />{safety(c)}</span>
        {#if c.action === "restore"}<span><Icon name="restore" size={13} stroke={2} />Back to {backupOf(c)}</span>{/if}
        {#if groups}<span><Icon name="users" size={13} stroke={2} />Open to {groups.length ? groups.join(", ") : "everyone"}</span>{/if}
      </p>
      {#if tried}<p class="loss" class:warn={c.tried?.phase === "Failed" || c.tried?.phase === "RolledBack"}><Icon name="copy" size={13} stroke={2} />{tried}.</p>{/if}
      {#if loss}<p class="loss" class:warn={c.rollback?.kind === "restore"}><Icon name="restore" size={13} stroke={2} />{loss}.</p>{/if}
      {#if grants(c).length}
        <ul class="gets" aria-label="What the app gets">
          {#each grants(c) as g (g.text)}<li class:warn={g.warn}><Icon name={g.icon} size={13} stroke={2} />{g.text}</li>{/each}
        </ul>
      {/if}
      {#if draft}
        <div class="checks">
          <CheckEditor checks={c.checks} onchange={(k, ok) => ((draft = k), (draftOk = ok))} />
          <p>{draft.length ? `${onFail({ ...c, checks: draft as Change["checks"] })}.` : "No checks: the health check alone decides."}</p>
          <span><Button kind="plain" size="sm" onclick={() => (draft = null)}>Keep the proposed checks</Button></span>
        </div>
      {:else if c.checks.length || editable}
        <div class="checks">
          {#if c.checks.length}
            <ul aria-label="Checks after the health check">
              {#each c.checks as k, i (i)}<li><Icon name="pulse" size={13} stroke={2} />{checkLine(k)}</li>{/each}
            </ul>
            <p>{onFail(c)}.</p>
          {/if}
          {#if editable}<span><Button kind="outline" size="sm" onclick={() => ((draft = []), (draftOk = true))}>{c.checks.length ? "Edit the checks" : "Add checks"}</Button></span>{/if}
        </div>
      {/if}
      {#if patch}
        <details class="raw"><summary>{c.replace ? "The whole manifest it writes (a null stays a null)" : c.action === "install" ? "The manifest" : "The exact change"}</summary><pre class="mono">{patch}</pre></details>
      {/if}
      <p class="ref">
        <span class="mono">{c.name}</span>, {agent ? "proposed" : "asked"} {ago(c.createdAt)}
        {#if c.task && admin}<a class="go" href={itemPath("/agents", c.task)}>How the agent got there<Icon name="right" size={13} stroke={2} /></a>{/if}
      </p>
    </div>
  {/if}
  </div>
</article>

<style>
  /* The slip sizes itself by the room it gets (a list row, an option box),
     not by the window. */
  .slip {
    container-type: inline-size;
    background: var(--color-surface);
  }
  .in {
    display: grid;
    grid-template-columns: 200px minmax(0, 1fr) auto;
    align-items: center;
    gap: 14px 24px;
    padding: 20px 22px;
  }
  .who,
  .what {
    display: flex;
    align-items: center;
    gap: 11px;
    min-width: 0;
  }
  .what {
    gap: 14px;
  }
  .who strong,
  .who small {
    display: block;
  }
  .who strong {
    font-weight: 500;
  }
  .who small {
    font-size: 12.5px;
    color: var(--color-agent-ink);
  }
  .txt {
    min-width: 0;
  }
  .head {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 4px 10px;
    font-size: 15px;
    font-weight: 500;
  }
  .ver {
    font-size: 12.5px;
    font-weight: 400;
    color: var(--color-text);
  }
  .why {
    display: block;
    margin-top: 2px;
    color: var(--color-text);
  }
  .act {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }
  .fail,
  .reason,
  .plan {
    grid-column: 2 / -1;
    margin: 0;
  }
  .reason textarea {
    resize: vertical;
    font-family: inherit;
  }
  .plan {
    display: grid;
    gap: 14px;
    padding-top: 6px;
  }
  ol {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  ol li {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 30px;
    padding: 0 12px 0 6px;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-control);
    font-size: 13px;
  }
  ol li span {
    width: 20px;
    height: 20px;
    border-radius: 6px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    background: var(--color-tile);
    font-size: 11px;
    color: var(--color-text);
  }
  .facts {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 18px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .facts > span {
    display: inline-flex;
    align-items: center;
    gap: 7px;
  }
  .loss {
    display: flex;
    align-items: baseline;
    gap: 7px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .loss :global(svg) {
    flex: none;
    align-self: center;
  }
  .loss.warn {
    color: var(--color-warn-text);
  }
  .checks {
    display: grid;
    gap: 6px;
    font-size: 13px;
  }
  .checks ul {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 18px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .checks li {
    display: inline-flex;
    align-items: center;
    gap: 7px;
  }
  .checks p {
    margin: 0;
    color: var(--color-muted);
  }
  pre {
    margin: 0;
    padding: 12px 14px;
    border-radius: var(--radius-tile);
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 12px;
    overflow-x: auto;
  }
  .ref {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 14px;
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  @container (max-width: 760px) {
    .in {
      grid-template-columns: minmax(0, 1fr);
    }
    .fail,
    .reason,
    .plan {
      grid-column: 1;
    }
  }
  .gets {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 6px 18px;
    margin: 0;
    padding: 0;
    list-style: none;
    font-size: 13px;
  }
  .gets li {
    display: flex;
    align-items: center;
    gap: 7px;
    color: var(--color-text);
  }
  .gets li.warn {
    color: var(--color-warn-text);
    font-weight: 500;
  }
  .raw summary {
    cursor: pointer;
    font-size: 13px;
    color: var(--color-text);
  }
  .raw pre {
    margin-top: 8px;
  }
</style>
