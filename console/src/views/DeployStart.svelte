<script lang="ts">
  // The start of a deploy as a setup (E-255): the app's name and who it is
  // for, the building blocks as switches, how people get in, storage,
  // settings and secrets. Beside it the app's receipt writes itself: what
  // it gets, what the person adds (+) and takes away (-). Only what differs
  // from what the platform found goes to the API.
  import type { components } from "../lib/api/schema";
  import { BLOCKS, ENGINES, LOGINS, draftOf, draftProblems, parseEnv, receipt, secretName, setupFrom, type Deploy, type Draft } from "../lib/deploy";
  import { NAME } from "../lib/package";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";

  type Start = components["schemas"]["DeployStartRequest"];
  // verb names the button: a start prepares the app, an adjusted one
  // prepares it again (E-355).
  let { d, busy, onstart, verb }: { d: Deploy; busy: boolean; onstart: (body: Start) => void; verb?: string } = $props();

  let appName = $state("");
  let touched = false;
  let mode = $state<"company" | "personal">("company");
  let port = $state("");
  let draft = $state<Draft>(draftOf());
  let seeded = false;
  // The proposed name and the found setup arrive with the deploy; a person's
  // edits stay while it is read again.
  $effect(() => {
    if (!touched && d.proposedName) appName = d.proposedName;
    if (!seeded) {
      draft = draftOf(d.found);
      seeded = true;
    }
  });

  const personal = $derived(mode === "personal");
  const nameProblem = $derived(appName && !NAME.test(appName) ? "Starts with a letter; lowercase letters, digits and dashes, up to 40." : "");
  const problems = $derived(draftProblems(draft, personal));
  const lines = $derived(receipt(d.found, draft, personal));
  const domain = location.hostname.startsWith("console.") ? location.hostname.slice("console.".length) : "";
  const brings = $derived(
    d.detected?.kind === "compose" && d.detected.services?.length
      ? `The Compose file brings its own services: ${d.detected.services.join(", ")}. Packer makes a Postgres, MariaDB, MySQL, Redis or MinIO among them the cell's; switch on what it still lacks.`
      : d.found
        ? "This is what the platform found. Switch on what the app still needs, off what it does not use."
        : "Switch on what the app needs. The platform adds what its files ask for anyway.",
  );

  function submit(e: SubmitEvent) {
    e.preventDefault();
    if (!appName || nameProblem || problems.length) return;
    const setup = setupFrom(d.found, draft, personal);
    onstart({ name: appName, mode, ...(port ? { port: Number(port) } : {}), ...(setup ? { setup } : {}) });
  }

  // A pasted .env file in a setting's name becomes one row per line; its
  // secrets become secrets, without their values.
  let moved = $state<string[]>([]);
  function paste(e: ClipboardEvent, i: number) {
    const rows = parseEnv(e.clipboardData?.getData("text") ?? "");
    if (rows.length < 1 || !(e.clipboardData?.getData("text") ?? "").includes("=")) return;
    e.preventDefault();
    const plain = rows.filter((r) => !secretName(r.name));
    const hidden = rows.filter((r) => secretName(r.name)).map((r) => r.name);
    draft.settings = [...draft.settings.filter((s, j) => j !== i && !rows.some((r) => r.name === s.name)), ...plain];
    draft.secrets = [...draft.secrets.filter((s) => !hidden.includes(s.name)), ...hidden.map((name) => ({ name, description: "" }))];
    moved = hidden;
  }
  function makeSecret(i: number) {
    const [s] = draft.settings.splice(i, 1);
    if (s && !draft.secrets.some((x) => x.name === s.name)) draft.secrets.push({ name: s.name, description: "" });
  }
  const count = (n: number) => (n ? String(n) : "");
</script>

