<script lang="ts">
  // Where the backups go (E-47) and what was backed up: the target and its
  // last check, how long copies stay (E-174), each app's last copy, and the
  // copies newest first. Admins
  // set an S3 bucket, a Storage Box or SFTP server, a WebDAV folder or an
  // SMB share; the cell checks a new target before it uses it.
  // Shows only what the API delivers.
  import { onMount } from "svelte";
  import { api, applied, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { checking, emptyForm, hetznerEndpoint, hetznerRegions, kindTitle, plainHttp, protocols, requestOf, shown, storageBoxHost } from "../lib/backup";
  import { lastBackup } from "../lib/home";
  import { follow } from "../lib/live";
  import { newest, STALE } from "../lib/newest";
  import { itemPath } from "../lib/route";
  import { ago, byDay, clock24, lastDays } from "../lib/time";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";

  type App = components["schemas"]["App"];
  type Backup = components["schemas"]["Backup"];
  type Target = components["schemas"]["BackupTarget"];
  type Settings = components["schemas"]["BackupSettings"];
  type Gap = components["schemas"]["BackupGap"];
  type MailBackup = components["schemas"]["MailBackup"];

  let { admin }: { admin: boolean } = $props();
  let polled = $state<Target | null>(null);
  // The answer to the admin's request, until a poll shows that check or a later one.
  let asked = $state<Target | null>(null);
  let apps = $state<App[] | null>(null);
  let backups = $state<Backup[]>([]);
  // The apps without a working backup, by the rule of the health warnings (E-263).
  let gaps = $state<Gap[] | null>(null);
  let failed = $state("");
  let failedCopies = $state("");

  // Two loaders, each with its own guard, so one never drops the other's answer.
  const guardTarget = newest();
  async function loadTarget() {
    try {
      const answer = await guardTarget(api.GET("/v0/backup-target"));
      if (answer === STALE) return;
      polled = must(answer);
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }
  const guardCopies = newest();
  async function loadCopies() {
    try {
      const answer = await guardCopies(
        (async () => {
          const [listed, gapped] = await Promise.all([api.GET("/v0/apps"), api.GET("/v0/backup-gaps")]);
          const list = must(listed);
          const b = await Promise.all(list.map((x) => api.GET("/v0/apps/{name}/backups", { params: { path: { name: x.name } } })));
          return { list, b: b.flatMap((r) => must(r)), gaps: must(gapped) };
        })(),
      );
      if (answer === STALE) return;
      apps = answer.list.sort((x, y) => (x.title || x.name).localeCompare(y.title || y.name));
      backups = answer.b.sort((x, y) => y.createdAt.localeCompare(x.createdAt));
      gaps = answer.gaps;
      failedCopies = "";
    } catch (e) {
      failedCopies = e instanceof Error ? e.message : String(e);
    }
  }

  // How long copies stay (E-174); only an admin changes it, here.
  let settings = $state<Settings | null>(null);
  let failedSettings = $state("");
  async function loadSettings() {
    try {
      settings = must(await api.GET("/v0/backup-settings"));
      failedSettings = "";
    } catch (e) {
      failedSettings = e instanceof Error ? e.message : String(e);
    }
  }
  let days = $state(30);
  let copies = $state(3);
  let editingDays = $state(false);
  let savingDays = $state(false);
  let daysError = $state("");
  function editDays() {
    if (!settings) return;
    days = settings.retentionDays;
    copies = settings.keepCopies;
    daysError = "";
    editingDays = true;
  }
  async function saveDays(e: SubmitEvent) {
    e.preventDefault();
    if (savingDays) return;
    savingDays = true;
    daysError = "";
    try {
      settings = must(await api.PUT("/v0/backup-settings", { body: { retentionDays: days, keepCopies: copies } }));
      editingDays = false;
    } catch (err) {
      daysError = err instanceof Error ? err.message : String(err);
    } finally {
      savingDays = false;
    }
  }

  // The own mail server's mailboxes (E-276), for admins: the nightly upload
  // and the copies an admin restores from. A cell without one has none (409).
  let mail = $state<MailBackup | null>(null);
  let failedMail = $state("");
  async function loadMail() {
    if (!admin) return;
    try {
      const r = await api.GET("/v0/mail/backup");
      if (r.response.status === 409) return;
      mail = must(r);
      failedMail = "";
    } catch (e) {
      failedMail = e instanceof Error ? e.message : String(e);
    }
  }
  let restoring = $state(false);
  let pick = $state("");
  let restoreWhy = $state("");
  let restoreBusy = $state(false);
  let restoreError = $state("");
  let restored = $state("");
  function openRestore() {
    pick = mail?.copies[0]?.name ?? "";
    restoreWhy = restoreError = "";
    restoring = true;
  }
  // Records the change and approves it: the confirmed form is the admin's decision.
  async function restore(e: SubmitEvent) {
    e.preventDefault();
    if (restoreBusy || !pick) return;
    restoreBusy = true;
    restoreError = "";
    try {
      const change = must(await api.POST("/v0/mail/restore", { body: { copy: pick, ...(restoreWhy.trim() ? { reason: restoreWhy.trim() } : {}) } }));
      must(await api.POST("/v0/changes/{name}/approve", { params: { path: { name: change.name } }, body: { revision: change.revision ?? "" } }));
      restored = change.name;
      restoring = false;
    } catch (err) {
      restoreError = err instanceof Error ? err.message : String(err);
    } finally {
      restoreBusy = false;
    }
  }
  const taken = (t: string) => new Date(t).toLocaleString(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
  let mailOk = $derived(!!mail?.at && !mail.error && Date.now() - Date.parse(mail.at) < 26 * 3600 * 1000);

  let target = $derived(shown(polled, asked));
  let busy = $derived(checking(target));
  const running = (b: Backup) => b.phase === "" || b.phase === "Pending" || b.phase === "Running";
  let copying = $derived(backups.some(running));
  onMount(() => {
    void loadTarget();
    void loadCopies();
    void loadSettings();
    void loadMail();
  });
  // Quick while a check or a backup runs, slow otherwise.
  $effect(() => {
    const t = setInterval(loadTarget, busy ? 2500 : 15000);
    return () => clearInterval(t);
  });
  $effect(() => {
    const t = setInterval(loadCopies, copying ? 5000 : 15000);
    return () => clearInterval(t);
  });
  // A backup or restore that changes reloads the copies at once.
  $effect(() => {
    let soon: ReturnType<typeof setTimeout> | undefined;
    const stop = follow(
      (signal) => api.GET("/v0/events", { parseAs: "stream", signal }),
      () => {
        clearTimeout(soon);
        soon = setTimeout(loadCopies, 300);
      },
      () => {},
    );
    return () => {
      clearTimeout(soon);
      stop();
    };
  });

  let form = $state(emptyForm());
  let editing = $state(false);
  let sending = $state(false);
  let formError = $state("");

  function close() {
    editing = false;
    form.secretKey = form.password = form.privateKey = "";
    formError = "";
  }

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    if (sending) return;
    sending = true;
    formError = "";
    try {
      asked = applied(await api.PUT("/v0/backup-target", { body: requestOf(form) }));
      close();
    } catch (err) {
      formError = err instanceof Error ? err.message : String(err);
    } finally {
      sending = false;
    }
  }

  const phases = { "": "Waiting to start", Pending: "Waiting to start", Running: "Running", Completed: "Done", Failed: "Failed" } as const;
  const tone = (b: Backup) => (b.phase === "Completed" ? "ok" : b.phase === "Failed" ? "warn" : "neutral");
  const at = (b: Backup) => b.completedAt ?? b.createdAt;
  let check = $derived(target?.check);
  // The cell's own hourly check of the target in use (E-262).
  let recheck = $derived(target?.configured && target.recheck?.target === target.where ? target.recheck : undefined);
  let failing = $derived(recheck?.state === "failed");
  let last = $derived(lastBackup(backups));
  let titles = $derived(new Map((apps ?? []).map((a) => [a.name, a.title || a.name])));
  let byName = $derived(new Map((apps ?? []).map((a) => [a.name, a])));
  const title = (name: string) => titles.get(name) ?? name;

  // Per app: the newest backup (it may still run) and the newest that ended.
  let perApp = $derived(
    (apps ?? []).map((a) => {
      const own = backups.filter((b) => b.app === a.name);
      return { app: a, count: own.length, now: own.find(running), ended: own.find((b) => !running(b)), days: lastDays(own, at, DAYS).map((d) => ({ day: d.day, mark: mark(d.items[0]) })) };
    }),
  );
  // One mark per day: what the newest backup of that day came to.
  const DAYS = 14;
  const marks = { ok: "backed up", warn: "failed", wait: "running", none: "no backup" } as const;
  const mark = (b: Backup | undefined): keyof typeof marks => (!b ? "none" : running(b) ? "wait" : b.phase === "Failed" ? "warn" : "ok");
  const count = (list: { mark: string }[], m: string) => list.filter((d) => d.mark === m).length;

  let lede = $derived.by(() => {
    if (!target) return "";
    const copy = last ? (last.ok ? `Last copy ${ago(last.at)}.` : `The last backup failed, ${ago(last.at)}.`) : apps ? "No copy yet." : "";
    const where = target.configured ? (target.where ? `Copies go to ${target.where}.` : "") : "Without a target nothing leaves the cell.";
    return [copy, where].filter(Boolean).join(" ");
  });
  const HISTORY = 60;

  const gapTag = { none: "No copy", failed: "Failed", late: "Late" } as const;
  const every = { hourly: "every hour", daily: "every day", weekly: "every week", none: "" } as const;
  function why(g: Gap): string {
    const copy = g.lastCopy ? `the newest copy is from ${ago(g.lastCopy)}` : "there is no copy yet";
    if (g.state === "failed") return `The last backup failed ${g.failedAt ? ago(g.failedAt) : ""}; ${copy}.`;
    if (g.state === "late") return `The newest copy is from ${g.lastCopy ? ago(g.lastCopy) : "long ago"}; the schedule wants one ${every[g.schedule]}.`;
    return g.schedule === "none" ? "No copy yet, and no schedule: backups start only by hand." : "No copy since the install.";
  }
</script>

<header class="page-head">
  <div>
    <h1>Backups</h1>
    {#if lede}<p>{lede}</p>{/if}
  </div>
  {#if admin && target}
    <Button kind="outline" size="lg" onclick={() => (editing = true)}>{target.configured ? "Move the backups" : "Set a target"}</Button>
  {/if}
</header>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}
{#if failedCopies}<p class="fail" role="alert">{failedCopies}</p>{/if}
{#if failedSettings}<p class="fail" role="alert">{failedSettings}</p>{/if}
{#if failedMail}<p class="fail" role="alert">{failedMail}</p>{/if}

{#if target}
  <section class="sec" aria-labelledby="h-target">
    <div class="sec-head">
      <h2 id="h-target">Where the copies go</h2>
      <span>One target for the files and databases of every app.</span>
    </div>
    <div class="target">
      <div class="where">
        <Tile icon="backups" tone={target.configured && !failing ? "ok" : "warn"} size={40} />
        <span class="wn">
          <strong>{target.configured ? kindTitle(target) : "No target yet"}</strong>
          <small>{target.configured ? target.where : "Backups have nowhere to go, so no app is backed up."}</small>
          {#each target.hostKeys ?? [] as k (k)}<small class="key">Trusts host key <code class="mono">{k}</code></small>{/each}
          {#if recheck}
            <small class="hourly" class:why={failing}>
              {failing ? `The hourly check failed ${ago(recheck.at)}${recheck.message ? `: ${recheck.message}` : ""}. The cell tries again within 10 minutes.` : `The hourly check passed ${ago(recheck.at)}: it wrote, read and deleted a test file.`}
            </small>
          {/if}
        </span>
        {#if !target.configured}<Tag tone="warn">not set</Tag>{:else if failing}<Tag tone="warn">check failed</Tag>{:else}<Tag tone="ok">in use</Tag>{/if}
      </div>

      <div class="check">
        <span class="cl">Last target asked for</span>
        {#if !check}
          <p>{target.configured ? "This target was set at the install; nobody checked another one here yet." : "Set one, and the cell checks it before it uses it."}</p>
        {:else}
          <div class="ch">
            {#if check.state === "passed"}
              <Tag tone="ok">{check.target === target.where ? "Passed, in use" : "Passed"}</Tag>
            {:else if check.state === "failed"}
              <Tag tone="warn">Failed, nothing changed</Tag>
            {:else}
              <Tag>Checking</Tag>
            {/if}
            <span class="tried mono">{check.target}</span>
          </div>
          {#if check.state === "checking"}
            <p>{check.message || "Writing a small test file and deleting it again. This takes a few seconds, at most two minutes."}</p>
          {:else if check.message}
            <p class:why={check.state === "failed"}>{check.message}</p>
          {/if}
          <small>Asked by {check.by}, {ago(check.at)}</small>
        {/if}
      </div>
    </div>
    {#if settings}
      <div class="keep">
        <Icon name="clock" size={16} />
        <span>Each copy stays <strong>{settings.retentionDays} days</strong>, and the <strong>{settings.keepCopies === 1 ? "newest copy" : `${settings.keepCopies} newest copies`}</strong> of each app however old. An app may keep more.</span>
        {#if admin}<Button kind="outline" size="sm" onclick={editDays}>Change</Button>{/if}
      </div>
    {/if}
    {#if !admin}
      <p class="note">Admins (cell-admins) set the target and how long copies stay. The cell checks a target before it uses it.</p>
    {/if}
  </section>
{/if}

{#if mail}
  <section class="sec" aria-labelledby="h-mail">
    <div class="sec-head">
      <h2 id="h-mail">Mailboxes</h2>
      <span>The cell's own mail server writes a copy each night; the cell uploads it an hour later.</span>
    </div>
    <div class="target mailbox">
      <div class="where">
        <Tile icon="mail" tone={mailOk ? "ok" : "warn"} size={40} />
        <span class="wn">
          <strong>{mail.at ? `Mail last backed up ${ago(mail.at)}` : "Mail not backed up yet"}</strong>
          {#if mail.error && mail.tried}
            <small class="why">The last upload failed {ago(mail.tried)}: {mail.error}</small>
          {:else if mail.copies.length}
            <small>{mail.copies.length === 1 ? "1 copy" : `${mail.copies.length} copies`} in the backup target, the oldest from {taken(mail.copies[mail.copies.length - 1]!.taken)}.</small>
          {:else}
            <small>The first copy goes up the night after the mail server started.</small>
          {/if}
          {#if restored}<small>Restore started: <a href={itemPath("/changes", restored)}>follow it in Changes</a>.</small>{/if}
        </span>
        {#if mail.copies.length}<Button kind="outline" size="sm" onclick={openRestore}>Restore a copy</Button>{/if}
      </div>
    </div>
  </section>
{/if}

{#if apps}
  {#if gaps}
    <section class="sec" aria-labelledby="h-gaps">
      <div class="sec-head">
        <h2 id="h-gaps">Without a working backup</h2>
        <span>{gaps.length}</span>
      </div>
      {#if gaps.length}
        <ul class="list">
          {#each gaps as g (g.app)}
            <li>
              <a class="app row" href={itemPath("/apps", g.app)}>
                <Logo app={byName.get(g.app) ?? { name: g.app }} title={title(g.app)} size={32} />
                <span class="an">
                  <strong>{title(g.app)}</strong>
                  <small>{why(g)}</small>
                  {#if g.message}<small class="msg">{g.message}</small>{/if}
                </span>
                {#if g.running}<Tag>Backing up now</Tag>{/if}
                <Tag tone="warn">{gapTag[g.state]}</Tag>
              </a>
            </li>
          {/each}
        </ul>
      {:else}
        <p class="covered"><Icon name="check" size={14} stroke={2.4} /> Every app with data has a copy within its schedule.</p>
      {/if}
    </section>
  {/if}

  <section class="sec" aria-labelledby="h-apps">
    <div class="sec-head">
      <h2 id="h-apps">By app</h2>
      <span>{apps.length}</span>
      {#if apps.length}<span class="end">One bar per day, the last {DAYS}, today on the right</span>{/if}
    </div>
    <ul class="list">
      {#each perApp as p (p.app.name)}
        <li>
          <a class="app row" href={itemPath("/apps", p.app.name)}>
            <Logo app={p.app} title={title(p.app.name)} size={32} />
            <span class="an">
              <strong>{title(p.app.name)}</strong>
              <small>{p.count === 0 ? "No copy yet" : `${p.count} ${p.count === 1 ? "backup" : "backups"}`}{#if p.app.restoreTest}{@const rt = p.app.restoreTest}<span class="rtest" class:failed={!rt.passed} title={rt.message}>{rt.passed ? `, restore tested ${ago(rt.at)}` : `, restore test failed ${ago(rt.at)}`}</span>{/if}</small>
            </span>
            <span class="days" role="img" aria-label="The last {DAYS} days: {count(p.days, 'ok')} backed up, {count(p.days, 'warn')} failed">
              {#each p.days as d (d.day)}<span class={d.mark} title="{d.day}: {marks[d.mark]}"></span>{/each}
            </span>
            {#if p.now}
              <Tag>{phases[p.now.phase]}</Tag>
            {/if}
            {#if p.ended}
              <Tag tone={tone(p.ended)}>{p.ended.phase === "Completed" ? "Backed up" : "Failed"}</Tag>
              <time class="mono" datetime={at(p.ended)}>{ago(at(p.ended))}</time>
            {:else if !p.now}
              <span class="never">never</span>
            {/if}
          </a>
        </li>
      {:else}
        <li class="empty">No app is installed yet, so there is nothing to back up.</li>
      {/each}
    </ul>
  </section>

  <section class="sec" aria-labelledby="h-history">
    <div class="sec-head">
      <h2 id="h-history">History</h2>
      <span>{backups.length > HISTORY ? `newest ${HISTORY} of ${backups.length}` : backups.length}</span>
    </div>
    {#if backups.length}
      <!-- A day folds to one line; one that needs a look opens by itself. -->
      <div class="list nights">
        {#each byDay(backups.slice(0, HISTORY), at) as g (g.key)}
          {@const bad = g.items.filter((b) => b.phase === "Failed").length}
          {@const live = g.items.filter(running).length}
          <details open={bad + live > 0}>
            <summary class="row">
              <span class="turn"><Icon name="right" size={13} stroke={2} /></span>
              <strong>{g.day}</strong>
              <span class="stack">
                {#each [...new Set(g.items.map((b) => b.app))].slice(0, 10) as name (name)}<Logo app={byName.get(name) ?? { name }} title={title(name)} size={22} />{/each}
              </span>
              <span class="sum">{g.items.length - bad - live} backed up</span>
              {#if live}<Tag>{live} running</Tag>{/if}
              {#if bad}<Tag tone="warn">{bad} failed</Tag>{:else if !live}<span class="fine" aria-hidden="true"><Icon name="check" size={13} stroke={2.4} /></span>{/if}
            </summary>
            <ul>
              {#each g.items as b (`${b.app}/${b.name}`)}
                <li class="hist">
                  <time class="mono" datetime={at(b)} title={ago(at(b))}>{clock24(at(b))}</time>
                  <Logo app={byName.get(b.app) ?? { name: b.app }} title={title(b.app)} size={24} />
                  <span class="ht">
                    <span>{title(b.app)}{#if b.reason}<small>, {b.reason}</small>{/if}</span>
                    {#if b.message && b.phase === "Failed"}<small class="msg">{b.message}</small>{/if}
                  </span>
                  <Tag tone={tone(b)}>{phases[b.phase]}</Tag>
                </li>
              {/each}
            </ul>
          </details>
        {/each}
      </div>
    {:else}
      <p class="empty plain">No backup ran yet.</p>
    {/if}
  </section>
{/if}

{#if !target && !apps && !failed && !failedCopies}
  <p class="empty plain">Reading the backups</p>
{/if}

{#if editing && target}
  <Drawer
    title={target.configured ? "Move the backups" : "Set a target"}
    subtitle="Where the copies go. The cell checks it first: only if that works does the target change."
    onclose={close}
  >
    <form onsubmit={submit}>
      <fieldset class="choice two">
        <legend>Kind</legend>
        {#each protocols as p (p.id)}
          <label class:on={form.protocol === p.id}>
            <input type="radio" bind:group={form.protocol} value={p.id} />
            <strong>{p.title}</strong><small>{p.hint}</small>
          </label>
        {/each}
      </fieldset>
      {#if form.protocol === "s3"}
        <fieldset class="choice pills">
          <legend>Provider</legend>
          <label class:on={form.provider === "hetzner"}><input type="radio" bind:group={form.provider} value="hetzner" />Hetzner Object Storage</label>
          <label class:on={form.provider === "other"}><input type="radio" bind:group={form.provider} value="other" />Another S3 service</label>
        </fieldset>
        {#if form.provider === "hetzner"}
          <fieldset class="choice pills">
            <legend>Location</legend>
            {#each hetznerRegions as r (r.id)}
              <label class:on={form.region === r.id}><input type="radio" bind:group={form.region} value={r.id} />{r.city} <small>{r.id}</small></label>
            {/each}
            <code class="endpoint mono">{hetznerEndpoint(form.region)}</code>
          </fieldset>
        {:else}
          <label class="field">Endpoint<input type="url" bind:value={form.endpoint} required placeholder="https://s3.example.com" autocomplete="off" spellcheck="false" /></label>
          <label class="field">Region, optional<input bind:value={form.otherRegion} placeholder="us-east-1" autocomplete="off" spellcheck="false" /></label>
        {/if}
        <label class="field">Bucket<input bind:value={form.bucket} required placeholder="cell-backups" autocomplete="off" spellcheck="false" /></label>
        <label class="field">Access key<input bind:value={form.accessKey} required autocomplete="off" spellcheck="false" /></label>
        <label class="field">Secret key<input type="password" bind:value={form.secretKey} required autocomplete="new-password" /></label>
      {:else if form.protocol === "sftp"}
        <fieldset class="choice pills">
          <legend>Server</legend>
          <label class:on={form.server === "storagebox"}><input type="radio" bind:group={form.server} value="storagebox" />Hetzner Storage Box</label>
          <label class:on={form.server === "other"}><input type="radio" bind:group={form.server} value="other" />Another SFTP server</label>
        </fieldset>
        {#if form.server === "storagebox"}
          <label class="field"
            >Storage Box user<input bind:value={form.user} required pattern={"u[0-9]+(-sub[0-9]+)?"} placeholder="u123456" autocomplete="off" spellcheck="false" />
            <code class="endpoint mono">sftp://{storageBoxHost(form.user.trim() || "u123456")}:{form.boxPort}</code>
          </label>
          <fieldset class="choice pills">
            <legend>Port</legend>
            <label class:on={form.boxPort === "22"}><input type="radio" bind:group={form.boxPort} value="22" />22, as delivered</label>
            <label class:on={form.boxPort === "23"}><input type="radio" bind:group={form.boxPort} value="23" />23, with SSH support on</label>
          </fieldset>
        {:else}
          <div class="pair">
            <label class="field">Host<input bind:value={form.host} required placeholder="backup.example.com" autocomplete="off" spellcheck="false" /></label>
            <label class="field">Port<input bind:value={form.port} placeholder="22" inputmode="numeric" pattern={"[0-9]{1,5}"} autocomplete="off" /></label>
          </div>
          <label class="field">User<input bind:value={form.user} required autocomplete="off" spellcheck="false" /></label>
        {/if}
        <fieldset class="choice pills">
          <legend>Sign in with</legend>
          <label class:on={form.auth === "password"}><input type="radio" bind:group={form.auth} value="password" />Password</label>
          <label class:on={form.auth === "key"}><input type="radio" bind:group={form.auth} value="key" />SSH key</label>
        </fieldset>
        {#if form.auth === "password"}
          <label class="field">Password<input type="password" bind:value={form.password} required autocomplete="new-password" /></label>
        {:else}
          <label class="field"
            >Private key, without a passphrase<textarea bind:value={form.privateKey} required rows="5" placeholder="-----BEGIN OPENSSH PRIVATE KEY-----" autocomplete="off" spellcheck="false"></textarea>
            <small
              >Its public key must be on the server first{form.server === "storagebox"
                ? `, in the Storage Box's authorized keys in ${form.boxPort === "22" ? "RFC4716" : "OpenSSH"} format; install-ssh-key writes both`
                : ""}.</small
            >
          </label>
        {/if}
        <p class="note">At the check the cell reads the server's host key and from then on trusts only that one. Compare its fingerprint with the one your provider shows.</p>
      {:else if form.protocol === "webdav"}
        <label class="field">URL<input type="url" bind:value={form.url} required placeholder="https://cloud.example.com/remote.php/dav/files/backup/" autocomplete="off" spellcheck="false" /></label>
        <fieldset class="choice pills">
          <legend>Server</legend>
          <label class:on={form.vendor === "nextcloud"}><input type="radio" bind:group={form.vendor} value="nextcloud" />Nextcloud</label>
          <label class:on={form.vendor === "owncloud"}><input type="radio" bind:group={form.vendor} value="owncloud" />ownCloud</label>
          <label class:on={form.vendor === "other"}><input type="radio" bind:group={form.vendor} value="other" />Another</label>
        </fieldset>
        <label class="field">User<input bind:value={form.user} required autocomplete="off" spellcheck="false" /></label>
        <label class="field">Password<input type="password" bind:value={form.password} required autocomplete="new-password" /></label>
      {:else}
        <div class="pair">
          <label class="field">Address<input bind:value={form.host} required placeholder="192.168.1.20" autocomplete="off" spellcheck="false" /></label>
          <label class="field">Port<input bind:value={form.port} placeholder="445" inputmode="numeric" pattern={"[0-9]{1,5}"} autocomplete="off" /></label>
        </div>
        <label class="field">Share<input bind:value={form.share} required placeholder="backups" autocomplete="off" spellcheck="false" /></label>
        <label class="field">User<input bind:value={form.user} required autocomplete="off" spellcheck="false" /></label>
        <label class="field">Password<input type="password" bind:value={form.password} required autocomplete="new-password" /></label>
        <label class="field">Domain, optional<input bind:value={form.domain} placeholder="WORKGROUP" autocomplete="off" spellcheck="false" /></label>
        <p class="note">SMB is not safe over the internet, so the cell reaches a share only at an IP address of its private network.</p>
      {/if}
      {#if plainHttp(form)}
        <label class="tick"><input type="checkbox" bind:checked={form.privateNetwork} />Plain http on a private network, on purpose <small>only to a private IP address</small></label>
      {/if}
      <label class="field">{form.protocol === "s3" ? "Folder in the bucket" : form.protocol === "smb" ? "Folder in the share" : "Folder"}, optional<input bind:value={form.prefix} placeholder={target.prefix || "the cell's domain"} autocomplete="off" spellcheck="false" /></label>
      {#if target.configured}
        <p class="note">Backups made so far stay in the old target, and the cell restores only from the new one. Once the check passed, the next backups go to the new target.</p>
      {/if}
      {#if formError}<p class="fail" role="alert">{formError}</p>{/if}
      <div><Button type="submit" size="lg" disabled={sending || busy}>{busy ? "Checking..." : "Check and use"}</Button></div>
    </form>
  </Drawer>
{/if}

{#if restoring && mail}
  <Drawer title="Restore the mailboxes" subtitle="Every mailbox goes back to the copy you pick; mail that arrived after it is lost." onclose={() => (restoring = false)}>
    <form onsubmit={restore}>
      <fieldset class="choice two">
        <legend>Copy</legend>
        {#each mail.copies as k (k.name)}
          <label class:on={pick === k.name}>
            <input type="radio" bind:group={pick} value={k.name} />
            <strong>{taken(k.taken)}</strong><small>{ago(k.taken)}</small>
          </label>
        {/each}
      </fieldset>
      <label class="field">Why, optional<input bind:value={restoreWhy} maxlength="200" autocomplete="off" /></label>
      <p class="note">
        The mail server stops for a few minutes; other servers hold mail for it meanwhile. Mail passwords made after the copy stop working, and those removed since, or of people locked or removed
        since, are revoked again. Until the server runs on the copy, the cell keeps the mailboxes as they are now and goes back to them if it does not start.
      </p>
      {#if restoreError}<p class="fail" role="alert">{restoreError}</p>{/if}
      <div><Button type="submit" size="lg" kind="warn" disabled={restoreBusy || !pick}>{restoreBusy ? "Starting..." : "Restore this copy"}</Button></div>
    </form>
  </Drawer>
{/if}

{#if editingDays}
  <Drawer title="How long copies stay" subtitle="For every app that keeps none of its own. Older copies are deleted for good: an app's files with its next backups, its database within 30 minutes." onclose={() => (editingDays = false)}>
    <form onsubmit={saveDays}>
      <label class="field">Days<input type="number" min="7" max="365" step="1" required bind:value={days} /><small>7 to 365. Database copies from before a restore stay.</small></label>
      <label class="field">Newest copies kept however old<input type="number" min="1" max="100" step="1" required bind:value={copies} /><small>1 to 100. An app backed up weekly, or whose backups fail, still has these.</small></label>
      {#if daysError}<p class="fail" role="alert">{daysError}</p>{/if}
      <div><Button type="submit" size="lg" disabled={savingDays}>Save</Button></div>
    </form>
  </Drawer>
{/if}

<style>
  .rtest.failed {
    color: var(--color-warn-text);
    font-weight: 600;
  }
  .keep {
    display: flex;
    align-items: center;
    gap: 12px;
    margin-top: 12px;
    padding: 12px 24px;
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    font-size: 13px;
    color: var(--color-text);
  }
  .keep span {
    flex: 1;
  }
  .keep strong {
    font-weight: 500;
  }
  .target {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(0, 1.2fr);
    border-radius: var(--radius-panel);
    border: 1px solid var(--color-line);
    background: var(--color-surface);
    overflow: hidden;
  }
  .target.mailbox {
    grid-template-columns: minmax(0, 1fr);
  }
  .where {
    display: flex;
    align-items: center;
    gap: 14px;
    padding: 22px 24px;
    background: var(--color-surface-2);
  }
  .wn {
    flex: 1;
    min-width: 0;
  }
  .wn strong,
  .wn small {
    display: block;
  }
  .wn strong {
    font-size: 16px;
    font-weight: 500;
  }
  .wn small {
    margin-top: 2px;
    font-size: 13px;
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .wn small.hourly {
    margin-top: 6px;
    color: var(--color-muted);
  }
  .wn small.why {
    width: fit-content;
    padding: 6px 10px;
    border-radius: var(--radius-control);
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
  .check {
    display: grid;
    align-content: start;
    gap: 8px;
    padding: 22px 24px;
    border-left: 1px solid var(--color-hairline);
  }
  .cl {
    font-size: 13px;
    font-weight: 500;
    color: var(--color-text);
  }
  .ch {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 12px;
  }
  .tried {
    font-size: 12.5px;
    overflow-wrap: anywhere;
  }
  .check p {
    margin: 0;
    color: var(--color-text);
  }
  .check p.why {
    padding: 8px 12px;
    border-radius: var(--radius-control);
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
    overflow-wrap: anywhere;
  }
  .check small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .note {
    margin: 12px 0 0;
    color: var(--color-text);
    font-size: 13px;
  }
  .app {
    display: flex;
    align-items: center;
    gap: 14px;
    padding: 14px 22px;
  }
  .an {
    flex: 1;
    min-width: 0;
  }
  .an strong,
  .an small {
    display: block;
  }
  .an strong {
    font-weight: 500;
  }
  .an small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .an .msg {
    margin-top: 4px;
    color: var(--color-warn-text);
    overflow-wrap: anywhere;
  }
  .covered {
    display: flex;
    align-items: center;
    gap: 8px;
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .covered :global(svg) {
    color: var(--color-ok);
  }
  .app time,
  .never {
    flex: none;
    min-width: 88px;
    text-align: right;
    font-size: 12px;
    color: var(--color-muted);
  }
  /* The days as a strip: green backed up, sonne failed, an outline still
     running, the track where there was none. */
  .days {
    flex: none;
    display: flex;
    gap: 4px;
    margin-right: 10px;
  }
  .days span {
    width: 9px;
    height: 24px;
    border-radius: 3px;
    background: var(--color-track);
  }
  .days .ok {
    background: var(--color-ok-dot);
  }
  .days .warn {
    background: var(--color-warn);
  }
  .days .wait {
    background: none;
    box-shadow: inset 0 0 0 1.5px var(--color-line-strong);
  }
  .nights details + details {
    border-top: 1px solid var(--color-hairline);
  }
  summary {
    display: flex;
    align-items: center;
    gap: 12px;
    min-height: 52px;
    padding: 10px 22px;
    cursor: pointer;
    list-style: none;
  }
  summary::-webkit-details-marker {
    display: none;
  }
  summary strong {
    width: 104px;
    font-weight: 500;
  }
  .turn {
    display: flex;
    color: var(--color-muted);
    transition: transform 0.16s ease;
  }
  details[open] .turn {
    transform: rotate(90deg);
  }
  .stack {
    display: flex;
    gap: 5px;
  }
  .sum {
    flex: 1;
    font-size: 13px;
    color: var(--color-text);
  }
  .fine {
    display: flex;
    color: var(--color-ok);
  }
  details ul {
    margin: 0;
    padding: 0 0 8px;
    list-style: none;
  }
  .hist {
    display: flex;
    align-items: center;
    gap: 12px;
    min-height: 40px;
    padding: 6px 22px 6px 47px;
    font-size: 13px;
  }
  .hist time {
    flex: none;
    width: 104px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .ht {
    flex: 1;
    min-width: 0;
  }
  .ht small {
    color: var(--color-muted);
  }
  .ht .msg {
    display: block;
    color: var(--color-warn-text);
    overflow-wrap: anywhere;
  }
  .empty.plain {
    padding: 0;
    margin-top: 24px;
  }
  form {
    display: grid;
    gap: 16px;
  }
  fieldset {
    margin: 0;
    padding: 0;
    border: 0;
  }
  legend {
    margin-bottom: 8px;
    font-size: 13px;
    color: var(--color-text);
  }
  .choice label {
    position: relative;
    cursor: pointer;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    box-shadow: 0 0 0 1px var(--color-line);
  }
  .choice label.on {
    box-shadow: 0 0 0 2px var(--color-ink);
  }
  .choice input {
    position: absolute;
    opacity: 0;
    pointer-events: none;
  }
  .choice label:has(input:focus-visible) {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .two {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 10px;
  }
  .two legend {
    grid-column: 1 / -1;
  }
  .two label {
    display: grid;
    gap: 2px;
    padding: 14px 16px;
  }
  .two strong {
    font-weight: 500;
  }
  .two small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .pills {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }
  .pills legend {
    width: 100%;
  }
  .pills label {
    display: inline-flex;
    align-items: baseline;
    gap: 6px;
    padding: 6px 12px;
    border-radius: var(--radius-control);
  }
  .pills small {
    color: var(--color-muted);
  }
  .key {
    margin-top: 6px;
    font-size: 12px;
  }
  .key code {
    color: var(--color-muted);
    overflow-wrap: anywhere;
  }
  .pair {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 96px;
    gap: 10px;
  }
  .field small {
    font-size: 12px;
    color: var(--color-muted);
  }
  .endpoint {
    flex-basis: 100%;
    margin-top: 4px;
    font-size: 12px;
    color: var(--color-muted);
    overflow-wrap: anywhere;
  }
  .tick {
    display: flex;
    align-items: baseline;
    gap: 8px;
    font-size: 13px;
  }
  .tick small {
    color: var(--color-muted);
  }
  form .note {
    margin: 0;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  form .fail {
    margin: 0;
  }
  @media (max-width: 860px) {
    .target,
    .two {
      grid-template-columns: minmax(0, 1fr);
    }
    .check {
      border-left: 0;
      border-top: 1px solid var(--color-hairline);
    }
    .app,
    .hist {
      flex-wrap: wrap;
      padding: 12px 16px;
    }
    .hist time {
      width: auto;
    }
    /* A night on a phone: the day and the count; the logos wait inside. */
    summary {
      padding: 10px 16px;
    }
    summary strong {
      width: auto;
      flex: 1;
      white-space: nowrap;
    }
    .stack {
      display: none;
    }
    .sum {
      white-space: nowrap;
    }
  }
  @media (max-width: 720px) {
    /* By app: logo, name and chips on top, the strip of days full width below. */
    .an {
      flex: 1 1 120px;
    }
    .days {
      order: 9;
      flex: 1 1 100%;
      margin: 2px 0 0;
    }
    .days span {
      flex: 1 1 0;
      min-width: 0;
      width: auto;
    }
    .app time,
    .never {
      min-width: 0;
    }
  }
</style>
