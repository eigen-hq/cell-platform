<script lang="ts">
  // One deploy on its own page: what was given, what the platform found,
  // where it stands and what waits for a person: its start (a name, for the
  // company or for one person), credentials, a manifest, cancelling it,
  // running it again (E-186, E-195, E-199). Credentials go one way: the
  // page sends them and keeps nothing; the API never returns them (E-103).
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { again, deployState, draftOf, ended, given, missing, receipt, stageLabel, startable, takesCredentials, uploadProblem, type Deploy } from "../lib/deploy";
  import { newest, STALE } from "../lib/newest";
    import { tagTone } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { ago } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import DeployScan from "./DeployScan.svelte";
  import DeployStart from "./DeployStart.svelte";
  import Icon from "../lib/ui/Icon.svelte";
    import Tag from "../lib/ui/Tag.svelte";

  type Files = components["schemas"]["DeployFiles"];

  let { name, me = "", onnavigate }: { name: string; me?: string; onnavigate: (href: string) => void } = $props();
  let d = $state<Deploy | null>(null);
  let failed = $state("");
  let busy = $state(false);
  let note = $state<{ text: string; bad?: boolean } | null>(null);

  const why = (e: unknown) => (e instanceof Error ? e.message : String(e));
  const path = () => ({ params: { path: { name } } });

  const guard = newest();
  async function load() {
    try {
      const answer = await guard(api.GET("/v0/deploys/{name}", path()));
      if (answer === STALE) return;
      d = must(answer);
      failed = "";
    } catch (e) {
      failed = why(e);
    }
  }
  // Quickly while it moves; slowly once it ended (an approval or a run
  // again still shows up).
  const live = $derived(!d || !ended(d));
  $effect(() => {
    load();
    const t = setInterval(load, live ? 3000 : 15000);
    return () => clearInterval(t);
  });

  // Runs an action, then reads the deploy again.
  async function act(what: () => Promise<unknown>, done?: string) {
    busy = true;
    note = null;
    try {
      await what();
      if (done) note = { text: done };
      await load();
    } catch (e) {
      note = { text: why(e), bad: true };
    } finally {
      busy = false;
    }
  }

  // Agent first (E-355): a person's own deploy, freshly read, prepares by
  // itself for the company under the proposed name; Install is their one
  // look at what it prepared. One that does not start (a name taken, no
  // port found) shows the setup instead.
  const PREPARES = new Set(["git", "upload", "image", "compose", "manifest", "catalog"]);
  let preparing = false;
  let prepareProblem = $state("");
  const prepares = $derived(!!d && startable(d) && !prepareProblem && d.requester.name === me && PREPARES.has(d.input.kind) && Date.now() - Date.parse(d.createdAt) < 15 * 60_000);
  $effect(() => {
    if (!d || !prepares || preparing) return;
    preparing = true;
    const body = { name: d.proposedName || d.name, mode: "company" as const };
    api
      .POST("/v0/deploys/{name}/start", { ...path(), body })
      .then((r) => {
        must(r);
        return load();
      })
      .catch((e) => (prepareProblem = why(e)));
  });

  // What it prepared, in plain words, and the one click that installs it.
  let adjusting = $state(false);
  const gets = $derived(d?.found ? receipt(d.found, draftOf(d.found), d.start?.mode === "personal") : []);
  function install() {
    const change = d?.change;
    if (!change) return;
    // The approval names the app's revision the change was made for: none
    // for an install, the running app's for an update.
    const at = { params: { path: { name: change } } };
    act(async () => {
      const revision = must(await api.GET("/v0/changes/{name}", at)).revision ?? "";
      must(await api.POST("/v0/changes/{name}/approve", { ...at, body: { revision } }));
    });
  }
  function adjust(body: components["schemas"]["DeployStartRequest"]) {
    act(async () => {
      const next = must(await api.POST("/v0/deploys/{name}/adjust", { ...path(), body }));
      onnavigate(itemPath("/deploys", next.name));
    });
  }

  // Credentials: only the filled fields go, and the fields empty after.
  let values = $state<Record<string, string>>({});
  const filled = $derived(Object.fromEntries(Object.entries(values).filter(([, v]) => v)));
  function enter(e: SubmitEvent) {
    e.preventDefault();
    if (!Object.keys(filled).length) return;
    const sent = filled;
    act(async () => {
      must(await api.PUT("/v0/deploys/{name}/credentials", { ...path(), body: { values: sent } }));
      values = {};
    }, "Saved in the cell. Nobody sees them again, not even here.");
  }

  // A manifest written by a person, when the platform could not make one.
  let yaml = $state("");
  function give(e: SubmitEvent) {
    e.preventDefault();
    act(async () => {
      must(await api.PUT("/v0/deploys/{name}/manifest", { ...path(), body: { manifestYaml: yaml, reason: "manifest written in the console" } }));
      yaml = "";
    });
  }

  // Run again: read anew, with a new version of the file, or new files.
  let rerun = $state(false);
  let text = $state("");
  let archive = $state<File | null>(null);
  // The folder of the app in the archive: a new release may name it anew.
  let folder = $state("");
  const archiveProblem = $derived(archive ? uploadProblem(archive) : "");
  function runAgain() {
    if (!d) return;
    const kind = again(d);
    act(async () => {
      const next =
        kind === "files" && archive
          ? must(await api.POST("/v0/deploys/upload", { params: { query: { file: archive.name, again: name, path: folder.trim() } }, body: "", bodySerializer: () => archive, headers: { "Content-Type": "application/octet-stream" } }))
          : must(await api.POST("/v0/deploys/{name}/again", { ...path(), body: kind === "text" ? { text } : {} }));
      onnavigate(itemPath("/deploys", next.name));
    });
  }
  function openRerun() {
    if (!d) return;
    if (again(d) === "read") return runAgain();
    text = d.input.text ?? "";
    archive = null;
    folder = d.input.path ?? "";
    rerun = true;
  }

  // The file the platform went by, read once from the fetched files.
  let shown = $state<Files | null>(null);
  const looked = $derived(d?.source && d.detected?.path ? d.detected.path : "");
  $effect(() => {
    if (!looked) return;
    const file = looked;
    let gone = false;
    api
      .GET("/v0/deploys/{name}/files", { params: { path: { name }, query: { path: file } } })
      .then((r) => {
        if (!gone) shown = must(r);
      })
      .catch((e) => {
        if (!gone) shown = { path: file, withheld: why(e) };
      });
    return () => {
      gone = true;
    };
  });

  const found: Record<NonNullable<Deploy["detected"]>["kind"], string> = {
    manifest: "An App manifest",
    compose: "A Compose file",
    dockerfile: "A Dockerfile",
    language: "Source code without a Dockerfile",
    image: "A finished image",
    catalog: "An app of the catalog",
    app: "A personal app",
    unknown: "Nothing the rules know: the agent reads it once you start it",
  };
  const title = $derived(d ? (d.start?.name ?? d.proposedName ?? d.name) : name);
  const now = $derived(d ? deployState(d) : null);