<section class="sec" aria-labelledby="h-start">
  <div class="sec-head"><h2 id="h-start">Set it up and start it</h2></div>
  <form class="start" onsubmit={submit}>
    <div class="groups">
      <fieldset class="group">
        <legend>Name and who it is for</legend>
        <label class="field">Name of the app, also its address
          <input class="mono" bind:value={appName} oninput={() => (touched = true)} autocomplete="off" spellcheck="false" aria-invalid={!!nameProblem} /></label>
        {#if nameProblem}<p class="problem">{nameProblem}</p>{/if}
        <div class="who">
          <Segmented bind:value={mode} label="Who it is for" options={[["company", "For the company"], ["personal", "Just for me"]]} />
          <small>{personal ? "Only you open it, nobody approves it, and it goes away when you stop opening it." : "Everyone you let in can open it. You see what it gets before it installs."}</small>
        </div>
      </fieldset>

      <fieldset class="group">
        <legend>What the cell runs for it</legend>
        <p class="lead">{brings}</p>
        <div class="blocks">
          {#each BLOCKS as b (b.key)}
            {@const x = draft.blocks[b.key]}
            {@const off = personal && b.key === "models"}
            <div class="block" class:on={x.use && !off}>
              <button type="button" class="flip" role="switch" aria-checked={x.use && !off} disabled={off} onclick={() => (x.use = !x.use)}>
                <span class="glyph"><Icon name={b.icon} size={17} /></span>
                <span class="what"><strong>{b.title}</strong><small>{off ? "Personal apps use no models of their own." : b.text}</small></span>
                <span class="knob" aria-hidden="true"></span>
              </button>
              {#if x.use && !off}
                <div class="wire">
                  {#if b.key === "database"}
                    <label><span>Engine</span><select class="input" bind:value={draft.engine} aria-label="Database engine">{#each ENGINES as [k, t] (k)}<option value={k}>{t}</option>{/each}</select></label>
                  {/if}
                  <label><span>The app reads it from</span><input class="input mono" bind:value={x.env} spellcheck="false" autocomplete="off" aria-label="{b.title}: variable" /></label>
                  {#if b.keyEnv}<label><span>and its key from</span><input class="input mono" bind:value={x.keyEnv} spellcheck="false" autocomplete="off" aria-label="{b.title}: key variable" /></label>{/if}
                </div>
              {/if}
            </div>
          {/each}
        </div>
      </fieldset>

      <fieldset class="group">
        <legend>How people get in</legend>
        {#if personal}
          <p class="lead">Only you, through the cell's login. A personal app opens no ports and no other names.</p>
        {:else}
          <Segmented bind:value={draft.login} label="How people sign in" options={LOGINS} />
        {/if}
        <label class="field port">Port it listens on
          <input class="mono" type="number" min="1" max="65535" bind:value={port} placeholder={d.detected?.port ? String(d.detected.port) : "found by the platform"} /></label>
        {#if !personal}
          <details class="more" open={draft.ports.length + draft.hosts.length > 0}>
            <summary>More ways in <span class="count">{count(draft.ports.length + draft.hosts.length)}</span></summary>
            <p class="lead">Ports on the cell's address for clients other than a browser (calls, games, mail), and further names. An admin opens each.</p>
            {#each draft.ports as p, i (i)}
              <div class="row-edit ports">
                <input class="input mono" type="number" min="1" max="65535" bind:value={p.port} placeholder="7882" aria-label="Port" />
                <Segmented bind:value={p.protocol} label="Protocol" options={[["TCP", "TCP"], ["UDP", "UDP"]]} />
                <input class="input" bind:value={p.description} placeholder="What it is for" aria-label="What the port is for" />
                <button type="button" class="drop" aria-label="Remove port {p.port}" onclick={() => draft.ports.splice(i, 1)}><Icon name="x" size={14} /></button>
              </div>
            {/each}
            {#each draft.hosts as h, i (i)}
              <div class="row-edit hosts">
                <span class="host"><input class="input mono" bind:value={h.subdomain} placeholder="turn" spellcheck="false" autocomplete="off" aria-label="Name" />{#if domain}<span class="mono">.{domain}</span>{/if}</span>
                <Segmented bind:value={h.kind} label="Kind" options={[["http", "Web"], ["tcp", "TLS stream"]]} />
                <input class="input mono" type="number" min="1" max="65535" bind:value={h.port} placeholder="port" aria-label="Port of the name" />
                <button type="button" class="drop" aria-label="Remove name {h.subdomain}" onclick={() => draft.hosts.splice(i, 1)}><Icon name="x" size={14} /></button>
              </div>
            {/each}
            <div class="adds">
              <Button kind="plain" size="sm" disabled={draft.ports.length >= 16} onclick={() => draft.ports.push({ port: "", protocol: "UDP", description: "" })}><Icon name="plus" size={13} stroke={2} />Port</Button>
              <Button kind="plain" size="sm" disabled={draft.hosts.length >= 4} onclick={() => draft.hosts.push({ subdomain: "", kind: "http", port: "" })}><Icon name="plus" size={13} stroke={2} />Name</Button>
            </div>
          </details>
        {/if}
      </fieldset>

      <details class="group more" open={draft.storage.length > 0}>
        <summary>Storage <span class="count">{count(draft.storage.length)}</span></summary>
        <p class="lead">Folders the app keeps across restarts and updates. Everything else starts fresh.</p>
        {#each draft.storage as s, i (i)}
          <div class="row-edit storage">
            <input class="input mono" bind:value={s.path} placeholder="/data" spellcheck="false" autocomplete="off" aria-label="Folder" />
            <span class="size"><input class="input mono" type="number" min="0.1" step="any" bind:value={s.size} aria-label="Size in GiB" /><span>GiB</span></span>
            <button type="button" class="drop" aria-label="Remove folder {s.path}" onclick={() => draft.storage.splice(i, 1)}><Icon name="x" size={14} /></button>
          </div>
        {/each}
        <div class="adds"><Button kind="plain" size="sm" disabled={draft.storage.length >= 16} onclick={() => draft.storage.push({ path: "", size: "1" })}><Icon name="plus" size={13} stroke={2} />Folder</Button></div>
      </details>

      <details class="group more" open={draft.settings.length > 0}>
        <summary>Settings <span class="count">{count(draft.settings.length)}</span></summary>
        <p class="lead">Values the app reads from its environment. Paste an .env file into a name to add all of it.</p>
        {#each draft.settings as s, i (i)}
          <div class="row-edit settings">
            <input class="input mono" bind:value={s.name} onpaste={(e) => paste(e, i)} placeholder="TZ" spellcheck="false" autocomplete="off" aria-label="Setting name" />
            {#if secretName(s.name)}
              <Button kind="outline" size="sm" onclick={() => makeSecret(i)}><Icon name="lock" size={13} stroke={2} />Make it a secret</Button>
            {:else}
              <input class="input mono" bind:value={s.value} placeholder="Europe/Berlin" spellcheck="false" autocomplete="off" aria-label="Value of {s.name || 'the setting'}" />
            {/if}
            <button type="button" class="drop" aria-label="Remove setting {s.name}" onclick={() => draft.settings.splice(i, 1)}><Icon name="x" size={14} /></button>
          </div>
        {/each}
        {#if moved.length}<p class="lead"><Icon name="lock" size={13} stroke={2} />{moved.join(", ")} went to Secrets: you enter {moved.length === 1 ? "its value" : "their values"} after the start.</p>{/if}
        <div class="adds"><Button kind="plain" size="sm" disabled={draft.settings.length >= 64} onclick={() => draft.settings.push({ name: "", value: "" })}><Icon name="plus" size={13} stroke={2} />Setting</Button></div>
      </details>

      <details class="group more" open={draft.secrets.length > 0}>
        <summary>Secrets <span class="count">{count(draft.secrets.length)}</span></summary>
        <p class="lead"><Icon name="lock" size={13} stroke={2} />Passwords and keys only a person knows. Name them here; you enter their values after the start, and nobody reads them back.</p>
        {#each draft.secrets as s, i (i)}
          <div class="row-edit settings">
            <input class="input mono" bind:value={s.name} placeholder="SMTP_PASSWORD" spellcheck="false" autocomplete="off" aria-label="Secret name" />
            <input class="input" bind:value={s.description} placeholder="What it is, so the person who enters it knows" aria-label="What {s.name || 'the secret'} is" />
            <button type="button" class="drop" aria-label="Remove secret {s.name}" onclick={() => draft.secrets.splice(i, 1)}><Icon name="x" size={14} /></button>
          </div>
        {/each}
        <div class="adds"><Button kind="plain" size="sm" disabled={draft.secrets.length >= 16} onclick={() => draft.secrets.push({ name: "", description: "" })}><Icon name="plus" size={13} stroke={2} />Secret</Button></div>
      </details>
    </div>

    <aside class="receipt" aria-labelledby="h-receipt">
      <h3 id="h-receipt"><span class="mono">{appName || "the app"}</span>{#if domain}<span class="dom mono">.{domain}</span>{/if}</h3>
      <ul>
        {#each lines as l, i (i)}
          <li class:gone={l.mark === "-"}>
            <span class="mark mono" aria-label={l.mark === "+" ? "added" : l.mark === "-" ? "removed" : undefined}>{l.mark}</span>
            <Icon name={l.icon} size={14} />
            <span class="text">{l.text}{#if l.detail}<small class="mono">{l.detail}</small>{/if}</span>
          </li>
        {/each}
      </ul>
      {#if problems.length}
        <ul class="problems">{#each problems as p (p)}<li>{p}</li>{/each}</ul>
      {/if}
      <p class="decides">{personal ? "Installs at once, only for you." : "The platform prepares it; you see what it gets, then install it."}</p>
      <Button type="submit" size="lg" disabled={busy || !appName || !!nameProblem || problems.length > 0}>{verb ?? (personal ? "Install it for me" : "Prepare it")}</Button>
    </aside>
  </form>
</section>

<style>
  .start {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 320px;
    gap: 28px;
    align-items: start;
  }
  .groups {
    display: grid;
    gap: 14px;
    min-width: 0;
  }
  .group {
    display: grid;
    gap: 14px;
    min-width: 0;
    margin: 0;
    padding: 18px 20px 20px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-panel);
  }
  legend,
  summary {
    padding: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--color-ink);
  }
  /* A fieldset's legend sits on its border; float it inside like a heading. */
  legend {
    float: left;
    width: 100%;
  }
  .lead {
    display: flex;
    align-items: center;
    gap: 6px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .who {
    display: grid;
    gap: 6px;
    justify-items: start;
  }
  .who small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .port {
    max-width: 220px;
  }
  .problem {
    margin: 0;
    font-size: 13px;
    color: var(--color-warn-ink);
  }
  input[aria-invalid="true"] {
    border-color: var(--color-warn);
  }

  /* The building blocks: a switch each; on, it shows the variable it fills. */
  .blocks {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 10px;
  }
  .block {
    display: grid;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    transition: border-color 0.16s ease;
  }
  .block.on {
    border-color: var(--color-line-strong);
    background: var(--color-surface);
  }
  .flip {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: start;
    gap: 12px;
    padding: 14px;
    border: 0;
    background: none;
    text-align: left;
    color: inherit;
    border-radius: var(--radius-box);
  }
  .flip:disabled {
    opacity: 0.55;
  }
  .glyph {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 32px;
    height: 32px;
    border-radius: 10px;
    background: var(--color-tile);
    color: var(--color-text);
    transition:
      background-color 0.16s ease,
      color 0.16s ease;
  }
  .on .glyph {
    background: var(--color-ink);
    color: var(--color-on-ink);
  }
  .what {
    display: grid;
    gap: 3px;
  }
  .what strong {
    font-size: 14px;
    font-weight: 600;
    color: var(--color-ink);
  }
  .what small {
    font-size: 12.5px;
    line-height: 1.45;
    color: var(--color-text);
  }
  .knob {
    position: relative;
    width: 30px;
    height: 18px;
    margin-top: 2px;
    border-radius: 9px;
    background: var(--color-track);
    box-shadow: inset 0 0 0 1px var(--color-line-strong);
    transition: background-color 0.16s ease;
  }
  .knob::after {
    content: "";
    position: absolute;
    top: 3px;
    left: 3px;
    width: 12px;
    height: 12px;
    border-radius: 50%;
    background: var(--color-muted);
    transition: transform 0.16s ease;
  }
  .on .knob {
    background: var(--color-ink);
    box-shadow: none;
  }
  .on .knob::after {
    transform: translateX(12px);
    background: var(--color-on-ink);
  }
  .wire {
    display: grid;
    gap: 8px;
    padding: 0 14px 14px 58px;
  }
  .wire label {
    display: grid;
    gap: 4px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .wire .input {
    height: 32px;
    font-size: 12.5px;
  }

  /* More: closed sections that say how much they hold. */
  .more summary {
    display: flex;
    align-items: center;
    gap: 8px;
    cursor: pointer;
    list-style: none;
  }
  .more summary::-webkit-details-marker {
    display: none;
  }
  .more summary::before {
    content: "";
    width: 6px;
    height: 6px;
    border-right: 1.5px solid var(--color-muted);
    border-bottom: 1.5px solid var(--color-muted);
    transform: rotate(-45deg);
    transition: transform 0.16s ease;
  }
  .more[open] summary::before {
    transform: rotate(45deg);
  }
  .more[open] {
    gap: 12px;
  }
  details.group:not([open]) {
    padding-bottom: 18px;
  }
  .count {
    font-family: var(--font-mono);
    font-weight: 400;
    color: var(--color-muted);
  }
  details.more:not(.group) {
    display: grid;
    gap: 10px;
  }
  .row-edit {
    display: grid;
    align-items: center;
    gap: 8px;
  }
  .row-edit .input {
    width: 100%;
    min-width: 0;
    height: 34px;
    font-size: 13px;
  }
  .ports {
    grid-template-columns: 96px auto minmax(0, 1fr) auto;
  }
  .hosts {
    grid-template-columns: minmax(0, 1fr) auto 96px auto;
  }
  .storage {
    grid-template-columns: minmax(0, 1fr) 130px auto;
  }
  .settings {
    grid-template-columns: minmax(0, 0.8fr) minmax(0, 1.2fr) auto;
  }
  .host,
  .size {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .drop {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 30px;
    height: 30px;
    border: 0;
    border-radius: var(--radius-control);
    background: none;
    color: var(--color-muted);
  }
  .drop:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  .adds {
    display: flex;
    gap: 4px;
    margin-left: -8px;
  }

  /* The receipt: what the app gets, writing itself as the person chooses. */
  .receipt {
    position: sticky;
    top: 24px;
    display: grid;
    gap: 14px;
    padding: 18px 18px 20px;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    box-shadow: var(--shadow-raised);
    border: 1px solid var(--color-line);
  }
  .receipt h3 {
    margin: 0;
    padding-bottom: 12px;
    border-bottom: 1px dashed var(--color-line-strong);
    font-size: 15px;
    font-weight: 600;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .dom {
    font-weight: 400;
    color: var(--color-muted);
  }
  .receipt ul {
    display: grid;
    gap: 9px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .receipt li {
    display: grid;
    grid-template-columns: 10px 14px minmax(0, 1fr);
    align-items: start;
    gap: 8px;
    font-size: 13px;
    color: var(--color-ink);
  }
  .receipt li :global(svg) {
    margin-top: 2px;
    color: var(--color-text);
  }
  .mark {
    font-size: 13px;
    color: var(--color-ink);
  }
  .text {
    display: grid;
    gap: 1px;
    min-width: 0;
  }
  .text small {
    font-size: 11.5px;
    color: var(--color-muted);
    overflow-wrap: anywhere;
  }
  .gone .text {
    color: var(--color-muted);
    text-decoration: line-through;
  }
  .receipt .problems {
    gap: 6px;
    padding: 10px 12px;
    border-radius: var(--radius-control);
    background: var(--color-warn-bg);
  }
  .problems li {
    display: block;
    font-size: 12.5px;
    color: var(--color-warn-text);
  }
  .decides {
    margin: 0;
    padding-top: 12px;
    border-top: 1px dashed var(--color-line-strong);
    font-size: 12.5px;
    color: var(--color-text);
  }

  @media (max-width: 980px) {
    .start {
      grid-template-columns: minmax(0, 1fr);
    }
    .receipt {
      position: static;
    }
  }
  @media (max-width: 640px) {
    .blocks {
      grid-template-columns: minmax(0, 1fr);
    }
    .group {
      padding: 16px;
    }
    .ports,
    .hosts {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .ports .input:not(.mono),
    .hosts .input[type="number"] {
      grid-column: 1;
    }
    .wire {
      padding-left: 14px;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .knob,
    .knob::after,
    .glyph,
    .block,
    .more summary::before {
      transition: none;
    }
  }
</style>
