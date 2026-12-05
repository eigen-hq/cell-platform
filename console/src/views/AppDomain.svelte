<script lang="ts">
  // The app's own domain (E-330): the admin types a name, sets the one DNS
  // record shown, and watches it go live. The cell address stays.
  import type { components } from "../lib/api/schema";
  import { obj, open, type Change } from "../lib/change";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Tag from "../lib/ui/Tag.svelte";

  type App = components["schemas"]["App"];
  let {
    app,
    admin,
    changes,
    ask,
  }: { app: App; admin: boolean; changes: Change[]; ask: (patch: Record<string, unknown>, reason: string) => Promise<void> } = $props();

  const title = $derived(app.title || app.name);
  const cellDomain = location.hostname.replace(/^console\./, "");
  const cellHost = $derived(`${String(obj(obj(app.spec).access).subdomain ?? app.name)}.${cellDomain}`);
  const asked = $derived(String(obj(obj(app.spec).access).domain ?? ""));
  const former = $derived((obj(obj(app.spec).access).formerDomains as string[] | undefined) ?? []);
  const addr = $derived(app.url?.replace(/^https:\/\//, "") ?? cellHost);
  const d = $derived(app.domain);
  const pending = $derived(changes.some((c) => open(c) && c.action === "update" && ("domain" in obj(obj(c.patch).access) || "formerDomains" in obj(obj(c.patch).access))));
  // A name the app leaves keeps sending people on, so links keep working.
  const leaving = (to: string | null) => [asked, ...former].filter((n) => n && n !== to).slice(0, 4);

  // DNS, certificate, live: how far the name is, as three steps.
  const steps = ["DNS record", "Certificate", "Live"] as const;
  const at = $derived(!d ? -1 : d.state === "Live" ? 3 : d.state === "Issuing" ? 1 : d.message && !d.record ? -1 : 0);
  const word = $derived(!d ? "Asked for" : d.state === "Live" ? "Live" : d.state === "Issuing" ? "Getting a certificate" : d.record ? "Waiting for DNS" : "Not possible here");

  let draft = $state<string | null>(null);
  let sure = $state(false);
  let busy = $state(false);
  const name = $derived((draft ?? "").trim().toLowerCase().replace(/^https?:\/\//, "").replace(/\/.*$/, "").replace(/\.$/, ""));
  const wrong = $derived(
    !name
      ? ""
      : !/^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$/.test(name)
        ? "That is not a domain name. Type one like wiki.example.com."
        : name.endsWith(`.${cellDomain}`)
          ? `That is a name of the cell's own domain. ${title} already has ${cellHost}.`
          : name === asked
            ? `${title} already uses ${name}.`
            : "",
  );

  async function send(patch: Record<string, unknown>, reason: string) {
    if (busy) return;
    busy = true;
    try {
      await ask({ access: patch }, reason);
      draft = null;
      sure = false;
    } finally {
      busy = false;
    }
  }
  function use(e: SubmitEvent) {
    e.preventDefault();
    if (name && !wrong) send({ domain: name, formerDomains: leaving(name) }, asked ? `move ${title} from ${asked} to ${name}, from the console` : `put ${title} on ${name}, from the console`);
  }

  let copied = $state("");
  async function copy(text: string) {
    await navigator.clipboard.writeText(text);
    copied = text;
    setTimeout(() => copied === text && (copied = ""), 1600);
  }
</script>

{#if asked || former.length || admin}
  <section class="sec" aria-labelledby="h-domain">
    <div class="sec-head">
      <h2 id="h-domain">Domain</h2>
      <span>where people open {title}</span>
      {#if admin && !app.owner && !app.copyOf}
        <span class="end">
          {#if pending}
            <span class="muted">A domain change is on its way.</span>
          {:else if draft === null}
            <button class="go" onclick={() => ((draft = ""), (sure = false))}>{asked ? "Change domain" : "Use your own domain"}<Icon name="arrow" size={13} stroke={2.2} /></button>
          {/if}
        </span>
      {/if}
    </div>

    <div class="panel">
      {#if asked}
        <div class="own" class:live={d?.state === "Live"}>
          <span class="name"><Icon name="globe" size={16} />{asked}</span>
          <Tag tone={d?.state === "Live" ? "ok" : d?.record || d?.state === "Issuing" ? "neutral" : "warn"}>{word}</Tag>
          <ol class="steps" aria-label="How far {asked} is">
            {#each steps as s, i (s)}
              <li class:done={i < at || at === 3} class:now={i === at && at < 3}>{s}</li>
            {/each}
          </ol>
        </div>
        {#if d && d.state === "Waiting" && d.record}
          <div class="record">
            <p>Add this record in your domain provider's DNS settings. The cell checks it every half minute and goes on by itself.</p>
            <div class="rec">
              <Tag mono>{d.record.type}</Tag>
              <button class="addr" onclick={() => copy(d.record!.name)} aria-label="Copy the name {d.record.name}">{d.record.name}<Icon name={copied === d.record.name ? "check" : "copy"} size={12} stroke={2} /></button>
              <Icon name="arrow" size={13} stroke={2} />
              <button class="addr" onclick={() => copy(d.record!.value)} aria-label="Copy the value {d.record.value}">{d.record.value}<Icon name={copied === d.record.value ? "check" : "copy"} size={12} stroke={2} /></button>
            </div>
            {#if d.message}<p class="why">{d.message}.</p>{/if}
          </div>
        {:else if d?.state === "Issuing"}
          <p class="why">DNS points {asked} at the cell. Let's Encrypt is issuing its certificate{d.message ? `: ${d.message}` : ""}.</p>
        {:else if d?.message}
          <p class="why bad">{d.message}.</p>
        {:else if d?.state === "Live"}
          <p class="why">Links, sign-ins and the app's own settings use {asked}. Keep the DNS record set.</p>
        {/if}
      {/if}
      {#each app.formerDomains as f (f.name)}
        <div class="moved">
          <span class="name small"><Icon name="arrow" size={14} />{f.name}</span>
          <Tag tone={f.state === "Live" ? "ok" : f.record ? "neutral" : "warn"}>{f.state === "Live" ? `Sends people on to ${addr}` : f.state === "Issuing" ? "Getting a certificate" : f.record ? "Waiting for DNS" : "Not possible here"}</Tag>
          {#if admin && !pending}
            <button class="go" onclick={() => send({ formerDomains: former.filter((n) => n !== f.name) }, `stop answering on ${f.name} for ${title}, from the console`)}>Stop answering on {f.name}<Icon name="arrow" size={13} stroke={2.2} /></button>
          {/if}
          {#if f.state === "Waiting" && f.message}<p class="why">{f.message}. Links to it break until it does.</p>{/if}
        </div>
      {/each}
      <div class="cell-row">
        <span class="name"><Icon name="cell" size={16} />{cellHost}</span>
        <span class="muted">{asked ? "Keeps working as a fallback, also when the domain's DNS breaks." : "The cell's address for it."}</span>
      </div>

      {#if draft !== null}
        <form class="ask" onsubmit={use}>
          <label class="field">
            {asked ? "The new domain" : "A domain of your own"}
            <input bind:value={draft} placeholder="wiki.example.com" autocomplete="off" spellcheck="false" aria-invalid={!!wrong} />
          </label>
          <p class="hint">
            {#if wrong}<span class="bad">{wrong}</span>{:else}Next you set one DNS record; the console shows which. {asked ? `${asked} keeps sending people on to the new name.` : `${cellHost} keeps working.`}{/if}
          </p>
          <span class="act">
            <Button size="sm" type="submit" disabled={!name || !!wrong || busy}>{asked ? "Move to this domain" : "Use this domain"}</Button>
            <Button kind="plain" size="sm" onclick={() => (draft = null)}>Cancel</Button>
          </span>
        </form>
      {:else if admin && asked && !pending}
        <div class="stop">
          {#if sure}
            <span class="muted">{title} goes back to {cellHost}; {asked} sends people there until you stop it.</span>
            <Button kind="warn" size="sm" onclick={() => send({ domain: null, formerDomains: leaving(null) }, `stop using ${asked} for ${title}, from the console`)}>Yes, stop using {asked}</Button>
            <Button kind="plain" size="sm" onclick={() => (sure = false)}>Cancel</Button>
          {:else}
            <button class="go" onclick={() => (sure = true)}>Stop using {asked}<Icon name="arrow" size={13} stroke={2.2} /></button>
          {/if}
        </div>
      {/if}
    </div>
  </section>
{/if}

<style>
  .panel {
    display: grid;
    gap: 14px;
    padding: 16px 18px;
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .own {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px 14px;
  }
  .name {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-family: var(--font-mono);
    font-size: 15px;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .own .name {
    font-size: 18px;
    font-weight: 600;
    letter-spacing: -0.01em;
  }
  .own.live .name :global(svg) {
    color: var(--color-ok);
  }
  /* Three steps on one line: done ones filled, the current one outlined. */
  .steps {
    display: flex;
    gap: 4px;
    margin: 0 0 0 auto;
    padding: 0;
    list-style: none;
    font-size: 12px;
    color: var(--color-muted);
  }
  .steps li {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px 4px 8px;
    border-radius: var(--radius-chip);
    border: 1px dashed var(--color-line-strong);
  }
  .steps li::before {
    content: "";
    width: 8px;
    height: 8px;
    border-radius: 50%;
    border: 1.5px solid currentColor;
  }
  .steps li.done {
    border: 1px solid transparent;
    background: var(--color-tile);
    color: var(--color-ink);
  }
  .steps li.done::before {
    background: var(--color-ok);
    border-color: var(--color-ok);
  }
  .steps li.now {
    border: 1px solid var(--color-ink);
    color: var(--color-ink);
  }
  .record {
    display: grid;
    gap: 10px;
    padding: 14px 16px;
    border-radius: var(--radius-control);
    border: 1px solid var(--color-warn-edge);
    background: color-mix(in srgb, var(--color-warn-bg) 55%, transparent);
  }
  .record p {
    margin: 0;
    color: var(--color-text);
  }
  .rec {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    color: var(--color-muted);
  }
  .addr {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    max-width: 100%;
    min-height: 28px;
    padding: 0 10px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-chip);
    background: var(--color-surface);
    color: var(--color-ink);
    font-family: var(--font-mono);
    font-size: 13px;
    overflow-wrap: anywhere;
    cursor: copy;
  }
  .addr:hover {
    border-color: var(--color-line-strong);
  }
  .why {
    margin: 0;
    font-size: 13px;
    color: var(--color-muted);
  }
  .bad {
    color: var(--color-warn-text);
  }
  .moved {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 12px;
  }
  .moved .go {
    margin-left: auto;
    font-size: 13px;
  }
  .moved .why {
    flex-basis: 100%;
  }
  .name.small {
    font-size: 13.5px;
    color: var(--color-text);
  }
  .cell-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 14px;
    padding-top: 12px;
    border-top: 1px solid var(--color-hairline);
  }
  .panel > .cell-row:first-child {
    padding-top: 0;
    border-top: 0;
  }
  .muted {
    color: var(--color-muted);
    font-size: 13px;
  }
  .ask {
    display: grid;
    gap: 8px;
    max-width: 460px;
  }
  .ask input {
    font-family: var(--font-mono);
  }
  .hint {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .act,
  .stop {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 12px;
  }
  @media (max-width: 640px) {
    .steps {
      margin-left: 0;
    }
  }
</style>