</script>

<nav class="crumb" aria-label="Breadcrumb"><a href="/apps">Apps</a><span aria-hidden="true">/</span><span>{title}</span></nav>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

{#if d && now}
  <header class="page-head head">
    <div>
      <p class="id">
        <Tag tone={tagTone(now.tone)}>{now.label}</Tag>
        <span class="chip mono">{d.name}</span>
        {#if d.change}<a class="chip" href={itemPath("/changes", d.change)}><Icon name="changes" size={12} stroke={2} />The change</a>{/if}
        {#if d.task}<a class="chip" href={itemPath("/agents", d.task)}><Icon name="agents" size={12} stroke={2} />Packer's work</a>{/if}
        {#if d.app}<a class="chip mono" href={itemPath("/apps", d.app)}><Icon name="apps" size={12} stroke={2} />{d.app}</a>{/if}
        {#if d.start?.follows}<a class="chip" href={itemPath("/deploys", d.start.follows)}>The deploy before</a>{/if}
      </p>
      <h1>{d.question || d.summary || now.label}</h1>
      <p>
        From {given(d)}, asked by {d.requester.name} {ago(d.createdAt)}.
        {#if d.start}Started by {d.start.by} as {d.start.mode === "personal" ? `a personal app of ${d.start.owner ?? d.start.by}` : "a company app"}.{/if}
      </p>
    </div>
    <div class="end">
      {#if d.stage === "Ready" && d.url}
        <a class="open" href={d.url} target="_blank" rel="noopener noreferrer">Open {title}<Icon name="external" size={14} stroke={2} /></a>
      {:else if !ended(d)}
        <Button kind="warn" disabled={busy} onclick={() => act(async () => must(await api.POST("/v0/deploys/{name}/cancel", path())))}>Cancel deploy</Button>
      {/if}
      {#if again(d) !== "none" && !rerun}
        <Button kind="outline" disabled={busy} onclick={openRerun}><Icon name="restart" size={14} stroke={2} />Run again</Button>
      {/if}
    </div>
  </header>

  {#if note}<p class={note.bad ? "fail" : "note"} role={note.bad ? "alert" : "status"}>{note.text}</p>{/if}

  {#if prepares}
    <p class="note" role="status">Preparing {title}: the platform reads what it needs.</p>
  {:else if startable(d)}
    {#if prepareProblem}<p class="fail" role="alert">{prepareProblem}</p>{/if}
    <DeployStart {d} {busy} onstart={(body) => act(async () => must(await api.POST("/v0/deploys/{name}/start", { ...path(), body })))} />
  {/if}

  {#if d.stage === "WaitingForApproval" && d.change && !adjusting}
    <section class="sec" aria-labelledby="h-install">
      <div class="card ready">
        <h2 id="h-install">{title} is ready to install</h2>
        <p class="hint">This is what it gets. Nothing runs until you install it.</p>
        <ul class="gets">
          {#each gets as g, i (i)}<li><Icon name={g.icon} size={15} stroke={2} />{g.icon === "disk" ? `Storage, ${g.detail}` : g.text}</li>{/each}
        </ul>
        <div class="buttons">
          <Button size="lg" disabled={busy} onclick={install}>Install {title}</Button>
          <Button kind="outline" disabled={busy} onclick={() => (adjusting = true)}>Adjust</Button>
        </div>
      </div>
    </section>
  {/if}

  {#if adjusting && d.start && d.stage === "WaitingForApproval"}
    <DeployStart {d} {busy} verb="Prepare it again" onstart={adjust} />
    <div><Button kind="plain" onclick={() => (adjusting = false)}>Keep it as it is</Button></div>
  {/if}

  {#if takesCredentials(d)}
    <section class="sec" aria-labelledby="h-creds">
      <div class="sec-head">
        <h2 id="h-creds">Credentials</h2>
        <span>{missing(d).length ? `${missing(d).length} of ${d.credentials.length} still missing` : "all set"}</span>
      </div>
      <form class="card" onsubmit={enter}>
        <p class="hint"><Icon name="lock" size={13} stroke={2} />They go straight into the cell. No agent and no page reads them back; to change one, enter it again.</p>
        {#each d.credentials as c (c.name)}
          <label class="field">
            <span class="cred"><span class="mono">{c.name}</span>{#if c.set}<Tag tone="ok">set</Tag>{/if}</span>
            {#if c.description}<small>{c.description}</small>{/if}
            <textarea class="cred-value mono" rows="1" autocomplete="off" spellcheck="false" bind:value={values[c.name]} placeholder={c.set ? "set; type to replace it" : ""}></textarea>
          </label>
        {/each}
        <div><Button type="submit" disabled={busy || !Object.keys(filled).length}>Save credentials</Button></div>
      </form>
    </section>
  {/if}

  {#if d.stage === "WaitingForYou" && d.start}
    <section class="sec" aria-labelledby="h-manifest">
      <div class="sec-head"><h2 id="h-manifest">Give it a manifest</h2></div>
      <form class="card" onsubmit={give}>
        <p class="hint">Write the App manifest yourself; the platform checks it and installs it as this deploy. Or cancel and run it again with other files.</p>
        <label class="field">App manifest
          <textarea bind:value={yaml} rows="9" spellcheck="false" placeholder={"apiVersion: cell.internal/v1alpha1\nkind: App\nmetadata:\n  name: " + title + "\nspec: ..."}></textarea></label>
        <div><Button type="submit" disabled={busy || !yaml.trim()}>Install this manifest</Button></div>
      </form>
    </section>
  {/if}

  {#if rerun}
    <section class="sec" aria-labelledby="h-again">
      <div class="sec-head"><h2 id="h-again">Run it again</h2></div>
      <div class="card">
        {#if again(d) === "files"}
          <label class="field">New files, as a .zip, .tar.gz or .tgz
            <input type="file" accept=".zip,.tar.gz,.tgz" onchange={(e) => (archive = e.currentTarget.files?.[0] ?? null)} /></label>
          {#if archiveProblem}<p class="problem">{archiveProblem}</p>{/if}
          <label class="field">Folder of the app in it, empty for the top
            <input class="mono" bind:value={folder} autocomplete="off" spellcheck="false" /></label>
        {:else}
          <label class="field">The new version of the file
            <textarea bind:value={text} rows="9" spellcheck="false"></textarea></label>
        {/if}
        <div class="buttons">
          <Button disabled={busy || (again(d) === "files" ? !archive || !!archiveProblem : !text.trim())} onclick={runAgain}>Run again</Button>
          <Button kind="plain" onclick={() => (rerun = false)}>Cancel</Button>
        </div>
      </div>
    </section>
  {/if}

  {#if d.detected}
    <section class="sec" aria-labelledby="h-found">
      <div class="sec-head"><h2 id="h-found">What the platform found</h2></div>
      <dl class="found">
        <div><dt>It is</dt><dd>{found[d.detected.kind]}{#if d.detected.path}, <span class="mono">{d.detected.path}</span>{/if}</dd></div>
        {#if d.detected.port}<div><dt>Listens on</dt><dd class="mono">{d.detected.port}</dd></div>{/if}
        {#if d.detected.services?.length}<div><dt>Services</dt><dd class="mono">{d.detected.services.join(", ")}</dd></div>{/if}
        {#if d.detected.platforms?.length}<div><dt>Runs on</dt><dd class="mono">{d.detected.platforms.join(", ")}</dd></div>{/if}
        {#if d.commit}<div><dt>Commit</dt><dd class="mono">{d.commit.slice(0, 10)}</dd></div>{/if}
        {#if d.image}<div><dt>Image</dt><dd class="mono">{d.image}</dd></div>{/if}
      </dl>
      {#if d.detected.scan}<DeployScan scan={d.detected.scan} />{/if}
      {#if shown}
        <figure class="file">
          <figcaption class="mono">{shown.path}</figcaption>
          {#if shown.withheld}<p class="hint">{shown.withheld}</p>{/if}
          {#if shown.text}<pre>{shown.text}</pre>{/if}
          {#if shown.truncated}<p class="hint">The file goes on.</p>{/if}
        </figure>
      {/if}
    </section>
  {/if}

  <section class="sec" aria-labelledby="h-steps">
    <div class="sec-head"><h2 id="h-steps">Steps</h2></div>
    <ol class="list steps">
      {#each d.history as h, i (i)}
        <li class="row step">
          <span>{stageLabel(h.stage)}</span>
          <small>{h.note ?? ""}</small>
          <time datetime={h.at}>{ago(h.at)}</time>
        </li>
      {/each}
    </ol>
  </section>
{:else if !failed}
  <p class="empty plain">Reading the deploy</p>
{/if}

<style>
  .crumb {
    display: flex;
    gap: 8px;
    font-size: 13px;
    color: var(--color-muted);
  }
  .crumb a:hover,
  .crumb span:last-child {
    color: var(--color-ink);
  }
  .head {
    margin-top: 24px;
  }
  .page-head p.id {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    margin: 0 0 18px;
    font-size: 13px;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 22px;
    padding: 0 8px;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    color: var(--color-text);
    font-size: 11.5px;
  }
  a.chip:hover {
    color: var(--color-ink);
  }
  .end {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
  }
  .open {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 40px;
    padding: 0 16px 0 18px;
    border-radius: var(--radius-tile);
    background: var(--color-ink);
    color: var(--color-on-ink);
    font-weight: 500;
  }
  .note {
    margin: 16px 0 0;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .card {
    display: grid;
    gap: 14px;
    max-width: 640px;
    padding: 20px;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
  }
  /* The one look before an install (E-355): what the app gets, then Install. */
  .ready {
    max-width: 720px;
    gap: 18px;
    padding: 28px;
    background: var(--color-surface-2);
  }
  .ready h2 {
    margin: 0;
    font-size: 24px;
    letter-spacing: -0.01em;
    color: var(--color-ink);
  }
  .gets {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
    gap: 10px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .gets li {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 12px 14px;
    border-radius: var(--radius-control);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    color: var(--color-ink);
    font-size: 14px;
  }
  .field small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  /* ponytail: masked by -webkit-text-security (Chromium, Safari, current Firefox); a textarea keeps a PEM key's line breaks. */
  .cred-value {
    -webkit-text-security: disc;
    resize: vertical;
  }
  .cred {
    display: flex;
    align-items: center;
    gap: 8px;
    color: var(--color-ink);
  }
  .hint {
    display: flex;
    align-items: center;
    gap: 6px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .problem {
    margin: 0;
    font-size: 13px;
    color: var(--color-warn-ink);
  }
  .buttons {
    display: flex;
    gap: 8px;
  }
  .found {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: 8px 24px;
    margin: 0;
    font-size: 13.5px;
  }
  .found div {
    display: contents;
  }
  .found dt {
    color: var(--color-muted);
  }
  .found dd {
    margin: 0;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .file {
    margin: 18px 0 0;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    overflow: hidden;
  }
  .file figcaption {
    padding: 8px 14px;
    border-bottom: 1px solid var(--color-hairline);
    font-size: 12px;
    color: var(--color-text);
  }
  .file .hint {
    padding: 8px 14px 0;
  }
  .file pre {
    margin: 0;
    padding: 12px 14px;
    max-height: 360px;
    overflow: auto;
    font: 12.5px/1.6 var(--font-mono);
    color: var(--color-ink);
  }
  .step {
    display: grid;
    grid-template-columns: 180px minmax(0, 1fr) auto;
    gap: 16px;
    padding: 12px 18px;
    font-size: 13.5px;
  }
  .step small {
    color: var(--color-text);
  }
  .step time {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .empty.plain {
    padding: 0;
    margin-top: 24px;
  }
  @media (max-width: 860px) {
    .step {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .step small {
      grid-column: 1 / -1;
      grid-row: 2;
    }
  }
</style>
