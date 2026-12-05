<script lang="ts">
  // The agents of the cell: who they are and what they work on, the ask box,
  // and the work board (running tasks first, then finished ones). One task
  // opens as its own page under /agents/<task>: what it was asked, every API
  // call it made, its answer and the changes it proposed.
  import { tick, untrack } from "svelte";
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { ended, headline, type Change } from "../lib/change";
  import { plain, type Known } from "../lib/prose";
  import { suggest } from "../lib/suggest";
  import { follow, hear, quiet, settled, type RunEvent } from "../lib/live";
  import { coalesce, newest, STALE } from "../lib/newest";
  import { tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import {
    agentFor,
    agentName,
    asksAgent,
    crew,
    depthFor,
    depthOf,
    depths,
    findingsTitle,
    findingState,
    looseChanges,
    optionKey,
    reaches,
    receiptWord,
    stages,
    task as line,
    taskState,
    transcriptHolds,
    withTranscript,
    type Depth,
    type Stage,
    type Task,
  } from "../lib/task";
  import { reader, type Reading } from "../lib/readaloud";
  import { plural } from "../lib/text";
  import { lasted, turns, type Step } from "../lib/thread";
  import { ago, stamp } from "../lib/time";
  import Avatar from "../lib/ui/Avatar.svelte";
  import Button from "../lib/ui/Button.svelte";
  import Files, { type FileChip } from "../lib/ui/Files.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import { agentIcon, type IconName } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Prose from "../lib/ui/Prose.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";
import ModelRoom from "../lib/ui/ModelRoom.svelte";
import WebAccess from "./WebAccess.svelte";
  import AgentDrawer from "./AgentDrawer.svelte";
  import AnswerBlocks from "./AnswerBlocks.svelte";
  import Composer from "./Composer.svelte";
  import Memory from "./Memory.svelte";
  import Slip from "./Slip.svelte";
  import Work from "./Work.svelte";

  type App = components["schemas"]["App"];
  type Entry = components["schemas"]["TranscriptEntry"];
  type Agent = components["schemas"]["Agent"];

  let { open, admin = false }: { open?: string; admin?: boolean } = $props();
  let tasks = $state<Task[] | null>(null);
  // The cell's agents (E-160), for admins; others see the fixed crew.
  let roster = $state<Agent[] | null>(null);
  let apps = $state<App[]>([]);
  let changes = $state<Change[]>([]);
  let titles = $state<Map<string, string>>(new Map());
  let failed = $state("");
  // The task page: the one task, loaded on its own.
  let t = $state<Task | null>(null);
  // The parent of a child that asks back: whether it still answers (E-170).
  let parents = $state<Task[]>([]);
  // Act on an answer: the reply box starts with what the person means.
  let composer = $state<Composer>();
  const about = (text: string) => composer?.pick(text);
  let taskFailed = $state("");
  // Its transcript, from the platform database: the task shows without it.
  let entries = $state<Entry[] | null>(null);
  let entriesFailed = $state("");
  // What its model says in its turn as it comes, until the transcript holds it (E-248).
  let heard = $state(quiet);

  const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

  // What both pages need besides the tasks: apps (logos, titles) and the
  // changes (what a task proposed, and whether it still waits).
  async function context() {
    const [c, a, k] = await Promise.all([api.GET("/v0/changes"), api.GET("/v0/apps"), api.GET("/v0/catalog")]);
    const list = must(a);
    return {
      c: must(c),
      list,
      titles: new Map([...must(k).map((e) => [e.name, e.title] as const), ...list.map((x) => [x.name, x.title || x.name] as const)]),
    };
  }
  function keep(x: Awaited<ReturnType<typeof context>>) {
    changes = x.c;
    apps = x.list;
    titles = x.titles;
  }

  const listGuard = newest();
  async function loadList() {
    try {
      const answer = await listGuard(Promise.all([api.GET("/v0/tasks"), context(), api.GET("/v0/agents")]));
      if (answer === STALE) return;
      tasks = must(answer[0]);
      keep(answer[1]);
      roster = answer[2].response.status === 403 ? null : must(answer[2]);
      failed = "";
    } catch (e) {
      failed = msg(e);
    }
  }

  const taskGuard = newest();
  async function loadTask(name: string) {
    try {
      const answer = await taskGuard(
        Promise.all([
          withTranscript(
            () => api.GET("/v0/tasks/{name}", { params: { path: { name } } }).then(must),
            // A settled task keeps the transcript it showed until it moves.
            (now) =>
              entries && !entriesFailed && transcriptHolds(t, now)
                ? Promise.resolve(entries)
                : api.GET("/v0/tasks/{name}/items", { params: { path: { name } } }).then(must),
          ).then(async (x) => {
            const up = x.task.phase === "WaitingForInput" ? x.task.parent : undefined;
            const p = up ? await api.GET("/v0/tasks/{name}", { params: { path: { name: up } } }) : null;
            return { ...x, parents: !p || p.response.status === 404 ? [] : [must(p)] };
          }),
          context(),
        ]),
      );
      if (answer === STALE) return;
      parents = answer[0].parents;
      t = answer[0].task;
      keep(answer[1]);
      entries = answer[0].items;
      heard = settled(heard);
      entriesFailed = answer[0].err;
      taskFailed = "";
    } catch (e) {
      taskFailed = msg(e);
    }
  }
  const reloadTask = () => open && loadTask(open);

  // Stop (E-101): the task fails at once and its agent ends its run; a
  // reply goes on from the conversation.
  let stopping = $state(false);
  let stopFailed = $state("");
  async function stop(name: string) {
    stopping = true;
    stopFailed = "";
    try {
      must(await api.POST("/v0/tasks/{name}/stop", { params: { path: { name } } }));
      await reloadTask();
    } catch (e) {
      stopFailed = msg(e);
    } finally {
      stopping = false;
    }
  }

  // Read aloud (E-210): the voice in the cell reads the answer.
  let reading = $state<Reading>({ playing: false, fetching: false, held: false, failed: "" });
  const read = reader(
    async (text, signal) => must(await api.POST("/v0/speech", { body: { text: text.slice(0, 5000) }, parseAs: "blob", signal })),
    (r) => (reading = r),
  );
  $effect(() => read.hush);

  // A setting the agent proposed (E-202): a person approves it with the
  // credentials it needs, which go only to the setting, or rejects it with a
  // reply. So also a call of an outside tool (E-203), which goes once.
  type Proposal = NonNullable<Task["proposal"]>;
  const proposalTitle: Record<Proposal["operation"], string> = {
    setBackupTarget: "Set the backup target",
    setMail: "Set the mail server",
    setModels: "Set the model provider",
    setCellModel: "Run a model in the cell",
    callMCPTool: "Call a tool outside the cell",
    createDeploy: "Prepare an app to install",
  };
  const credentialLabel: Record<string, string> = { accessKey: "Access key ID", secretKey: "Secret key", password: "Password", privateKey: "Private key", apiKey: "API key" };
  // A call's endpoint only pins the server's save for the API.
  const shownValue = (p: Proposal, k: string, v: unknown) => !(p.operation === "callMCPTool" && k === "endpoint") && v !== "" && v !== null && v !== undefined;
  // A value as the setting means it: tokensPerHour 0 sets no limit.
  const valueText = (k: string, v: unknown) => (k === "tokensPerHour" && v === 0 ? "no limit" : typeof v === "object" ? JSON.stringify(v) : String(v));
  // Credentials, the pending decision and its error are per task and
  // proposal: a decision that ends while another task is open leaves it be.
  const proposalKey = (name: string, p: Proposal) => `${name}/${p.step}`;
  const credKey = (name: string, p: Proposal, f: string) => `${proposalKey(name, p)}/${f}`;
  // A model the agent proposes to run: where its copies fit now (E-281).
  let proposedRoom = $state<{ key: string; room: components["schemas"]["ModelRoom"] } | null>(null);
  const roomGuard = newest();
  $effect(() => {
    const p = t?.proposal;
    const name = t?.name;
    if (!name || p?.operation !== "setCellModel" || typeof p.values.memory !== "string") return;
    const key = proposalKey(name, p);
    const query = { memory: p.values.memory, model: `cell-${p.values.name}` };
    untrack(async () => {
      try {
        const answer = await roomGuard(api.GET("/v0/models/room", { params: { query } }));
        if (answer !== STALE) proposedRoom = { key, room: must(answer) };
      } catch {
        // The room is a help to decide; the approval checks the model.
        proposedRoom = null;
      }
    });
  });
  let creds = $state<Record<string, string>>({});
  let deciding = $state(new Set<string>());
  let decideFailed = $state<{ key: string; text: string } | null>(null);
  async function decide(name: string, p: Proposal, approve: boolean) {
    const key = proposalKey(name, p);
    deciding = new Set(deciding).add(key);
    decideFailed = null;
    try {
      if (approve) {
        const credentials: Record<string, string> = {};
        for (const f of p.credentials) {
          const v = creds[credKey(name, p, f)];
          if (v) credentials[f] = v;
        }
        must(await api.POST("/v0/tasks/{name}/proposal/approve", { params: { path: { name } }, body: { step: p.step, credentials } }));
      } else {
        must(await api.POST("/v0/tasks/{name}/reply", { params: { path: { name } }, body: { text: "Rejected.", proposal: p.step } }));
      }
      for (const f of p.credentials) delete creds[credKey(name, p, f)];
      await reloadTask();
    } catch (e) {
      decideFailed = { key, text: msg(e) };
    } finally {
      const left = new Set(deciding);
      left.delete(key);
      deciding = left;
    }
  }

  // The list and a task page follow the cell's events (E-106): a task that
  // moved (a step, what its agent said, a reply that reopens it, E-99) or a
  // change decided elsewhere reloads them at once (a burst counts once), and
  // so does a stream that is back, for what it missed. The slow poll is for
  // a stream that hangs. The transcript is read again only when the task
  // moved.
  $effect(() => {
    const name = open;
    untrack(read.hush); // also back to the list: it has no button to stop it
    if (name) {
      t = null;
      parents = [];
      taskFailed = "";
      stopFailed = "";
      creds = {};
      decideFailed = null;
      entries = null;
      entriesFailed = "";
    }
    // One reload at a time, one more after it for what came meanwhile.
    const reload = coalesce(name ? () => loadTask(name) : loadList);
    const load = reload.run;
    load();
    const i = setInterval(load, 30000);
    let soon: ReturnType<typeof setTimeout> | undefined;
    const later = () => {
      clearTimeout(soon);
      soon = setTimeout(load, 300);
    };
    let opened = 0;
    const stop = follow(
      (signal) => api.GET("/v0/events", { parseAs: "stream", signal }),
      (e) => {
        if (!name || e.kind === "ChangeRequest" || (e.kind === "Task" && (e.name === name || parents.some((p) => p.name === e.name)))) later();
      },
      (up) => {
        if (up && opened++) later();
      },
      true,
    );
    return () => {
      clearInterval(i);
      clearTimeout(soon);
      reload.stop();
      stop();
    };
  });

  // While the task runs, a reader of its transcript follows its own stream
  // (E-248): what the model says shows as it comes. Steps and the turn that
  // ended come with the transcript, which the events above read again.
  const streamed = $derived(open && t?.name === open && t.phase === "Running" && entries ? open : "");
  $effect(() => {
    const name = streamed;
    if (!name) return;
    const stop = follow<RunEvent>(
      (signal) => api.GET("/v0/tasks/{name}/stream", { params: { path: { name } }, parseAs: "stream", signal }),
      (e) => (heard = hear(heard, e)),
      () => {}, // a stream that is back starts with the run and the turn so far
      true,
    );
    return () => {
      stop();
      heard = quiet;
    };
  });
  let saying = $derived<Step[]>([
    ...(heard.reasoning ? [{ kind: "thought" as const, at: "", text: heard.reasoning.length > 240 ? "..." + heard.reasoning.slice(-240) : heard.reasoning }] : []),
    ...(heard.text ? [{ kind: "said" as const, at: "", text: heard.text }] : []),
  ]);

  const title = (app: string) => titles.get(app) ?? app;
  const byName = $derived(new Map(apps.map((a) => [a.name, a])));
  const running = (x: Task) => x.phase === "Pending" || x.phase === "Running";
  // A child that asked its parent's agent is still that agent's work (E-170):
  // the task page reads its parent, the list the tasks it shows.
  const toAgent = (x: Task) => asksAgent(x, open ? parents : (tasks ?? []));
  const busy = (x: Task) => running(x) || toAgent(x);
  // The agent asked the person and waits for the reply (E-99).
  const asking = (x: Task) => x.phase === "WaitingForInput" && !toAgent(x);
  const newestFirst = (x: Task, y: Task) => y.createdAt.localeCompare(x.createdAt);
  let working = $derived((tasks ?? []).filter(busy).sort(newestFirst));
  // Questions first: they wait for you.
  let finished = $derived(
    (tasks ?? [])
      .filter((x) => !busy(x))
      .sort((x, y) => Number(asking(y)) - Number(asking(x)) || (y.finishedAt ?? y.createdAt).localeCompare(x.finishedAt ?? x.createdAt)),
  );
  let questions = $derived(finished.filter(asking).length);
  // The kinds an agent takes: an admin may have taken some away (E-224).
  const takes = (a: { kinds: string[]; withoutKinds?: string[] }) => a.kinds.filter((k) => !a.withoutKinds?.includes(k));
  const does = (a: { name: string; kinds: string[]; withoutKinds?: string[] }) => {
    const k = takes(a);
    if (!k.length) return "takes no tasks";
    return (k.length === a.kinds.length && crew.find((c) => c.name.toLowerCase() === a.name)?.does) || `takes ${k.join(", ")} tasks`;
  };
  // Each agent once: the cell's when the API lists them, else the fixed crew.
  const shown = $derived(
    roster
      ? roster.map((a) => ({
          id: a.name,
          name: a.name.charAt(0).toUpperCase() + a.name.slice(1),
          does: does(a),
          kinds: takes(a),
          paused: !!a.paused,
          most: a.maxTasks,
          model: a.model,
          asks: a.askFirst ?? [],
        }))
      : crew.map((c) => ({ ...c, id: c.name, paused: false, most: undefined, model: undefined, asks: [] as string[] })),
  );
  let pausing = $state("");
  // The agent an admin edits (E-201).
  let editing = $state("");
  const edited = $derived(roster?.find((a) => a.name === editing));
  async function pause(name: string, paused: boolean) {
    pausing = name;
    try {
      const a = must(await api.PATCH("/v0/agents/{name}", { params: { path: { name } }, body: { paused } }));
      roster = roster?.map((x) => (x.name === a.name ? a : x)) ?? null;
    } catch (e) {
      failed = msg(e);
    } finally {
      pausing = "";
    }
  }
  // A task named for or taken by an agent counts for it, another for each agent of its kind.
  const count = (c: { id: string; kinds: string[] }, live: boolean) =>
    (tasks ?? []).filter((x) => {
      const n = agentName(x);
      return (n ? n === c.id.toLowerCase() : c.kinds.includes(x.kind)) && busy(x) === live;
    }).length;
  const asker = (x: Task) => (x.requester.kind === "Operator" ? "the platform" : x.requester.kind === "Human" ? x.requester.name : `the ${x.requester.name} agent`);

  let lede = $derived(
    tasks
      ? `${working.length ? `${working.length === 1 ? "One task runs" : `${working.length} tasks run`} now` : "No agent is at work"}, ${plural(finished.length, "task")} finished.${questions ? ` ${questions === 1 ? "One question waits" : `${questions} questions wait`} for your reply.` : ""} Restarts and updates of only version, tag, digest, title or resources can apply themselves when an admin asked; every other change waits for approval.`
      : "",
  );

  // Suggestions for the ask box, from what the cell shows now.
  let suggestions = $derived(suggest({ apps, changes, tasks: tasks ?? [], title }));

  // The task page: the changes the task proposed that no option names, as
  // the API has them now.
  let names = $derived(t ? looseChanges(t) : []);
  // Where the answered task stands (E-107).
  let spine = $derived(t ? stages(t, changes) : []);
  const stageWord: Record<Stage["state"], string> = { done: "done", current: "now", failed: "failed", skipped: "skipped", todo: "to come" };
  // How deep the page looks (E-107). A person's pick is kept in this
  // browser. A jump from a cause to its step marks the step and opens
  // Evidence for that task only: the view stays when another task opens.
  const DEPTH = "cell.depth";
  let kept = $state<Depth>(depthOf(localStorage.getItem(DEPTH)));
  let jump = $state<{ task: string; step: number } | null>(null);
  let depth = $derived(depthFor(kept, jump?.task ?? "", open ?? ""));
  const pick = (d: Depth) => {
    kept = d;
    jump = null;
    localStorage.setItem(DEPTH, d);
  };
  const toStep = async (task: string, n: number) => {
    jump = { task, step: n };
    await tick();
    document.getElementById(`step-${n}`)?.scrollIntoView({ behavior: "smooth", block: "center" });
  };
  const took = (x: Task) => {
    if (!x.startedAt || !x.finishedAt) return "";
    const s = Math.max(0, Math.round((new Date(x.finishedAt).getTime() - new Date(x.startedAt).getTime()) / 1000));
    return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${s % 60} s`;
  };
  // The transcript as the page shows it: a call with its output under it.
  type Said = { at: string; who: "brief" | "reply" | "thought" | "said"; text: string; by?: string; files?: FileChip[] };
  type Called = { at: string; who: "call"; name: string; args: string; output: string | null };
  let talk = $derived.by(() => {
    const out: (Said | Called)[] = [];
    const calls = new Map<string, Called>();
    for (const { at, item: it } of entries ?? []) {
      // A person's message carries the files they sent after its text (E-209).
      const parts = it.parts ?? [];
      const text = parts.flatMap((p) => (p.attachment ? [] : [p.text])).join("\n");
      const files = parts.flatMap((p) => (p.attachment ? [{ id: p.attachment, name: p.name ?? "file", mediaType: p.mediaType }] : []));
      // A person's message after the brief carries its author (E-99).
      if (it.type === "message") out.push(it.role !== "user" ? { at, who: "said", text } : it.name ? { at, who: "reply", by: it.name, text, files } : { at, who: "brief", text, files });
      else if (it.type === "reasoning") out.push({ at, who: "thought", text: it.text || "Kept by the model's provider, not readable." });
      else if (it.type === "function_call") {
        const c: Called = { at, who: "call", name: it.name ?? "", args: it.arguments ?? "", output: null };
        calls.set(it.callId ?? "", c);
        out.push(c);
      } else {
        const c = calls.get(it.callId ?? "");
        if (c) c.output = it.output ?? "";
        else out.push({ at, who: "said", text: it.output ?? "" });
      }
    }
    return out;
  });
  const whoSaid = { brief: "To the agent", reply: "Reply", thought: "Thinking", said: "The agent" } as const;

  // The answer: its summary large, in parts below (E-100); an answer as text
  // has its first paragraph large, the rest under it.
  // While the agent works on a reply its earlier answer is one of the turns above.
  let ans = $derived(t && !running(t) ? t.answer : null);
  let scoped = $derived((ans?.affected?.length ?? 0) + (ans?.healthy?.length ?? 0) + (ans?.unchecked?.length ?? 0));
  let answer = $derived.by(() => {
    if (ans) return { first: ans.summary, rest: "" };
    const parts = (t && !running(t) ? t.result : "").trim().split(/\n\s*\n/);
    return { first: parts[0] ?? "", rest: parts.slice(1).join("\n\n") };
  });

  // The task as a conversation: a person's reply opens a turn. The turns
  // before the last show above the card, the card is the last one.
  // The names an answer may mention: links to the app or the change.
  let known = $derived<Known[]>([
    ...apps.map((a) => ({ text: title(a.name), kind: "app" as const, name: a.name })),
    ...changes.map((c) => ({ text: c.name, kind: "change" as const, name: c.name })),
  ]);
  let thread = $derived(turns(entries ?? []));
  let latest = $derived(thread.at(-1) ?? null);
  // A reply the agent has not read yet: no turn of the transcript opens with it.
  let unread = $derived.by(() => {
    const r = t?.reply;
    if (!t || !r || !running(t)) return null;
    const at = new Date(r.at).getTime();
    return thread.some((x) => x.from && !x.from.first && new Date(x.from.at).getTime() >= at) ? null : r;
  });
  // Messages sent while the agent works: it reads them before its next step (E-218).
  let queued = $derived(t && running(t) ? (t.queued ?? []) : []);
  // Until the agent posts the reply it works on, every turn of the transcript is done.
  let fresh = $derived(!!t && running(t) && (!!unread || (!!latest?.outcome && latest.outcome.kind !== "text")));
  let current = $derived(fresh ? null : latest);
  let earlier = $derived(fresh ? thread : thread.slice(0, -1));
  // The answers the agent offered to its question: one click each.
  let choices = $derived(t && asking(t) && !t.replyClosed && current?.outcome?.kind === "ask" ? current.outcome.options : []);
  let choosing = $state("");
  let chooseFailed = $state("");
  async function choose(task: string, text: string) {
    choosing = text;
    chooseFailed = "";
    try {
      must(await api.POST("/v0/tasks/{name}/reply", { params: { path: { name: task } }, body: { text } }));
      await reloadTask();
    } catch (e) {
      chooseFailed = msg(e);
    } finally {
      choosing = "";
    }
  }
</script>

{#snippet changeRow(n: string)}
  {@const c = changes.find((x) => x.name === n) ?? null}
  {#if c && c.phase === "WaitingForApproval"}
    <!-- keyed by the change: a newer request must not inherit a half-made decision -->
    <Slip change={c} title={title(c.app)} app={byName.get(c.app)} admin={true} ondecided={reloadTask} />
  {:else}
    {@const e = c ? ended(c) : null}
    <a class="change row" href={itemPath("/changes", n)}>
      {#if c}<Logo app={byName.get(c.app) ?? { name: c.app }} title={title(c.app)} size={24} />{:else}<Tile icon="changes" size={24} />{/if}
      <span class="ct">{c ? headline(c, title(c.app)) : n}</span>
      {#if e}<Tag tone={tagTone(e.tone)}>{e.label}</Tag>{/if}
      <Icon name="right" size={14} stroke={2} />
    </a>
  {/if}
{/snippet}

{#if open}
  <nav class="crumbs" aria-label="Breadcrumb"><a href="/agents">Agents</a><span aria-hidden="true">/</span><span>Task</span></nav>
  {#if taskFailed}<p class="fail" role="alert">{taskFailed}</p>{/if}
  {#if t}
    {@const a = agentFor(t)}
    {@const s = taskState(t, toAgent(t))}
    <div class="page">
      <div class="main">
        <p class="asked">
          {#if t.requester.kind === "Human"}<Avatar name={t.requester.name} size={24} />{:else}<Tile icon={t.requester.kind === "Agent" ? agentIcon(t.requester.name) : "cell"} tone={t.requester.kind === "Agent" ? "agent" : "operator"} size={24} />{/if}
          <span>Asked by {asker(t)} {ago(t.createdAt)}{t.app ? " about" : ""}</span>
          {#if t.app}<a class="scope" href={itemPath("/apps", t.app)}><Logo app={byName.get(t.app) ?? { name: t.app }} title={title(t.app)} size={16} />{title(t.app)}</a>{/if}
        </p>
        <h1>{line(t, title(t.app))}</h1>
        {#if t.attachments?.length}<div class="sent"><Files task={t.name} files={t.attachments} /></div>{/if}

        {#snippet said(f: { by: string; text: string; at: string; files: FileChip[]; news?: boolean }, task: string, pending = false)}
          {#if f.news}
            <li class="news"><Tile icon="cell" tone="operator" size={20} /><span><strong>News from the platform</strong> {f.text}</span></li>
          {:else}
            <li class="me" class:pending>
              <div class="bubble"><p>{f.text}</p>{#if f.files.length}<Files {task} files={f.files} />{/if}</div>
              <span class="meta">{f.by}, {pending ? "the agent reads it next" : ago(f.at)}</span>
            </li>
          {/if}
        {/snippet}
        {#if earlier.length || (current?.from && !current.from.first) || unread}
          <ol class="thread" aria-label="The conversation so far">
            {#each earlier as turn, i (i)}
              {#if turn.from && !turn.from.first}{@render said(turn.from, t.name)}{/if}
              <li class="them">
                <Tile icon={agentIcon(a.name)} tone="agent" size={24} />
                <div class="body">
                  {#if turn.steps.length}<Work steps={turn.steps} took={lasted(turn)} />{/if}
                  {#if turn.outcome}
                    <div class="out"><Prose steps={t.steps?.length ?? 0} text={turn.outcome.text} {known} apps={byName} onstep={(n) => t && toStep(t.name, n)} /></div>
                    {#if turn.outcome.kind === "ask"}<span class="asked-you"><Tag tone="agent">Asked you</Tag></span>{/if}
                  {:else}
                    <p class="out none">Ended without an answer.</p>
                  {/if}
                </div>
              </li>
            {/each}
            {#if current?.from && !current.from.first}{@render said(current.from, t.name)}{/if}
            {#if unread}{@render said({ ...unread, files: unread.attachments ?? [] }, t.name, true)}{/if}
          </ol>
        {/if}

        <section class="card" aria-labelledby="t-answer">
          <div class="who">
            <Tile icon={agentIcon(a.name)} tone="agent" size={28} pulse={running(t)} />
            <h2 id="t-answer">{a.name} agent</h2>
            <span>{t.phase === "Succeeded" ? `answered${took(t) ? ` in ${took(t)}` : ""}` : t.phase === "Failed" ? s.label.toLowerCase() : asking(t) ? "asks you" : s.label.toLowerCase()}</span>
            {#if t.stopped}<Tag>Stopped</Tag>{:else if t.phase === "Failed"}<Tag tone="warn">Could not finish</Tag>{:else if asking(t)}<Tag tone="agent">Waiting for your reply</Tag>{/if}
            {#if admin && answer.first && !running(t)}
              <span class="stop"><Button kind="outline" size="sm" disabled={reading.fetching} onclick={() => read.toggle(plain([answer.first, answer.rest].filter(Boolean).join("\n\n")))}><Icon name="speaker" size={13} stroke={2} />{reading.fetching ? "Getting the voice" : reading.held ? "Play" : reading.playing ? "Stop reading" : "Read aloud"}</Button></span>
            {/if}
            {#if running(t) || t.phase === "WaitingForInput"}<span class="stop"><Button kind="outline" size="sm" disabled={stopping} onclick={() => t && stop(t.name)}>{stopping ? "Stopping" : "Stop"}</Button></span>{/if}
          </div>
          {#if stopFailed}<p class="fail" role="alert">{stopFailed}</p>{/if}
          {#if reading.failed}<p class="fail" role="alert">{reading.failed}</p>{/if}

          {#if spine.length}
            <ol class="spine" aria-label="Stages">
              {#each spine as g (g.key)}
                <li class="{g.state} k-{g.key}" aria-current={g.state === "current" ? "step" : undefined}>
                  <span class="seg" aria-hidden="true"></span>
                  <span class="sl">{g.label}<span class="vh">, {stageWord[g.state]}</span></span>
                  {#if g.note}<span class="sn" title={g.note}>{g.note}</span>{/if}
                </li>
              {/each}
            </ol>
          {/if}

          {#if running(t) || current?.steps.length}
            <div class="work"><Work steps={[...(current?.steps ?? []), ...saying]} live={running(t)} doing={heard.text ? "Writing" : heard.reasoning ? "Thinking" : ""} took={running(t) || !current ? "" : lasted(current)} status={s.label} /></div>
          {/if}

          {#if answer.first}
            <div class="lead"><Prose steps={t.steps?.length ?? 0} text={answer.first} {known} apps={byName} onstep={(n) => t && toStep(t.name, n)} /></div>
            {#if answer.rest}<div class="more"><Prose steps={t.steps?.length ?? 0} text={answer.rest} {known} apps={byName} onstep={(n) => t && toStep(t.name, n)} /></div>{/if}
          {:else if !running(t)}
            <p class="more">The agent left no answer.</p>
          {/if}
          {#if choices.length}
            <div class="choices" role="group" aria-label="Answer with one click">
              {#each choices as c, i (i)}
                <button type="button" class="choice" class:rec={i === 0} disabled={!!choosing} onclick={() => t && choose(t.name, c)}>
                  {#if choosing === c}<span class="spinner" aria-hidden="true"></span>{/if}{c}{#if i === 0}<small>Recommended</small>{/if}
                </button>
              {/each}
              <span class="or">or write your own below</span>
            </div>
            {#if chooseFailed}<p class="fail" role="alert">{chooseFailed}</p>{/if}
          {/if}
          {#if ans?.understood}<p class="understood"><span>Understood as</span> <Prose steps={t.steps?.length ?? 0} onstep={(n) => t && toStep(t.name, n)} text={ans.understood} {known} apps={byName} inline />{#if !running(t) && !t.replyClosed} <button type="button" class="ref" onclick={() => about(`You understood: "${plain(ans?.understood ?? "")}". I mean: `)}>Correct me</button>{/if}</p>{/if}
          {#if ans?.receipt}
            <p class="understood receipt">
              <span>How change {ans.receipt.change} went</span>
              <Tag tone={ans.receipt.outcome === "worked" ? "ok" : ans.receipt.outcome === "didNotWork" ? "warn" : "neutral"}>{receiptWord[ans.receipt.outcome]}</Tag>
            </p>
          {/if}
          {#if t && ans?.blocks?.length}
            <AnswerBlocks task={t.name} blocks={ans.blocks} {title} {byName} onstep={(n) => t && toStep(t.name, n)} onask={running(t) ? undefined : about} />
          {/if}

          {#if ans?.options?.length}
            <h3>Options <span>{ans.options.length}</span></h3>
            <ol class="options">
              {#each ans.options as o, i (optionKey(o, i))}
                <li class:rec={o.recommended}>
                  <div class="ot"><span class="on mono">{i + 1}</span><strong><Prose steps={t.steps?.length ?? 0} onstep={(n) => t && toStep(t.name, n)} text={o.title} {known} apps={byName} inline /></strong>{#if o.recommended}<Tag tone="agent">Recommended</Tag>{/if}</div>
                  {#if o.why}<div class="why"><Prose steps={t.steps?.length ?? 0} text={o.why} {known} apps={byName} onstep={(n) => t && toStep(t.name, n)} /></div>{/if}
                  {#if o.risk || o.effort || o.done}
                    <!-- What it costs and how we know it worked, at a glance (E-220). -->
                    <dl class="weigh">
                      {#if o.risk}<div><dt>Risk</dt><dd><Tag tone={o.risk === "low" ? "ok" : o.risk === "high" ? "warn" : "neutral"}>{o.risk}</Tag></dd></div>{/if}
                      {#if o.effort}<div><dt>Effort</dt><dd><Prose text={o.effort} inline /></dd></div>{/if}
                      {#if o.done}<div><dt>Done when</dt><dd><Prose text={o.done} inline /></dd></div>{/if}
                    </dl>
                  {/if}
                  {#if o.change}<div class="oc">{@render changeRow(o.change)}</div>
                  {:else if !running(t) && !t.replyClosed}
                    {@const go = `Go with option ${i + 1}: ${o.title}`}
                    <div class="go-on">
                      <Button kind={o.recommended ? "primary" : "outline"} disabled={!!choosing} onclick={() => t && choose(t.name, go)}>{choosing === go ? "Sending" : "Go with this"}</Button>
                    </div>
                  {/if}
                </li>
              {/each}
            </ol>
            {#if chooseFailed && !choices.length}<p class="fail" role="alert">{chooseFailed}</p>{/if}
          {/if}

          {#if t.proposal}
            {@const p = t.proposal}
            {@const busy = deciding.has(proposalKey(t.name, p))}
            {@const call = p.operation === "callMCPTool"}
            {@const kept = call && t.private}
            <section class="proposal" aria-label={call ? "Proposed call" : "Proposed setting"}>
              <div class="pt">
                <Icon name={call ? "external" : p.operation === "setCellModel" ? "spark" : "key"} size={16} />
                <strong>{proposalTitle[p.operation]}</strong>
                <Tag tone="agent">Proposed in step {p.step}</Tag>
              </div>
              <dl class="pv">
                {#each Object.entries(p.values).filter(([k, v]) => shownValue(p, k, v)) as [k, v] (k)}
                  <div><dt>{k}</dt><dd class="mono">{valueText(k, v)}</dd></div>
                {/each}
              </dl>
              {#if p.operation === "setCellModel" && proposedRoom?.key === proposalKey(t.name, p) && !p.sent}
                <div class="pr">
                  <span class="hint">Where a copy fits now</span>
                  <ModelRoom room={proposedRoom.room} asked={typeof p.values.replicas === "number" ? p.values.replicas : 1} />
                </div>
              {/if}
              {#if p.credentials.length && !t.replyClosed && !kept}
                <div class="pc">
                  {#each p.credentials as f (f)}
                    <label class="field">
                      {credentialLabel[f] ?? f}
                      {#if f === "privateKey"}
                        <textarea rows="3" bind:value={creds[credKey(t.name, p, f)]} autocomplete="off" spellcheck="false"></textarea>
                      {:else if f === "accessKey"}
                        <input bind:value={creds[credKey(t.name, p, f)]} autocomplete="off" spellcheck="false" />
                      {:else}
                        <input type="password" bind:value={creds[credKey(t.name, p, f)]} autocomplete="new-password" />
                      {/if}
                    </label>
                  {/each}
                </div>
                <p class="hint">{p.credentials.includes("privateKey") ? "One of them is enough. " : ""}What you enter goes only to the setting; the agent never sees it.</p>
              {/if}
              {#if p.sent}
                <p class="hint">The call went out {ago(p.sent)} and does not go again. The agent gets what came back with your next reply.</p>
                {#if p.outcome}<dl class="pv"><div><dt>outcome</dt><dd class="mono">{p.outcome}</dd></div></dl>{/if}
              {:else if call}<p class="hint">The call goes once, with the cell's token for the server. It may change things outside the cell, which the cell cannot undo.</p>{/if}
              {#if decideFailed?.key === proposalKey(t.name, p)}<p class="fail" role="alert">{decideFailed.text}</p>{/if}
              {#if t.replyClosed}
                <p class="hint">Only {t.requester.name} decides this: the task read what only they read.</p>
              {:else if !p.sent}
                {#if kept}<p class="hint">The task read what only {t.requester.name} reads: this call does not go out. Reject it to tell the agent.</p>{/if}
                <div class="pa">
                  {#if !kept}<Button disabled={busy || running(t)} onclick={() => t && decide(t.name, p, true)}>{busy ? "Applying" : "Approve and apply"}</Button>{/if}
                  <Button kind="plain" disabled={busy || running(t)} onclick={() => t && decide(t.name, p, false)}>Reject</Button>
                  {#if running(t)}<span class="hint">Decide once the agent has answered.</span>{/if}
                </div>
              {/if}
            </section>
          {:else if decideFailed?.key.startsWith(`${t.name}/`)}
            <!-- A stop may end the proposal while it applied: its error stays in view. -->
            <p class="fail" role="alert">{decideFailed.text}</p>
          {/if}

          {#if toAgent(t) && !running(t)}
            <!-- The parent's agent answers; a decision for a person shows as the parent's question (E-170). -->
            <p class="reply">The agent of <a class="go mono" href={itemPath("/agents", t.parent ?? "")}>{t.parent}</a> answers this, and a question for you shows on that task. Reply here only to decide in its place.</p>
          {/if}
          {#if names.length}
            <h3>{ans?.options?.length ? "Other changes it proposed" : "Changes it proposed"} <span>{names.length}</span></h3>
            <ul class="changes">
              {#each names as n (n)}
                <li>{@render changeRow(n)}</li>
              {/each}
            </ul>
          {/if}

          <!-- How deep the page looks: what each depth adds shows below the bar, in its order (E-107). -->
          <div class="depth"><span aria-hidden="true">Depth</span><Segmented label="Depth" options={depths} value={depth} onpick={pick} /></div>

          {#if reaches(depth, "reasoning") && ans?.findings?.length}
            <h3>{findingsTitle(t.kind)} <span>{ans.findings.length}</span></h3>
            <ul class="findings">
              {#each ans.findings as f, i (i)}
                <li class={f.status}>
                  <Tag tone={f.status === "confirmed" ? "agent" : "neutral"}>{findingState[f.status]}</Tag>
                  <span class="claim"><Prose steps={t.steps?.length ?? 0} text={f.claim} {known} apps={byName} onstep={(n) => t && toStep(t.name, n)} inline />{#if f.quote}<q class="quote mono">{f.quote}</q>{/if}</span>
                  {#if !running(t) && !t.replyClosed}<button type="button" class="ref" onclick={() => about(`About "${plain(f.claim)}": `)}>Ask about this</button>{/if}
                  <span class="refs">
                    {#each f.steps ?? [] as n, j (j)}
                      <button type="button" class="ref mono" title={t.steps?.[n - 1]?.call} onclick={() => t && toStep(t.name, n)}>step {n}</button>
                    {:else}
                      {#if f.status !== "suspected"}<span class="none">No evidence named</span>{/if}
                    {/each}
                  </span>
                </li>
              {/each}
            </ul>
          {/if}

          {#if reaches(depth, "reasoning") && scoped}
            <!-- Where the investigation stopped (E-173). -->
            <h3>Scope <span>{scoped}</span></h3>
            <ul class="findings">
              {#each ans?.affected ?? [] as w, i (i)}
                <li><Tag tone="warn">Affected</Tag><span class="claim"><Prose steps={t.steps?.length ?? 0} onstep={(n) => t && toStep(t.name, n)} text={w} {known} apps={byName} inline /></span></li>
              {/each}
              {#each ans?.healthy ?? [] as h, i (i)}
                <li>
                  <Tag tone="ok">Healthy</Tag>
                  <span class="claim"><Prose steps={t.steps?.length ?? 0} onstep={(n) => t && toStep(t.name, n)} text={h.what} {known} apps={byName} inline /></span>
                  <span class="refs">
                    {#each h.steps ?? [] as n, j (j)}
                      <button type="button" class="ref mono" title={t.steps?.[n - 1]?.call} onclick={() => t && toStep(t.name, n)}>step {n}</button>
                    {:else}
                      <span class="none">No evidence named</span>
                    {/each}
                  </span>
                </li>
              {/each}
              {#each ans?.unchecked ?? [] as w, i (i)}
                <li class="unchecked"><Tag>Not checked</Tag><span class="claim"><Prose steps={t.steps?.length ?? 0} onstep={(n) => t && toStep(t.name, n)} text={w} {known} apps={byName} inline /></span></li>
              {/each}
            </ul>
          {/if}

          {#if reaches(depth, "evidence")}
          <div class="steps">
            <h3>Every step <span>{plural(t.stepCount, "API call")}, recorded before they were served</span></h3>
            {#if t.steps?.length}
              <ol>
                {#each t.steps as st, i (i)}
                  <li id="step-{i + 1}" class:hit={jump?.task === t.name && jump.step === i + 1}><span class="sn mono">{i + 1}</span><time class="mono" datetime={st.at}>{stamp(st.at)}</time><code class="mono">{st.call}</code>{#if !running(t) && !t.replyClosed}<button type="button" class="ref" onclick={() => about(`About step ${i + 1}, ${st.call}: `)}>Ask</button>{/if}</li>
                {/each}
              </ol>
            {:else}
              <p class="more">No calls yet.</p>
            {/if}
          </div>
          {/if}

          {#if reaches(depth, "raw")}
            <div class="given">
              <h3>What it was given</h3>
              <!-- a request is prose; a Compose file keeps its lines -->
              <pre class="mono" class:wrap={t.kind !== "package"}>{t.input || "nothing"}</pre>
            </div>
          {/if}

          {#if reaches(depth, "raw")}
          <div class="talk">
            <h3>The conversation <span>{entries ? plural(talk.length, "entry", "entries") + ", with the model" : ""}</span></h3>
            {#if entriesFailed}
              <p class="more">The transcript is not readable now: {entriesFailed}</p>
            {:else if !entries}
              <p class="more">Reading the transcript</p>
            {:else if !talk.length}
              <p class="more">Nothing said yet.</p>
            {:else}
              <ol>
                {#each talk as e, i (i)}
                  <li class={e.who}>
                    <time class="mono" datetime={e.at}>{stamp(e.at)}</time>
                    {#if e.who === "call"}
                      <details>
                        <summary><code class="mono">{e.name}</code><span class="args mono">{e.args}</span>{#if e.output === null}<span class="wait">waiting</span>{/if}</summary>
                        {#if e.output !== null}<pre class="mono wrap">{e.output || "empty"}</pre>{/if}
                      </details>
                    {:else}
                      <div class="said"><span class="by">{e.who !== "reply" ? whoSaid[e.who] : e.by === "cell-operator" ? "News from the platform" : `Reply from ${e.by}`}</span><p class:wrap={true}>{e.text}</p>{#if e.files?.length}<Files task={t.name} files={e.files} />{/if}</div>
                    {/if}
                  </li>
                {/each}
              </ol>
            {/if}
          </div>
          {/if}
          <!-- What waits for the agent reads in the page; only the box is docked. -->
          {#if queued.length}
            <ol class="thread queued" aria-label="Messages the agent reads next">
              {#each queued as q, i (i)}{@render said({ ...q, files: q.attachments ?? [] }, t.name, true)}{/each}
            </ol>
          {/if}
          <!-- The reply box stays in view at the foot of the card. -->
          <div class="dock">
          <!-- keyed by the task: a draft for one task must not reach another. While the agent works, a message waits for its next step (E-218). -->
          {#if t.replyClosed}
            <p class="reply">Only {t.requester.name} replies to this task: it read what only they read.</p>
          {:else}
            {#key t.name}
              <div class="reply"><Composer bind:this={composer} reply={{ task: t.name, asked: t.phase === "WaitingForInput", working: running(t) }} big={false} onsent={reloadTask} /></div>
            {/key}
          {/if}

          </div>
        </section>
      </div>

      <aside class="facts" aria-label="About this task">
        <dl>
          <div><dt>Agent</dt><dd><Tile icon={agentIcon(a.name)} tone="agent" size={22} />{a.name}<small>{a.does}</small></dd></div>
          <div><dt>State</dt><dd><Tag tone={t.phase === "Succeeded" ? "ok" : t.stopped ? "neutral" : t.phase === "Failed" ? "warn" : "agent"}>{s.label}</Tag></dd></div>
          {#if t.app}<div><dt>App</dt><dd><a class="go" href={itemPath("/apps", t.app)}>{title(t.app)}</a></dd></div>{/if}
          {#if t.parent}<div><dt>Part of</dt><dd><a class="go mono" href={itemPath("/agents", t.parent)}>{t.parent}</a></dd></div>{/if}
          <div><dt>Asked</dt><dd class="mono">{new Date(t.createdAt).toLocaleString()}</dd></div>
          {#if t.startedAt}<div><dt>Started</dt><dd class="mono">{new Date(t.startedAt).toLocaleString()}</dd></div>{/if}
          {#if t.finishedAt}<div><dt>Finished</dt><dd class="mono">{new Date(t.finishedAt).toLocaleString()}</dd></div>{/if}
          <div><dt>Account</dt><dd class="mono">{t.assignee || "no agent yet"}</dd></div>
          <div><dt>Task</dt><dd class="mono">{t.name}</dd></div>
        </dl>
      </aside>
    </div>
  {:else if !taskFailed}
    <p class="empty plain">Reading the task</p>
  {/if}
{:else}
  {#if failed}<p class="fail" role="alert">{failed}</p>{/if}
  {#if tasks}
    <header class="page-head">
      <div>
        <h1>Agents</h1>
        <p>{lede}</p>
      </div>
    </header>

    <div class="composer"><Composer {suggestions} /></div>

    <section class="sec" aria-labelledby="h-crew">
      <div class="sec-head"><h2 id="h-crew">The crew</h2><span>{plural(shown.length, "agent")}</span></div>
      <ul class="crew">
        {#each shown as c (c.id)}
          {@const now = count(c, true)}
          <li class:paused={c.paused}>
            <Tile icon={agentIcon(c.name)} tone="agent" size={36} pulse={now > 0 && !c.paused} />
            <span class="cn"><strong>{c.name}{#if c.paused}<Tag>Paused</Tag>{/if}</strong><small>{c.paused ? "Its tasks wait until it works again" : c.does}{#if c.most && !c.paused}, up to {c.most} at once{/if}{#if c.model}, on <span class="mono">{c.model}</span>{/if}{#if c.asks.length && !c.paused}, asks before {c.asks.map((k) => `${k}s`).join(" and ")}{/if}</small></span>
            <span class="nums">
              <span><span class="big">{now}</span>running</span>
              <span><span class="big">{count(c, false)}</span>done</span>
            </span>
            {#if roster}
              <span class="acts">
                <Button kind="plain" size="sm" aria-label="Edit {c.name}" onclick={() => (editing = c.id)}>Edit</Button>
                <Button kind="outline" size="sm" disabled={pausing === c.id} aria-label="{c.paused ? 'Resume' : 'Pause'} {c.name}" onclick={() => pause(c.id, !c.paused)}
                  >{c.paused ? "Resume" : "Pause"}</Button
                >
              </span>
            {/if}
          </li>
        {/each}
      </ul>
    </section>

    {#if roster}<WebAccess />{/if}

    {#if edited}
      <AgentDrawer
        agent={edited}
        title={edited.name.charAt(0).toUpperCase() + edited.name.slice(1)}
        onclose={() => (editing = "")}
        onsaved={(a) => {
          roster = roster?.map((x) => (x.name === a.name ? a : x)) ?? null;
          // A load that read the roster before the save turns stale.
          void loadList();
        }}
      />
    {/if}

    <section class="sec" aria-labelledby="h-board">
      <div class="sec-head">
        <h2 id="h-board">Work board</h2>
        <span>{working.length} running, {finished.length} finished</span>
        <span class="end"><a href="/changes">All changes</a></span>
      </div>
      <ul class="list">
        {#each working as x (x.name)}
          {@const a = agentFor(x)}
          {@const last = x.lastStep}
          <li>
            <a class="task row" href={itemPath("/agents", x.name)}>
              <span class="who">
                <Tile icon={agentIcon(a.name)} tone="agent" size={30} pulse />
                <span><strong>{a.name} agent</strong><small class="shimmer">{taskState(x, toAgent(x)).label}</small></span>
              </span>
              <span class="what">
                {#if x.app}<Logo app={byName.get(x.app) ?? { name: x.app }} title={title(x.app)} busy />{:else}<Tile icon="cell" size={36} />{/if}
                <span class="txt">
                  <strong>{line(x, title(x.app))}</strong>
                  <small>Asked by {asker(x)} {ago(x.createdAt)}</small>
                  <span class="bar flow" aria-hidden="true"></span>
                  {#if last}<span class="last"><span class="mono">{stamp(last.at)}</span><span class="mono">{last.call}</span></span>{/if}
                </span>
              </span>
              <Icon name="right" size={14} stroke={2} />
            </a>
          </li>
        {/each}
        {#each finished as x (x.name)}
          {@const a = agentFor(x)}
          <li>
            <a class="done row" href={itemPath("/agents", x.name)}>
              <Tile icon={agentIcon(a.name)} tone="agent" size={26} />
              {#if x.app}<Logo app={byName.get(x.app) ?? { name: x.app }} title={title(x.app)} size={26} />{:else}<Tile icon="cell" size={26} />{/if}
              <span class="dt"><strong>{line(x, title(x.app))}</strong><small>{a.name} agent, asked by {asker(x)}</small></span>
              {#if x.stopped}<Tag>Stopped</Tag>{:else if x.phase === "Failed"}<Tag tone="warn">Could not finish</Tag>{:else if asking(x)}<Tag tone="agent">Asks you</Tag>{:else}<Tag tone="ok">Done</Tag>{/if}
              <time class="mono" datetime={x.finishedAt ?? x.createdAt}>{ago(x.finishedAt ?? x.createdAt)}</time>
              <Icon name="right" size={14} stroke={2} />
            </a>
          </li>
        {/each}
        {#if !working.length && !finished.length}
          <li class="empty">No task yet. Hand one off above, or ask Ops about one app from its page.</li>
        {/if}
      </ul>
    </section>

    <Memory {tasks} {apps} {title} />
  {:else if !failed}
    <p class="empty plain">Reading the agents</p>
  {/if}
{/if}

<style>
  .composer {
    margin-top: 32px;
  }
  .empty.plain {
    padding: 0;
  }
  .crew {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(min(340px, 100%), 1fr));
    gap: 12px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .crew li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 14px;
    padding: 18px 20px;
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .cn {
    flex: 1 1 150px;
    min-width: 0;
  }
  .acts {
    display: flex;
    gap: 6px;
    margin-left: auto;
  }
  .cn strong :global(.tag) {
    margin-left: 8px;
    vertical-align: 1px;
  }
  .crew li.paused :global(.tile) {
    opacity: 0.45;
  }
  .cn strong,
  .cn small,
  .task strong,
  .task small,
  .dt strong,
  .dt small {
    display: block;
  }
  .cn strong,
  .task strong,
  .dt strong {
    font-weight: 500;
  }
  .cn small,
  .dt small {
    font-size: 12.5px;
    color: var(--color-text);
  }
  .nums {
    flex: none;
    display: flex;
    gap: 20px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .nums > span {
    display: flex;
    flex-direction: column;
    align-items: flex-end;
  }
  .big {
    font-size: 32px;
    line-height: 1.05;
    letter-spacing: -0.04em;
    font-variant-numeric: tabular-nums;
    color: var(--color-ink);
  }
  .task {
    display: grid;
    grid-template-columns: 200px minmax(0, 1fr) auto;
    align-items: start;
    gap: 24px;
    padding: 18px 22px 20px;
    color: var(--color-muted);
  }
  .task .who,
  .task .what {
    display: flex;
    align-items: center;
    gap: 11px;
    min-width: 0;
    color: var(--color-ink);
  }
  .task .what {
    align-items: flex-start;
    gap: 14px;
  }
  .task .who small {
    font-size: 12.5px;
  }
  .txt {
    flex: 1;
    min-width: 0;
  }
  .txt strong {
    font-size: 15px;
  }
  .txt small {
    margin-top: 2px;
    color: var(--color-text);
    font-size: 14px;
  }
  .bar {
    display: block;
    height: 4px;
    margin-top: 14px;
    border-radius: 2px;
  }
  .last {
    display: flex;
    gap: 10px;
    margin-top: 8px;
    font-size: 12.5px;
    color: var(--color-muted);
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
  }
  .last .mono:first-child {
    flex: none;
    color: var(--color-agent-ink);
  }
  a.done {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 12px 22px;
    color: var(--color-muted);
  }
  .dt {
    flex: 1;
    min-width: 0;
    color: var(--color-ink);
  }
  .dt strong {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  a.done time {
    flex: none;
    font-size: 12px;
  }

  /* The task page. */
  .crumbs {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    color: var(--color-muted);
  }
  .crumbs a:hover {
    color: var(--color-ink);
  }
  .crumbs span:last-child {
    color: var(--color-ink);
  }
  .page {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 300px;
    gap: 40px;
    align-items: start;
    margin-top: 28px;
  }
  .asked {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .scope {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 24px;
    padding: 0 8px;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    color: var(--color-ink);
    font-size: 12.5px;
  }
  .main h1 {
    margin: 14px 0 0;
    font-size: 46px;
    line-height: 1.05;
    font-weight: 500;
    letter-spacing: -0.035em;
    text-wrap: balance;
    overflow-wrap: anywhere;
  }
  .sent {
    margin-top: 12px;
  }
  .card {
    margin-top: 32px;
    padding: 24px 28px 26px;
    border-radius: var(--radius-hero);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
    box-shadow: var(--shadow-raised);
  }
  .card .who {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 9px;
  }
  .card h2 {
    margin: 0;
    font-size: 13.5px;
    font-weight: 500;
  }
  .card .who > span {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .card .who > .stop {
    margin-left: auto;
  }
  .lead {
    margin: 16px 0 0;
    font-size: 22px;
    line-height: 1.4;
    letter-spacing: -0.015em;
    text-wrap: pretty;
    overflow-wrap: anywhere;
  }
  /* A summary in parts: its first paragraph large, the rest at reading size. */
  .lead :global(.prose > :not(:first-child)) {
    font-size: 15px;
    line-height: 1.6;
    letter-spacing: 0;
    color: var(--color-text);
  }
  .more {
    margin: 12px 0 0;
    font-size: 15px;
    line-height: 1.6;
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .reply {
    margin-top: 18px;
  }
  /* The reply box sits at the foot of the card and stays in view while the
     page above it grows with depth. */
  .dock {
    position: sticky;
    bottom: 0;
    z-index: 2;
    margin: 24px -28px -26px;
    padding: 2px 28px 18px;
    border-radius: 0 0 var(--radius-hero) var(--radius-hero);
    background: var(--color-surface);
  }
  .dock::before {
    content: "";
    position: absolute;
    inset: -24px 0 auto;
    height: 24px;
    background: linear-gradient(to bottom, transparent, var(--color-surface));
    pointer-events: none;
  }
  /* A phone keeps the docked box small: the standing hint goes, a status stays. */
  @media (max-width: 640px) {
    .dock :global(.hint:not([role]):not(.warn)) {
      display: none;
    }
  }
  .dock > .reply:first-child {
    margin-top: 0;
  }
  .proposal {
    display: grid;
    gap: 12px;
    margin-top: 18px;
    padding: 14px 16px;
    border: 1px solid var(--color-agent-edge);
    border-radius: var(--radius-box);
  }
  .pt {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 10px;
    font-size: 15px;
    color: var(--color-agent-ink);
  }
  .pt strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .pv {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 4px 16px;
    margin: 0;
    font-size: 13px;
  }
  .pv div {
    display: contents;
  }
  .pv dt {
    color: var(--color-muted);
  }
  .pv dd {
    margin: 0;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .pc {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 10px;
  }
  .pa {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }
  .proposal .pr {
    display: grid;
    gap: 8px;
  }
  .proposal .hint {
    margin: 0;
    font-size: 12px;
    color: var(--color-muted);
  }
  /* The conversation: a person's words on the right, the agent's on the left. */
  .thread {
    display: grid;
    gap: 14px;
    margin: 4px 0 18px;
    padding: 0;
    list-style: none;
  }
  .thread .me {
    display: grid;
    justify-items: end;
    gap: 4px;
    margin-left: 18%;
  }
  .bubble {
    display: grid;
    gap: 8px;
    padding: 10px 14px;
    border-radius: 16px 16px 4px 16px;
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 14px;
    line-height: 1.5;
    color: var(--color-ink);
  }
  .bubble p {
    margin: 0;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  .thread.queued {
    margin: 0 0 10px;
  }
  .me.pending .bubble {
    border-style: dashed;
    background: transparent;
  }
  .meta {
    font-size: 12px;
    color: var(--color-muted);
  }
  .thread .them {
    display: grid;
    grid-template-columns: 24px 1fr;
    gap: 12px;
    align-items: start;
  }
  .them .body {
    display: grid;
    gap: 6px;
    min-width: 0;
    margin-left: -8px;
  }
  .out {
    margin: 0 0 0 8px;
    font-size: 14px;
    line-height: 1.55;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .out.none {
    color: var(--color-muted);
  }
  .asked-you {
    margin-left: 8px;
  }
  .thread .news {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    padding: 8px 12px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    font-size: 13px;
    color: var(--color-text);
  }
  .news strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .card .work {
    margin: 14px 0 4px -8px;
  }
  /* The answers the agent offered: a click sends one. */
  .choices {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    margin-top: 14px;
  }
  .choice {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 8px 14px;
    border-radius: 999px;
    border: 1px solid var(--color-line-strong);
    background: var(--color-surface);
    font: inherit;
    font-size: 13.5px;
    color: var(--color-ink);
    cursor: pointer;
    transition:
      border-color 120ms,
      background 120ms,
      transform 120ms;
  }
  .choice:hover:not(:disabled) {
    border-color: var(--color-agent);
    background: var(--color-agent-wash);
  }
  .choice:active:not(:disabled) {
    transform: scale(0.98);
  }
  .choice:focus-visible {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .choice:disabled {
    cursor: default;
    opacity: 0.6;
  }
  .choice.rec {
    border-color: var(--color-agent-edge);
    background: var(--color-agent-wash);
  }
  .choice small {
    font-size: 11px;
    color: var(--color-agent-ink);
  }
  .choices .or {
    font-size: 12px;
    color: var(--color-muted);
  }
  .card h3 {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 4px 10px;
    margin: 28px 0 8px;
    font-size: 13px;
    font-weight: 500;
  }
  .card h3 span {
    font-weight: 400;
    color: var(--color-muted);
  }
  /* The stages as a ledger: one segment each, colored by where it stands. */
  .spine {
    display: flex;
    flex-wrap: wrap;
    gap: 10px 4px;
    margin: 18px 0 0;
    padding: 0;
    list-style: none;
  }
  .spine li {
    flex: 1 1 0;
    min-width: 92px;
    display: flex;
    flex-direction: column;
    gap: 3px;
    min-inline-size: 0;
  }
  .spine .seg {
    height: 4px;
    margin-bottom: 5px;
    border-radius: 2px;
    background: var(--color-track);
  }
  .spine .done .seg {
    background: var(--color-text);
  }
  .spine .k-done.done .seg {
    background: var(--color-ok);
  }
  .spine .current .seg {
    background: var(--color-ink);
  }
  /* A person decides: needs a look. A change that failed or went back is
     no fault of the person and never red. */
  .spine .k-approval.current .seg,
  .spine .failed .seg {
    background: var(--color-warn);
  }
  .spine .skipped .seg {
    background: none;
    border-top: 1px dashed var(--color-line-strong);
    border-radius: 0;
  }
  .spine .sl {
    font-size: 12.5px;
    font-weight: 500;
  }
  .spine .todo .sl,
  .spine .skipped .sl {
    color: var(--color-muted);
    font-weight: 400;
  }
  .spine .sn {
    font-size: 12px;
    color: var(--color-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .spine .k-approval.current .sn,
  .spine .failed .sn {
    color: var(--color-warn-text);
  }
  .depth {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-top: 28px;
    padding-top: 16px;
    border-top: 1px solid var(--color-hairline);
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .understood {
    margin: 12px 0 0;
    font-size: 13.5px;
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .understood span {
    color: var(--color-muted);
  }
  .receipt {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .findings,
  .options {
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .findings li {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 6px 12px;
    padding: 10px 0;
    border-top: 1px solid var(--color-hairline);
  }
  .findings li:first-child {
    border-top: 0;
  }
  .claim {
    flex: 1 1 320px;
    min-width: 0;
    font-size: 15px;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  /* The line the claim rests on, word for word from a step (E-247). */
  .quote {
    display: block;
    margin-top: 6px;
    padding-left: 10px;
    border-left: 2px solid var(--color-line);
    font-size: 12px;
    color: var(--color-text);
    quotes: none;
  }
  .ruledOut .claim,
  .unchecked .claim {
    color: var(--color-muted);
  }
  .refs {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  .ref {
    padding: 2px 8px;
    border: 1px solid var(--color-line);
    border-radius: 999px;
    background: none;
    font-size: 12px;
    color: var(--color-text);
    cursor: pointer;
  }
  .ref:hover,
  .ref:focus-visible {
    border-color: var(--color-agent-edge);
    color: var(--color-agent-ink);
  }
  .none {
    font-size: 12px;
    color: var(--color-muted);
  }
  .options li {
    padding: 14px 16px;
    border-radius: var(--radius-box);
    border: 1px solid var(--color-line);
  }
  .options li + li {
    margin-top: 8px;
  }
  .options li.rec {
    border-color: var(--color-agent-edge);
  }
  .ot {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 10px;
    font-size: 15px;
  }
  .ot strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .on {
    font-size: 12px;
    color: var(--color-muted);
  }
  .why {
    margin: 6px 0 0;
    font-size: 14px;
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .weigh {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 18px;
    margin: 10px 0 0;
    font-size: 13px;
  }
  .weigh div {
    display: flex;
    align-items: baseline;
    gap: 6px;
  }
  .weigh dt {
    color: var(--color-muted);
  }
  .weigh dd {
    margin: 0;
    color: var(--color-text);
  }
  .go-on {
    margin-top: 12px;
  }
  .oc {
    margin-top: 12px;
    border-radius: var(--radius-box);
    border: 1px solid var(--color-hairline);
    overflow: hidden;
  }
  .changes {
    margin: 0;
    padding: 0;
    list-style: none;
    border-radius: var(--radius-box);
    border: 1px solid var(--color-line);
    overflow: hidden;
  }
  .changes > li + li {
    border-top: 1px solid var(--color-hairline);
  }
  .change {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 12px 16px;
    color: var(--color-muted);
  }
  .ct {
    flex: 1;
    min-width: 0;
    color: var(--color-ink);
  }
  pre {
    overflow: auto;
    max-height: 320px;
    margin: 0;
    padding: 14px 16px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 12.5px;
    line-height: 1.6;
  }
  .wrap {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  .steps ol {
    margin: 0;
    padding: 0;
    list-style: none;
    border-left: 1px solid var(--color-agent-edge);
  }
  .steps li {
    display: flex;
    gap: 14px;
    padding: 5px 0 5px 16px;
    font-size: 12.5px;
  }
  .steps li .ref {
    margin-left: auto;
    padding: 0 8px;
    font-size: 11.5px;
  }
  .steps li.hit {
    background: var(--color-agent-wash);
  }
  .steps .sn {
    flex: none;
    min-width: 2ch;
    text-align: right;
    color: var(--color-muted);
  }
  .steps time {
    flex: none;
    color: var(--color-muted);
  }
  .steps code {
    min-width: 0;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .talk ol {
    margin: 0;
    padding: 0;
    list-style: none;
    border-left: 1px solid var(--color-agent-edge);
  }
  .talk li {
    display: flex;
    gap: 14px;
    padding: 6px 0 6px 16px;
    font-size: 12.5px;
  }
  .talk time {
    flex: none;
    padding-top: 1px;
    color: var(--color-muted);
  }
  .talk details,
  .said {
    flex: 1;
    min-width: 0;
  }
  .talk summary {
    display: flex;
    gap: 10px;
    align-items: baseline;
    cursor: pointer;
  }
  .talk summary code {
    flex: none;
    color: var(--color-ink);
  }
  .args {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    color: var(--color-muted);
  }
  .wait {
    flex: none;
    color: var(--color-agent);
  }
  .talk pre {
    margin-top: 8px;
    max-height: 240px;
  }
  .by {
    font-weight: 500;
    color: var(--color-ink);
  }
  .said p {
    margin: 2px 0 0;
    color: var(--color-text);
    line-height: 1.55;
  }
  .thought .said p {
    color: var(--color-muted);
    font-style: italic;
  }
  .facts {
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
    padding: 8px 20px;
  }
  dl {
    margin: 0;
  }
  dl > div {
    padding: 12px 0;
  }
  dl > div + div {
    border-top: 1px solid var(--color-hairline);
  }
  dt {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  dd {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 8px;
    margin: 4px 0 0;
    font-size: 13px;
    overflow-wrap: anywhere;
  }
  dd small {
    flex-basis: 100%;
    color: var(--color-text);
    font-size: 12.5px;
  }
  dd.mono {
    font-size: 12px;
  }
  @media (max-width: 860px) {
    .task,
    .page {
      grid-template-columns: minmax(0, 1fr);
      gap: 14px;
    }
    .task > :global(svg) {
      display: none;
    }
    .page {
      gap: 24px;
    }
    .main h1 {
      font-size: 34px;
    }
    .card {
      padding: 20px;
    }
    a.done time {
      display: none;
    }
  }
  @media (max-width: 720px) {
    /* The board: the title wraps instead of being cut. */
    a.done {
      align-items: flex-start;
      padding: 12px 16px;
    }
    .dt strong {
      white-space: normal;
      overflow-wrap: anywhere;
    }
    .task {
      padding: 16px;
    }
    .last {
      min-width: 0;
    }
    .card {
      padding: 16px;
    }
    /* The stages: bars in one row, only the current stage says more below. */
    .spine {
      display: grid;
      grid-auto-flow: column;
      grid-auto-columns: minmax(0, 1fr);
      gap: 4px;
    }
    .spine li {
      display: contents;
    }
    .spine .seg {
      grid-row: 1;
      margin-bottom: 0;
    }
    .spine .sl,
    .spine .sn {
      grid-column: 1 / -1;
      white-space: normal;
    }
    .spine .sl {
      grid-row: 2;
      margin-top: 8px;
    }
    .spine .sn {
      grid-row: 3;
    }
    .spine li:not(.current) .sl,
    .spine li:not(.current) .sn {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip-path: inset(50%);
    }
    .steps li,
    .talk li {
      gap: 10px;
    }
  }
</style>
