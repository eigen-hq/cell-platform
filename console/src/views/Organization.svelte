<script lang="ts">
  // The security overview, people, groups and agent accounts, the system
  // mail and the model provider. Apps are attached to groups; everyone in a group gets them.
  // A department holds teams, and a team also gets its department's apps.
  // One group opens under /organization/<group> to change its members and
  // its kind; every other form opens in a drawer. An auditor reads people,
  // groups and the security overview without any control to change them.
  import { api, applied, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { authMode } from "../lib/phase";
  import { itemPath } from "../lib/route";
  import { plural } from "../lib/text";
  import { newest, STALE, turns } from "../lib/newest";
  import { replaced } from "../lib/draft";
  import { bytes, obj } from "../lib/change";
  import { mailStates } from "../lib/mailhealth";
  import Avatar from "../lib/ui/Avatar.svelte";
  import Button from "../lib/ui/Button.svelte";
  import Drawer from "../lib/ui/Drawer.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import { agentIcon } from "../lib/ui/icons";
  import Logo from "../lib/ui/Logo.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import Tile from "../lib/ui/Tile.svelte";
  import { resultRow } from "../lib/row";
  import { prefill } from "../lib/prices";
  import Segmented from "../lib/ui/Segmented.svelte";
  import ModelRoom from "../lib/ui/ModelRoom.svelte";
  import GroupDrawer, { KINDS, kindHint } from "./GroupDrawer.svelte";

  type User = components["schemas"]["User"];
  type Group = components["schemas"]["Group"];
  type App = components["schemas"]["App"];
  type Mail = components["schemas"]["Mail"];
  type Models = components["schemas"]["Models"];
  type CellModel = components["schemas"]["CellModel"];
  type Room = components["schemas"]["ModelRoom"];
  type ModelKey = components["schemas"]["ModelKey"];
  type ModelKeyMade = components["schemas"]["ModelKeyMade"];
  type Usage = components["schemas"]["ModelsUsage"]["accounts"];
  type Budget = components["schemas"]["ModelsBudgetView"];
  type Security = components["schemas"]["Security"];
  type LoginPolicy = components["schemas"]["LoginPolicy"];
  type Mailboxes = components["schemas"]["Mailboxes"];

  const ADMINS = "cell-admins";
  const AGENTS = "cell-agents";

  let { open, admin, onnavigate }: { open?: string; admin: boolean; onnavigate: (href: string) => void } = $props();
  let users = $state<User[] | null>(null);
  let groups = $state<Group[]>([]);
  let apps = $state<App[]>([]);
  let failed = $state("");
  let mail = $state<Mail | null>(null);
  let models = $state<Models | null>(null);

  // A poll that started before a save may answer after the reload: drop it.
  const guard = newest();
  async function load() {
    try {
      const answer = await guard(Promise.all([api.GET("/v0/users"), api.GET("/v0/groups"), api.GET("/v0/apps")]));
      if (answer === STALE) return;
      const [u, g, a] = answer;
      users = must(u);
      groups = must(g).sort((x, y) => x.name.localeCompare(y.name));
      apps = must(a);
      failed = "";
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
    loadSecurity();
    if (admin && mail?.ownServer) loadBoxes();
  }

  // Admins, people without a second factor and unused accounts, and the
  // sign-in rules; a failure stays in its own panel.
  let security = $state<Security | null>(null);
  let policy = $state<LoginPolicy | null>(null);
  let securityFailed = $state("");
  const securityGuard = newest();
  async function loadSecurity() {
    try {
      const answer = await securityGuard(Promise.all([api.GET("/v0/security"), api.GET("/v0/login-policy")]));
      if (answer === STALE) return;
      security = must(answer[0]);
      policy = must(answer[1]);
      securityFailed = "";
    } catch (e) {
      securityFailed = e instanceof Error ? e.message : String(e);
    }
  }

  // Mail settings are for admins only; a failure stays in their panel.
  let mailFailed = $state("");
  async function loadMail() {
    try {
      mail = must(await api.GET("/v0/mail"));
      mailFailed = "";
      if (mail.ownServer) loadBoxes();
    } catch (e) {
      mailFailed = e instanceof Error ? e.message : String(e);
    }
  }
  // Whose mail passwords wait to be revoked (E-215), apart from the mail
  // settings. One read at a time, so a slow one still lands; a refresh asked
  // for meanwhile runs right after it.
  let waiting = $state<string[]>([]);
  let waitingFailed = $state("");
  let reading = false;
  let readAgain = false;
  async function loadWaiting() {
    if (reading) {
      readAgain = true;
      return;
    }
    reading = true;
    try {
      waiting = must(await api.GET("/v0/mail/revoking")).revoking;
      waitingFailed = "";
    } catch (e) {
      waitingFailed = msg(e);
    } finally {
      reading = false;
      if (readAgain) {
        readAgain = false;
        loadWaiting();
      }
    }
  }
  // A lock, reset or removal whose mail passwords wait for a mail server that is gone.
  const mailLater = (waits?: boolean) => (waits ? " Their mail passwords are not revoked yet: no mail server runs, and the platform revokes them once one answers." : "");
  let modelsFailed = $state("");
  // A provider's own name of a model the gateway names <provider>/<model>: prices go by it.
  const bare = (m: string) => (m.includes("/") ? m.slice(m.indexOf("/") + 1) : m);
  async function loadModels() {
    try {
      models = must(await api.GET("/v0/models"));
      modelsFailed = "";
    } catch (e) {
      modelsFailed = e instanceof Error ? e.message : String(e);
    }
  }
  // The models the cell runs (E-230), each with the apps and agents that ask for it.
  let cellModels = $state<CellModel[] | null>(null);
  let cellModelsFailed = $state("");
  const cellModelsGuard = newest();
  // What memory each machine has for their copies (E-281).
  let room = $state<Room | null>(null);
  async function loadCellModels() {
    try {
      const answer = await cellModelsGuard(Promise.all([api.GET("/v0/models/cell"), api.GET("/v0/models/room")]));
      if (answer === STALE) return;
      cellModels = must(answer[0]);
      room = must(answer[1]);
      cellModelsFailed = "";
    } catch (e) {
      cellModelsFailed = e instanceof Error ? e.message : String(e);
    }
  }
  // Keys from outside to the cell's models (E-231): the cell keeps only
  // their hashes, so a new key shows once.
  let modelKeys = $state<ModelKey[] | null>(null);
  let modelKeysFailed = $state("");
  async function loadModelKeys() {
    try {
      modelKeys = must(await api.GET("/v0/models/keys"));
      modelKeysFailed = "";
    } catch (e) {
      modelKeysFailed = e instanceof Error ? e.message : String(e);
    }
  }
  let keyName = $state<string | null>(null);
  let keyMade = $state<ModelKeyMade | null>(null);
  let keyNote = $state<{ text: string; bad?: boolean } | null>(null);
  let keyBusy = $state(false);
  let confirmKey = $state("");
  async function addModelKey(e: SubmitEvent) {
    e.preventDefault();
    if (keyName === null || keyBusy) return;
    keyBusy = true;
    keyNote = null;
    try {
      keyMade = must(await api.POST("/v0/models/keys", { body: { name: keyName.trim() } }));
      keyName = null;
      loadModelKeys();
    } catch (err) {
      keyNote = { text: msg(err), bad: true };
    } finally {
      keyBusy = false;
    }
  }
  async function removeModelKey(name: string) {
    if (keyBusy) return;
    keyBusy = true;
    try {
      must(await api.DELETE("/v0/models/keys/{name}", { params: { path: { name } } }));
      confirmKey = "";
      if (keyMade?.name === name) keyMade = null;
      keyNote = { text: `Removed the key for ${name}; the gateway refuses it within a minute.` };
      loadModelKeys();
    } catch (err) {
      keyNote = { text: msg(err), bad: true };
    } finally {
      keyBusy = false;
    }
  }
  const usedBy = (m: CellModel) => [...m.apps.map((a) => `app ${a}`), ...m.agents.map((a) => `${a} agent`)];
  // Tokens per agent and app since the gateway last started.
  let usage = $state<Usage | null>(null);
  let usageFailed = $state("");
  const usageGuard = newest();
  async function loadUsage() {
    try {
      const answer = await usageGuard(api.GET("/v0/models/usage"));
      if (answer === STALE) return;
      usage = must(answer).accounts;
      usageFailed = "";
    } catch (e) {
      usageFailed = e instanceof Error ? e.message : String(e);
    }
  }
  const accountName = (a: string) => (a.startsWith("cell-agent-") ? `${a.slice("cell-agent-".length)} agent` : a.startsWith("client-") ? `${a.slice("client-".length)} key` : a.replace(/^app-/, ""));
  const tokens = (n: number) => n.toLocaleString("en");
  let usageMax = $derived(Math.max(1, ...(usage ?? []).map((a) => a.inputTokens + a.outputTokens)));

  // What the agents may spend on models per month (E-169), and what they
  // spent this month at the prices set now.
  let budget = $state<Budget | null>(null);
  let budgetFailed = $state("");
  const budgetGuard = newest();
  async function loadBudget() {
    try {
      const answer = await budgetGuard(api.GET("/v0/models/budget"));
      if (answer === STALE) return;
      budget = must(answer);
      budgetFailed = "";
    } catch (e) {
      budgetFailed = e instanceof Error ? e.message : String(e);
    }
  }
  const money = (n: number) => n.toLocaleString("en", { style: "currency", currency: budget?.currency || "USD" });
  let bounded = $derived(!!budget && (budget.monthly > 0 || Object.keys(budget.agents).length > 0 || Object.keys(budget.keys).length > 0 || Object.keys(budget.apps).length > 0 || Object.keys(budget.departments).length > 0));
  let allReached = $derived(!!budget?.spent.reached);
  // At 80 percent the admins get a mail (E-176); the screen says it too.
  let allNearly = $derived(!!budget?.spent.nearly && !allReached);
  // Each agent with a budget of its own or spend this month, against its
  // own budget, else the one of all, else the most any agent spent.
  let spendRows = $derived.by(() => {
    if (!budget) return [];
    const b = budget;
    const names = [...new Set([...Object.keys(b.agents), ...Object.keys(b.spent.agents)])].sort();
    const most = Math.max(0.01, ...Object.values(b.spent.agents));
    return names.map((name) => {
      const spent = b.spent.agents[name] ?? 0;
      const cap = b.agents[name] ?? 0;
      return { name, spent, cap, share: Math.min(1, spent / (cap || b.monthly || most)), reached: b.spent.agentsReached.includes(name), nearly: b.spent.agentsNearly.includes(name) && !b.spent.agentsReached.includes(name) };
    });
  });
  // Each key from outside (E-232) or app (E-283) with a budget or spend
  // this month, as the gateway metered it.
  const meteredRows = (caps: Record<string, number>, spentBy: Record<string, number>, reached: string[], near: string[]) => {
    const names = [...new Set([...Object.keys(caps), ...Object.keys(spentBy)])].sort();
    const most = Math.max(0.01, ...Object.values(spentBy));
    return names.map((name) => {
      const spent = spentBy[name] ?? 0;
      const cap = caps[name] ?? 0;
      return { name, spent, cap, share: Math.min(1, spent / (cap || most)), reached: reached.includes(name), nearly: near.includes(name) && !reached.includes(name) };
    });
  };
  let keyRows = $derived(budget ? meteredRows(budget.keys, budget.spent.keys, budget.spent.keysReached, budget.spent.keysNearly) : []);
  let appRows = $derived(budget ? meteredRows(budget.apps, budget.spent.apps, budget.spent.appsReached, budget.spent.appsNearly) : []);
  // What agents spent on each department's tasks (E-284).
  let departmentRows = $derived(budget ? meteredRows(budget.departments, budget.spent.departments, budget.spent.departmentsReached, budget.spent.departmentsNearly) : []);
  let price = $derived(budget && models?.model ? budget.prices[bare(models.model)] : undefined);

  $effect(() => {
    load();
    loadSSO();
    if (admin) {
      loadMail();
      loadChannels();
      loadWaiting();
      loadModels();
      loadCellModels();
      loadModelKeys();
      loadUsage();
      loadBudget();
    }
    const t = setInterval(() => {
      load();
      if (admin) {
        loadWaiting();
        loadUsage();
        loadBudget();
        // The open model shows when it runs.
        loadModels();
        loadCellModels();
      }
    }, 15000);
    return () => clearInterval(t);
  });

  // The person form and the group form, each with its own outcome.
  let adding = $state(false);
  let person = $state({ username: "", name: "", email: "", password: "", machine: false, groups: [] as string[] });
  let personNote = $state<{ text: string; bad?: boolean } | null>(null);
  let newGroup = $state({ name: "", kind: "group" as Group["kind"], parent: "" });
  let creatingGroup = $state(false);
  let groupNote = $state<{ text: string; bad?: boolean } | null>(null);
  // A credential on screen: an app password or an invite link, shown once.
  let token = $state<{ title: string; text: string; value: string } | null>(null);
  let tokenError = $state("");
  // The person the note, credential or error above is about: it shows in
  // that person's row, where the button was, so nothing moves under the
  // pointer. null shows it above the list (resultRow).
  let about = $state<string | null>(null);

  const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

  async function addPerson(e: SubmitEvent) {
    e.preventDefault();
    if (minting) return;
    minting = true;
    personNote = null;
    try {
      const machine = person.machine;
      const body = { username: person.username.trim(), name: person.name.trim(), email: machine ? undefined : person.email.trim() || undefined, password: machine ? undefined : person.password || undefined, machine, groups: person.groups };
      const u = must(await api.POST("/v0/users", { body }));
      person = { username: "", name: "", email: "", password: "", machine: false, groups: [] };
      adding = false;
      // A machine account gets its app password; a person without a first
      // password sets one through an invite.
      if (machine) {
        minting = false;
        await appPassword(u);
      } else if (body.password) {
        about = null;
        personNote = { text: `${u.name || u.username} can sign in now.` };
      }
      else await issueInvite(u);
      await load();
    } catch (err) {
      about = null;
      personNote = { text: msg(err), bad: true };
    } finally {
      minting = false;
    }
  }

  async function addGroup(e: SubmitEvent) {
    e.preventDefault();
    groupNote = null;
    const { name, kind, parent } = newGroup;
    try {
      must(await api.POST("/v0/groups", { body: { name: name.trim(), kind, parent: kind === "team" ? parent : undefined } }));
      groupNote = { text: `${KINDS.find(([k]) => k === kind)?.[1]} ${name.trim()} is there. Open it to add people.` };
      newGroup = { name: "", kind: "group", parent: "" };
      creatingGroup = false;
      await load();
    } catch (err) {
      groupNote = { text: msg(err), bad: true };
    }
  }

  // One credential at a time (app password, invite, a new person's invite):
  // each request makes one, and only the one on screen can be copied. Every
  // button that asks for one is off while another is on its way.
  let minting = $state(false);
  async function appPassword(u: User) {
    if (minting) return;
    minting = true;
    token = null;
    tokenError = "";
    personNote = null;
    about = u.username;
    try {
      token = { title: `App password for ${u.username}`, text: "shown only now. A script signs in to the API with it as that account.", value: must(await api.POST("/v0/users/{name}/tokens", { params: { path: { name: u.username } } })).token };
    } catch (err) {
      tokenError = `${u.username}: ${msg(err)}`;
    } finally {
      minting = false;
    }
  }

  async function invite(u: User) {
    if (minting) return;
    minting = true;
    try {
      await issueInvite(u);
    } finally {
      minting = false;
    }
  }
  // An invite says in front of its note what came before it, if anything.
  async function issueInvite(u: User, before = "") {
    token = null;
    tokenError = "";
    personNote = null;
    about = u.username;
    try {
      const inv = must(await api.POST("/v0/users/{name}/invite", { params: { path: { name: u.username } } }));
      if (inv.mailed) personNote = { text: `${before}Invite mailed to ${u.email}. The link works until ${new Date(inv.expires ?? "").toLocaleDateString()}.` };
      else if (inv.password) {
        if (before) personNote = { text: `${before}The one-time password below is the way back in.` };
        token = { title: `One-time password for ${u.name || u.username}`, text: `hand it over yourself, with the address ${inv.link}. The first sign-in replaces it; until then it signs in as that person, so give it only to them.`, value: inv.password };
      } else throw new Error("the invite came back without a password");
    } catch (err) {
      if (before) personNote = { text: `${before}Send an invite: it is the way back in.`, bad: true };
      tokenError = `${u.username}: ${msg(err)}`;
    }
  }

  // A person's name and address change in a drawer; only what changed is
  // sent, so two admins editing one person keep each other's fields.
  let editing = $state<User | null>(null);
  let edit = $state({ name: "", email: "" });
  let editError = $state("");
  // A save waits in line with the credentials (minting), so its answer
  // cannot clear one shown after it. A save answered after its drawer was
  // closed or another person's opened reports in the list instead of
  // touching the open drawer.
  const editTurns = turns();
  let editTurn = 0;
  function editPerson(u: User) {
    editTurn = editTurns.open();
    editing = u;
    edit = { name: u.name, email: u.email ?? "" };
    editError = "";
    confirming = null;
  }
  function closeEdit() {
    editTurns.close();
    editing = null;
  }
  async function savePerson(e: SubmitEvent) {
    e.preventDefault();
    const u = editing;
    const turn = editTurn;
    if (!u || minting) return;
    const body: { name?: string; email?: string } = {};
    if (edit.name.trim() !== u.name) body.name = edit.name.trim();
    if (edit.email.trim() !== (u.email ?? "")) body.email = edit.email.trim();
    if (body.name === undefined && body.email === undefined) {
      closeEdit();
      return;
    }
    minting = true;
    editError = "";
    token = null;
    tokenError = "";
    personNote = null;
    about = u.username;
    try {
      const saved = must(await api.PATCH("/v0/users/{name}", { params: { path: { name: u.username } }, body }));
      if (editTurns.current(turn)) closeEdit();
      personNote = { text: `${saved.name || saved.username} is saved.` };
      await load();
    } catch (err) {
      if (editTurns.current(turn)) editError = msg(err);
      else personNote = { text: `${u.username} is not saved: ${msg(err)}`, bad: true };
    } finally {
      minting = false;
    }
  }

  // Account help from the Edit drawer. The drawer closes and the outcome
  // shows in the person's row. Lock and second-factor reset ask once more.
  type Help = "lock" | "unlock" | "sessions" | "factor";
  let confirming = $state<Help | null>(null);
  async function help(u: User, what: Help) {
    if (minting) return;
    closeEdit();
    minting = true;
    token = null;
    tokenError = "";
    personNote = null;
    about = u.username;
    const who = u.name || u.username;
    const path = { params: { path: { name: u.username } } };
    try {
      if (what === "lock") {
        const locked = must(await api.POST("/v0/users/{name}/lock", path));
        personNote = { text: `${who} is locked: no sign-in, and their sessions, app passwords and open invite ended.${mailLater(locked.mailRevoking)}` };
      } else if (what === "unlock") {
        must(await api.POST("/v0/users/{name}/unlock", path));
        personNote = { text: `${who} ${u.deleteAt ? "is restored and can" : "can"} sign in again. Their old app passwords stay revoked.` };
      } else if (what === "sessions") {
        must(await api.DELETE("/v0/users/{name}/sessions", path));
        personNote = { text: `${who} is signed out of the cell. Apps keep their own sessions until those run out.` };
      } else {
        // The password ended with the devices: an invite is the way back.
        const reset = must(await api.DELETE("/v0/users/{name}/authenticators", path));
        const n = reset.removed;
        const done = `${plural(n, "second-factor device")} of ${who} removed, the password, app passwords and sessions ended.${mailLater(reset.mailRevoking)}`;
        if (!n) personNote = { text: reset.mailRevoking ? `${who} had no second factor.${mailLater(true)}` : `${who} had no second factor; nothing changed.` };
        else if (!u.active) personNote = { text: `${done} Unlock ${who}, then send an invite.` };
        else await issueInvite(u, `${done} `);
      }
      // Whose mail passwords wait, without waiting for the people list.
      if (admin) loadWaiting();
      await load();
    } catch (err) {
      // A failed lock or reset may also leave a name waiting.
      if (admin) loadWaiting();
      tokenError = `${u.username}: ${msg(err)}`;
    } finally {
      minting = false;
    }
  }
  function resetLink(u: User) {
    closeEdit();
    invite(u);
  }

  // Removing a person asks once more in their row. It locks them at once;
  // the platform deletes them 20 days later, and Restore brings them back
  // until then (E-271). Delete now asks once more too, and cannot be undone.
  let removing = $state<string | null>(null);
  let deletingNow = $state<string | null>(null);
  // The mailbox goes with the person (E-272), checked by default: a later
  // person of the name starts with an empty one.
  let withBox = $state(true);
  const day = (at: string) => new Date(at).toLocaleDateString("en", { month: "long", day: "numeric" });
  async function remove(u: User, now = false) {
    if (minting) return;
    minting = true;
    token = null;
    tokenError = "";
    personNote = null;
    about = u.username;
    const who = u.name || u.username;
    try {
      const mailbox = hasBox(u.username) && (withBox || !!u.mailboxGoes);
      const gone = must(await api.DELETE("/v0/users/{name}", { params: { path: { name: u.username }, query: { ...(now ? { now: true } : {}), ...(mailbox ? { mailbox: true } : {}) } } }));
      removing = null;
      deletingNow = null;
      const box = !hasBox(u.username) ? "" : mailbox ? (now ? " Their mailbox and its mail are gone too." : " Their mailbox and its mail go with them.") : " Their mailbox and its mail stay under Mailboxes until you remove them.";
      if (now) {
        about = null;
        personNote = { text: `${who} is deleted: their account, sessions and app passwords are gone.${box}${mailLater(gone?.mailRevoking)}` };
      } else {
        const at = gone && "deleteAt" in gone ? gone.deleteAt : undefined;
        personNote = { text: `${who} is removed: locked at once, and deleted on ${at ? day(at) : "the 20th day"}. Until then Restore brings them back, in their groups.${box}${mailLater(gone?.mailRevoking)}` };
      }
      if (admin) loadWaiting();
      await load();
    } catch (err) {
      // A failed removal may also leave a name waiting.
      if (admin) loadWaiting();
      removing = null;
      deletingNow = null;
      tokenError = `${u.username}: ${msg(err)}`;
    } finally {
      minting = false;
    }
  }

  // Sign-in rules: a second factor for everyone, and how long new passwords are.
  let editingPolicy = $state(false);
  let policyForm = $state<LoginPolicy>({ secondFactorRequired: false, passwordMinLength: 12 });
  let policyNote = $state<{ text: string; bad?: boolean } | null>(null);
  let savingPolicy = $state(false);
  function editPolicy() {
    if (!policy) return;
    policyForm = { ...policy };
    policyNote = null;
    editingPolicy = true;
  }
  async function savePolicy(e: SubmitEvent) {
    e.preventDefault();
    if (savingPolicy) return;
    savingPolicy = true;
    policyNote = null;
    try {
      const before = policy;
      policy = must(await api.PUT("/v0/login-policy", { body: { ...policyForm } }));
      editingPolicy = false;
      policyNote = { text: policy.secondFactorRequired && !before?.secondFactorRequired ? "People without a second factor set one up at their next sign-in." : `Saved. New passwords need ${policy.passwordMinLength} characters.` };
    } catch (err) {
      policyNote = { text: msg(err), bad: true };
    } finally {
      savingPolicy = false;
    }
  }

  // Warning channels (E-267): the admins' warnings also go to chat, push
  // and incident services. The API never gives a channel's URL back.
  type Channel = components["schemas"]["Channel"];
  let channels = $state<Channel[] | null>(null);
  let channelsFailed = $state("");
  async function loadChannels() {
    try {
      channels = must(await api.GET("/v0/channels"));
      channelsFailed = "";
    } catch (e) {
      channelsFailed = msg(e);
    }
  }
  const services: Record<string, string> = {
    slack: "Slack", teams: "Microsoft Teams", discord: "Discord", googlechat: "Google Chat", telegram: "Telegram", matrix: "Matrix",
    mattermost: "Mattermost", rocketchat: "Rocket.Chat", zulip: "Zulip", ntfy: "ntfy", gotify: "Gotify", pushover: "Pushover",
    pushbullet: "Pushbullet", signal: "Signal", pagerduty: "PagerDuty", opsgenie: "Opsgenie", generic: "Webhook", ifttt: "IFTTT",
  };
  const serviceName = (s: string) => services[s] ?? s;
  // Where each service's address comes from, for the form.
  const channelHints: [string, string][] = [
    ["Slack, Discord, Google Chat, Teams, ntfy.sh", "the webhook URL the service gives, as it is"],
    ["Any other webhook", "its https URL: it gets the title and message as JSON"],
    ["Telegram", "telegram://BOT_TOKEN@telegram?chats=@channel"],
    ["Matrix", "matrix://USER:PASSWORD@HOST?rooms=!ROOM:HOST"],
    ["Mattermost", "mattermost://HOST/WEBHOOK_TOKEN"],
    ["ntfy, own server", "ntfy://HOST/TOPIC"],
    ["Gotify", "gotify://HOST/APP_TOKEN"],
    ["Pushover", "pushover://shoutrrr:API_TOKEN@USER_KEY/"],
    ["PagerDuty", "pagerduty:///INTEGRATION_KEY"],
  ];
  let channelForm = $state<{ name: string; url: string } | null>(null);
  let channelNote = $state<{ text: string; bad?: boolean } | null>(null);
  // The channel a save, test or removal runs for.
  let channelBusy = $state("");
  let confirmChannel = $state("");
  async function saveChannel(e: SubmitEvent) {
    e.preventDefault();
    const f = channelForm;
    if (!f || channelBusy) return;
    const name = f.name.trim();
    channelBusy = name;
    channelNote = null;
    try {
      const c = must(await api.PUT("/v0/channels/{name}", { params: { path: { name } }, body: { url: f.url.trim() } }));
      channels = [...(channels ?? []).filter((x) => x.name !== c.name), c].sort((a, b) => a.name.localeCompare(b.name));
      channelForm = null;
      channelNote = { text: `The test message reached ${c.name}. Warnings go there too now.` };
    } catch (err) {
      channelNote = { text: msg(err), bad: true };
    } finally {
      channelBusy = "";
    }
  }
  async function testChannel(name: string) {
    if (channelBusy) return;
    channelBusy = name;
    channelNote = null;
    try {
      must(await api.POST("/v0/channels/{name}/test", { params: { path: { name } } }));
      channelNote = { text: `The test message reached ${name}.` };
    } catch (err) {
      channelNote = { text: msg(err), bad: true };
    } finally {
      channelBusy = "";
    }
  }
  async function removeChannel(name: string) {
    if (channelBusy) return;
    channelBusy = name;
    channelNote = null;
    try {
      must(await api.DELETE("/v0/channels/{name}", { params: { path: { name } } }));
      channels = (channels ?? []).filter((c) => c.name !== name);
      confirmChannel = "";
    } catch (err) {
      channelNote = { text: msg(err), bad: true };
    } finally {
      channelBusy = "";
    }
  }

  // System mail: invites and warnings to the admins go out through this server.
  let editingMail = $state(false);
  let mailForm = $state({ host: "", port: "", username: "", password: "", from: "", tls: false });
  let mailNote = $state<{ text: string; bad?: boolean } | null>(null);
  let savingMail = $state(false);
  function editMail() {
    // A relay replaces the own server: nothing of it to keep.
    const m = mail?.own ? null : mail;
    mailForm = { host: m?.host ?? "", port: m?.port ? String(m.port) : "", username: m?.username ?? "", password: "", from: m?.from ?? "", tls: m?.tls ?? false };
    mailNote = null;
    editingMail = true;
  }
  async function saveMail(e: SubmitEvent) {
    e.preventDefault();
    if (savingMail) return;
    savingMail = true;
    mailNote = null;
    try {
      const f = mailForm;
      const body = { host: f.host.trim(), port: f.port ? Number(f.port) : undefined, username: f.username.trim() || undefined, password: f.password || undefined, from: f.from.trim(), tls: f.tls };
      mail = applied(await api.PUT("/v0/mail", { body }));
      editingMail = false;
      mailNote = { text: `The server took the login. Invites and warnings go out by mail now.` };
    } catch (err) {
      mailNote = { text: msg(err), bad: true };
    } finally {
      savingMail = false;
    }
  }

  // The cell's own mail server (E-84): no outside service, but receivers
  // take its mail only with the DNS records below and port 25 open.
  let usingOwn = $state(false);
  async function useOwnMail() {
    if (usingOwn) return;
    usingOwn = true;
    mailNote = null;
    try {
      mail = applied(await api.PUT("/v0/mail", { body: { own: true } }));
      mailNote = { text: "The cell sends its own mail now." };
    } catch (err) {
      mailNote = { text: msg(err), bad: true };
    } finally {
      usingOwn = false;
    }
  }

  // The model providers (E-280): every agent and app of the cell reaches
  // them through the model gateway; their keys stay there. The first serves
  // the cell's model, the next ones take over in turn while it fails.
  type Kind = "anthropic" | "openai" | "cell";
  let providerForm = $state<{ name: string; provider: Kind; baseUrl: string; model: string; apiKey: string; known: boolean } | null>(null);
  let modelsNote = $state<{ text: string; bad?: boolean } | null>(null);
  let savingModels = $state(false);
  const where = (p: { provider: string; baseUrl?: string }) => (p.provider === "cell" ? "in the cell" : p.provider === "openai" ? p.baseUrl : "Anthropic");
  function editProvider(p?: { name: string; provider: Kind; baseUrl?: string; model: string }) {
    // A first provider is Anthropic's; a second one, more often another kind.
    const first = !models?.providers.length;
    providerForm = p
      ? { name: p.name, provider: p.provider, baseUrl: p.baseUrl ?? "", model: p.provider === "cell" ? "" : p.model, apiKey: "", known: true }
      : { name: first ? "anthropic" : "", provider: first ? "anthropic" : "openai", baseUrl: "", model: "", apiKey: "", known: false };
    modelsNote = null;
  }
  async function saveProvider(e: SubmitEvent) {
    e.preventDefault();
    if (savingModels || !providerForm) return;
    savingModels = true;
    modelsNote = null;
    try {
      const f = providerForm;
      // The open model in the cell (E-211) takes no address, model or key.
      const own = f.provider !== "cell";
      const body = { name: f.name.trim() || undefined, provider: f.provider, baseUrl: (own && f.baseUrl.trim()) || undefined, model: (own && f.model.trim()) || undefined, apiKey: (own && f.apiKey) || undefined };
      models = applied(await api.PUT("/v0/models", { body }));
      providerForm = null;
      modelsNote = { text: own ? `The provider took the key. The switch runs in the background and takes about a minute: agents wait for it, app calls may still go to the providers before, or fail, until the models show as running.` : `The cell starts its open model. Its first start downloads it (2.5 GB); agents use it once it runs.` };
    } catch (err) {
      modelsNote = { text: msg(err), bad: true };
    } finally {
      savingModels = false;
    }
  }
  async function removeProvider(name: string) {
    if (savingModels) return;
    savingModels = true;
    modelsNote = null;
    try {
      models = must(await api.DELETE("/v0/models/providers/{name}", { params: { path: { name } } }));
      modelsNote = { text: `${name} is out. ${models.model ? `${models.model} serves the cell's model.` : "Agent tasks wait until a provider is set."}` };
    } catch (err) {
      modelsNote = { text: msg(err), bad: true };
    } finally {
      savingModels = false;
    }
  }
  // How calls go: the order, the model for long conversations and the limit.
  let routingForm = $state<{ tokensPerHour: number | null; longModel: string; longTokens: number | null } | null>(null);
  function editRouting() {
    routingForm = { tokensPerHour: models?.tokensPerHour ?? null, longModel: models?.longContext?.model ?? "", longTokens: models?.longContext?.tokens ?? null };
    modelsNote = null;
  }
  async function route(order?: string[], f = routingForm) {
    if (savingModels) return;
    savingModels = true;
    modelsNote = null;
    try {
      const m = models;
      const long = f ? (f.longModel.trim() ? { model: f.longModel.trim(), tokens: f.longTokens ?? 0 } : undefined) : m?.longContext;
      const body = { order, tokensPerHour: (f ? f.tokensPerHour : m?.tokensPerHour) || undefined, longContext: long };
      models = must(await api.PUT("/v0/models/routing", { body }));
      routingForm = null;
      modelsNote = { text: order ? `${models.model} serves the cell's model now; the gateway takes the order up within a minute.` : "Saved; the gateway takes it up within a minute." };
    } catch (err) {
      modelsNote = { text: msg(err), bad: true };
    } finally {
      savingModels = false;
    }
  }
  function move(i: number, by: number) {
    const names = (models?.providers ?? []).map((p) => p.name);
    names.splice(i + by, 0, ...names.splice(i, 1));
    route(names, null);
  }
  async function saveRouting(e: SubmitEvent) {
    e.preventDefault();
    await route(undefined);
  }

  // A model the cell runs: add or change it; nothing is refused for lack
  // of hardware, a copy no machine can take waits and says why.
  let cellForm = $state<{ name: string; file: string; memory: string; replicas: number | null; storage: string; known: boolean } | null>(null);
  let cellNote = $state<{ text: string; bad?: boolean } | null>(null);
  let savingCell = $state(false);
  let removingCell = $state(false);
  let confirmRemove = $state(false);
  function editCellModel(m?: CellModel) {
    cellForm = m ? { name: m.name, file: m.file, memory: m.memory, replicas: m.replicas, storage: m.storage, known: true } : { name: "", file: "", memory: "8Gi", replicas: 1, storage: "", known: false };
    cellNote = null;
    confirmRemove = false;
  }
  async function saveCellModel(e: SubmitEvent) {
    e.preventDefault();
    if (!cellForm || savingCell) return;
    savingCell = true;
    cellNote = null;
    try {
      const f = cellForm;
      const m = applied(await api.PUT("/v0/models/cell/{name}", { params: { path: { name: f.name.trim() } }, body: { file: f.file.trim(), memory: f.memory.trim(), replicas: f.replicas ?? undefined, storage: f.storage.trim() || undefined } }));
      cellForm = null;
      cellNote = { text: `${f.known ? "Changed" : "Added"} ${m.model}. Apps and agents reach it by that name; a first start downloads its file.` };
      loadCellModels();
    } catch (err) {
      cellNote = { text: msg(err), bad: true };
    } finally {
      savingCell = false;
    }
  }
  async function removeCellModel() {
    if (!cellForm || removingCell) return;
    removingCell = true;
    try {
      const name = cellForm.name;
      must(await api.DELETE("/v0/models/cell/{name}", { params: { path: { name } } }));
      cellForm = null;
      cellNote = { text: `Removed cell-${name}.` };
      loadCellModels();
    } catch (err) {
      cellNote = { text: msg(err), bad: true };
    } finally {
      removingCell = false;
    }
  }
  // Before a start: how many copies of the memory asked for fit where,
  // a changed model's own copies counted as free (E-281).
  let formRoom = $state<Room | null>(null);
  const formRoomGuard = newest();
  $effect(() => {
    const f = cellForm;
    const memory = f?.memory.trim();
    if (!f || !memory) {
      formRoom = null;
      return;
    }
    const model = f.known ? `cell-${f.name}` : undefined;
    const t = setTimeout(async () => {
      try {
        const answer = await formRoomGuard(api.GET("/v0/models/room", { params: { query: { memory, model } } }));
        if (answer === STALE) return;
        formRoom = must(answer);
      } catch {
        // A size the API does not read yet shows no room; saving says why.
        formRoom = null;
      }
    }, 250);
    return () => clearTimeout(t);
  });
  let cellFormUsers = $derived.by(() => {
    const m = cellForm?.known && cellModels?.find((x) => x.name === cellForm?.name);
    return m ? usedBy(m) : [];
  });

  // The budget form: amounts in the budget's currency, prices per million
  // tokens for the model the cell uses, each model with a price, each used
  // this month without one, which keeps budgeted agents waiting, and any an
  // admin adds before the cell switches to it.
  type PriceField = { input: number | null; output: number | null };
  let editingBudget = $state(false);
  let budgetAgents = $state<string[]>([]);
  let budgetForm = $state({ currency: "USD", monthly: null as number | null, agents: {} as Record<string, number | null>, keys: {} as Record<string, number | null>, apps: {} as Record<string, number | null>, departments: {} as Record<string, number | null>, prices: {} as Record<string, PriceField> });
  let budgetKeys = $state<string[]>([]);
  let budgetApps = $state<string[]>([]);
  let budgetDepartments = $state<string[]>([]);
  // Each agent's own model, empty for the cell's (E-201): an agent of the
  // roster the form bounds needs a price for the model it calls, as the API
  // checks it; a kept cap of a deleted agent needs none.
  let agentModels = $state<Record<string, string>>({});
  // Every provider's model may answer for the cell's (E-280).
  const chain = () => (models?.providers ?? []).filter((p) => p.provider !== "cell").map((p) => p.model);
  let boundModels = $derived(new Set(budgetAgents.filter((n) => n in agentModels && (budgetForm.monthly || budgetForm.agents[n])).flatMap((n) => (agentModels[n] ? [agentModels[n]] : chain()))));
  let budgetNote = $state<{ text: string; bad?: boolean } | null>(null);
  let savingBudget = $state(false);
  let newModel = $state("");
  // The price list of the release (E-177) fills a price that is empty, never one set.
  type PriceList = components["schemas"]["ModelPriceList"]["prices"];
  let priceList = $state<PriceList>();
  let prefilled = $state<string[]>([]);
  // A dated model name has the price of its base unless it has its own, as the API counts it.
  // A model in the cell costs no tokens (E-211, E-230).
  function basePriced(m: string) {
    if (m.startsWith("cell-")) return true;
    const base = /^(.+)-(\d{4}-\d{2}-\d{2}|\d{8})$/.exec(m)?.[1];
    const p = base ? budgetForm.prices[base] : undefined;
    return p?.input != null && p?.output != null;
  }
  function addPrice() {
    const m = newModel.trim();
    if (m && !budgetForm.prices[m]) {
      budgetForm.prices[m] = { input: null, output: null };
      prefilled = [...prefilled, ...prefill({ [m]: budgetForm.prices[m] }, budgetForm.currency, priceList, models?.providers[0]?.provider)];
    }
    newModel = "";
  }
  async function editBudget() {
    const b = budget;
    const prices: Record<string, PriceField> = {};
    // The open model in the cell costs no tokens (E-211).
    for (const m of [...chain(), bare(models?.longContext?.model ?? ""), ...Object.keys(b?.prices ?? {}), ...(b?.spent.unpriced ?? [])].filter((m) => m && !m.startsWith("cell-"))) {
      prices[m] = { input: b?.prices[m]?.input ?? null, output: b?.prices[m]?.output ?? null };
    }
    budgetForm = { currency: b?.currency ?? "USD", monthly: b?.monthly || null, agents: { ...(b?.agents ?? {}) }, keys: { ...(b?.keys ?? {}) }, apps: { ...(b?.apps ?? {}) }, departments: { ...(b?.departments ?? {}) }, prices };
    budgetAgents = Object.keys(budgetForm.agents).sort();
    budgetKeys = [...new Set([...Object.keys(budgetForm.keys), ...(modelKeys ?? []).map((k) => k.name)])].sort();
    // Apps that call models with a key of their own (needs.models).
    budgetApps = [...new Set([...Object.keys(budgetForm.apps), ...apps.filter((a) => obj(a.spec.needs).models).map((a) => a.name)])].sort();
    budgetDepartments = [...new Set([...Object.keys(budgetForm.departments), ...groups.filter((g) => g.kind === "department").map((g) => g.name)])].sort();
    budgetNote = null;
    newModel = "";
    prefilled = [];
    editingBudget = true;
    try {
      priceList = must(await api.GET("/v0/models/prices")).prices;
      prefilled = prefill(budgetForm.prices, budgetForm.currency, priceList, models?.providers[0]?.provider);
    } catch (err) {
      budgetNote = { text: msg(err), bad: true };
    }
    try {
      const list = must(await api.GET("/v0/agents"));
      agentModels = Object.fromEntries(list.map((a) => [a.name, a.model && a.model !== "default" ? bare(a.model) : ""]));
      for (const m of Object.values(agentModels)) if (m && !budgetForm.prices[m] && !basePriced(m)) budgetForm.prices[m] = { input: null, output: null };
      prefilled = [...prefilled, ...prefill(budgetForm.prices, budgetForm.currency, priceList, models?.providers[0]?.provider)];
      budgetAgents = [...new Set([...budgetAgents, ...list.map((a) => a.name)])].sort();
    } catch (err) {
      budgetNote = { text: msg(err), bad: true };
    }
  }
  async function saveBudget(e: SubmitEvent) {
    e.preventDefault();
    if (savingBudget) return;
    savingBudget = true;
    budgetNote = null;
    try {
      const f = budgetForm;
      const agents: Record<string, number> = {};
      for (const [name, v] of Object.entries(f.agents)) if (v) agents[name] = v;
      const keys: Record<string, number> = {};
      for (const [name, v] of Object.entries(f.keys)) if (v) keys[name] = v;
      const appCaps: Record<string, number> = {};
      for (const [name, v] of Object.entries(f.apps)) if (v) appCaps[name] = v;
      const departments: Record<string, number> = {};
      for (const [name, v] of Object.entries(f.departments)) if (v) departments[name] = v;
      const prices: Record<string, { input: number; output: number }> = {};
      for (const [m, p] of Object.entries(f.prices)) if (p.input != null && p.output != null) prices[m] = { input: p.input, output: p.output };
      budget = must(await api.PUT("/v0/models/budget", { body: { currency: f.currency.trim().toUpperCase(), monthly: f.monthly || 0, agents, keys, apps: appCaps, departments, prices } }));
      // A guarded reload: a poll started before the save cannot bring the old budget back.
      loadBudget();
      loadModelKeys();
      editingBudget = false;
      budgetNote = { text: "Saved. Agents keep to it from their next model call, apps and keys from outside within a minute." };
    } catch (err) {
      budgetNote = { text: msg(err), bad: true };
    } finally {
      savingBudget = false;
    }
  }

  const isAgent = (u: User) => u.groups.includes(AGENTS);
  let people = $derived((users ?? []).filter((u) => !isAgent(u)));
  let row = $derived(resultRow(about, people));
  let agentAccounts = $derived((users ?? []).filter(isAgent));
  let teams = $derived(groups.filter((g) => g.name !== AGENTS));
  let departments = $derived(teams.filter((g) => g.kind === "department"));
  // Departments, each followed by its teams, then the other groups.
  let tree = $derived.by(() => {
    const out = departments.flatMap((d) => [d, ...teams.filter((g) => g.kind === "team" && g.parent === d.name)]);
    const placed = new Set(out.map((g) => g.name));
    return [...out, ...teams.filter((g) => !placed.has(g.name))];
  });
  const teamsOf = (g: Group) => teams.filter((t) => t.parent === g.name).map((t) => t.name);
  // A department's members leave out the people in its teams.
  const groupLine = (g: Group, n: number) =>
    g.kind === "department" ? `${plural(teamsOf(g).length, "team")}, ${plural(n, "person", "people")} of its own` : plural(n, "person", "people");
  // Apps by the group they are attached to; "" holds the apps for everyone.
  let byGroup = $derived.by(() => {
    const m = new Map<string, App[]>();
    for (const a of apps) {
      if (authMode(a) === "none") continue;
      for (const g of a.groups.length ? new Set(a.groups) : [""]) m.set(g, [...(m.get(g) ?? []), a]);
    }
    return m;
  });
  // The apps a group gets through its parent, a team's department.
  const inherited = (g: Group) => (g.parent ? (byGroup.get(g.parent) ?? []).filter((a) => !a.groups.includes(g.name)) : []);
  let admins = $derived(new Set(groups.find((g) => g.name === ADMINS)?.members ?? []).size);
  let lede = $derived(
    `${plural(people.length, "person", "people")} in ${plural(teams.length, "group")}, ${plural(admins, "admin")}. Apps are attached to groups; everyone in a group gets them.`,
  );
  // The credential on screen, copied on request.
  let copied = $state("");
  let copiedValue = $state("");
  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value);
      copiedValue = value;
      copied = "Copied";
    } catch {
      copied = "Copy failed";
    }
    setTimeout(() => (copied = ""), 1600);
  }
  const name = (u: string) => users?.find((x) => x.username === u)?.name || u;
  const title = (a: App) => a.title || a.name;
  let current = $derived(teams.find((g) => g.name === open));
  let noFactor = $derived(new Set(security?.noSecondFactor ?? []));
  let dormant = $derived(new Set(security?.dormant ?? []));
  let findings = $derived(
    security
      ? [
          { key: "admins", icon: "key" as const, warn: false, names: security.admins, title: `${plural(security.admins.length, "account")} can change everything`, none: "No admin yet", why: "Members of cell-admins and superusers of the identity. Keep this list short." },
          policy?.secondFactorRequired
            ? { key: "factor", icon: "shield" as const, warn: security.noSecondFactor.length > 0, names: security.noSecondFactor, title: `${plural(security.noSecondFactor.length, "person", "people")} without a second factor yet`, none: "Everyone signs in with a second factor", why: "Their next sign-in sets one up, so whoever has their password could set it up instead. Ask them to sign in soon, and lock accounts nobody uses." }
            : { key: "factor", icon: "shield" as const, warn: security.noSecondFactor.length > 0, names: security.noSecondFactor, title: `${plural(security.noSecondFactor.length, "person", "people")} sign in with a password alone`, none: "Everyone signs in with a second factor", why: "A stolen password is enough to sign in as them. Require a second factor in the sign-in rules, or send an invite." },
          { key: "dormant", icon: "clock" as const, warn: security.dormant.length > 0, names: security.dormant, title: `${plural(security.dormant.length, "account")} unused for ${security.dormantAfterDays} days`, none: `Every account was used in the last ${security.dormantAfterDays} days`, why: "Nobody signed in as them. Lock or remove the ones nobody needs." },
        ]
      : [],
  );

  // Single sign-on for outside services (E-270), read by admins and
  // auditors: who may sign in where. A new service's secret shows once;
  // an edit keeps it.
  type SSOClient = components["schemas"]["SSOClient"];
  let sso = $state<SSOClient[] | null>(null);
  let ssoFailed = $state("");
  let ssoNote = $state<{ text: string; bad?: boolean } | null>(null);
  let ssoMade = $state<SSOClient | null>(null);
  // The drawer's form; editing names the service it changes, "" a new one.
  let ssoForm = $state<{ editing: string; name: string; title: string; uris: string; groups: string[]; everyone: boolean } | null>(null);
  let ssoBusy = $state(false);
  let confirmSSO = $state("");
  async function loadSSO() {
    try {
      sso = must(await api.GET("/v0/sso-clients"));
      ssoFailed = "";
    } catch (e) {
      ssoFailed = msg(e);
    }
  }
  function editSSO(c?: SSOClient) {
    ssoNote = null;
    ssoForm = c
      ? { editing: c.name, name: c.name, title: c.title, uris: c.redirectUris.join("\n"), groups: [...c.groups], everyone: c.everyone }
      : { editing: "", name: "", title: "", uris: "", groups: [], everyone: false };
  }
  async function saveSSO(e: SubmitEvent) {
    e.preventDefault();
    if (!ssoForm || ssoBusy) return;
    const f = ssoForm;
    ssoBusy = true;
    ssoNote = null;
    const body = { title: f.title.trim() || undefined, redirectUris: f.uris.split(/\s+/).filter(Boolean), groups: f.everyone ? [] : f.groups, everyone: f.everyone };
    try {
      if (f.editing) {
        const c = must(await api.PUT("/v0/sso-clients/{name}", { params: { path: { name: f.editing } }, body }));
        ssoNote = { text: `${c.title} is saved; its client ID and secret stay.` };
      } else {
        ssoMade = must(await api.POST("/v0/sso-clients", { body: { ...body, name: f.name.trim() } }));
      }
      ssoForm = null;
      await loadSSO();
    } catch (err) {
      ssoNote = { text: msg(err), bad: true };
    } finally {
      ssoBusy = false;
    }
  }
  async function removeSSO(c: SSOClient) {
    if (ssoBusy) return;
    ssoBusy = true;
    ssoNote = null;
    try {
      must(await api.DELETE("/v0/sso-clients/{name}", { params: { path: { name: c.name } } }));
      ssoNote = { text: `${c.title} is removed: nobody signs in there with the cell any more.` };
      if (ssoMade?.name === c.name) ssoMade = null;
      await loadSSO();
    } catch (err) {
      ssoNote = { text: msg(err), bad: true };
    } finally {
      ssoBusy = false;
      confirmSSO = "";
    }
  }

  // People's mailboxes on the cell's own mail server (E-120), for admins.
  // One opens in a drawer: its mail passwords, a new one shown only once,
  // and removing it with its mail.
  let boxes = $state<Mailboxes | null>(null);
  let boxesFailed = $state("");
  const boxesGuard = newest();
  async function loadBoxes() {
    try {
      const answer = await boxesGuard(api.GET("/v0/mailboxes"));
      if (answer === STALE) return;
      boxes = must(answer);
      boxesFailed = "";
    } catch (e) {
      boxesFailed = msg(e);
    }
  }
  // The mail domain (E-340): the cell domain, or the company's own once
  // DNS answers with its DKIM record. A check shows the records first.
  type MailServer = components["schemas"]["MailServer"];
  let domainOpen = $state(false);
  let domainName = $state("");
  let domainPreview = $state<MailServer | null>(null);
  let domainError = $state("");
  let domainBusy = $state(false);
  function openDomain() {
    domainOpen = true;
    domainName = mail?.ownServer && mail.ownServer.domain !== mail.ownServer.cellDomain ? mail.ownServer.domain : "";
    domainPreview = null;
    domainError = "";
  }
  async function checkDomain(e: SubmitEvent) {
    e.preventDefault();
    const name = domainName.trim();
    if (domainBusy || !name) return;
    domainBusy = true;
    domainError = "";
    try {
      domainPreview = must(await api.GET("/v0/mail/domain", { params: { query: { name } } }));
    } catch (err) {
      domainPreview = null;
      domainError = msg(err);
    } finally {
      domainBusy = false;
    }
  }
  async function switchDomain(domain: string) {
    if (domainBusy) return;
    domainBusy = true;
    domainError = "";
    try {
      mail = must(await api.PUT("/v0/mail/domain", { body: { domain } }));
      domainOpen = false;
      boxNote = { text: `Mail is on ${mail.ownServer?.domain} now. Mail apps sign in with the new addresses.` };
      await loadBoxes();
    } catch (err) {
      domainError = msg(err);
    } finally {
      domainBusy = false;
    }
  }
  const hasBox = (name: string) => !!boxes?.mailboxes.some((m) => m.name === name);
  let withoutBox = $derived(people.filter((u) => u.active && !hasBox(u.username)));
  let boxNote = $state<{ text: string; bad?: boolean } | null>(null);
  let boxError = $state("");
  let boxBusy = $state(false);
  let addingBox = $state(false);
  let boxPerson = $state("");
  let boxOpen = $state<string | null>(null);
  let box = $derived(boxes?.mailboxes.find((m) => m.name === boxOpen));
  let passwordFor = $state("");
  let secret = $state<{ id: string; description: string; value: string } | null>(null);
  let removingBox = $state(false);
  function openBox(name: string) {
    boxOpen = name;
    passwordFor = "";
    secret = null;
    boxError = "";
    removingBox = false;
  }
  function closeBox() {
    boxOpen = null;
    secret = null;
  }
  async function addBox(e: SubmitEvent) {
    e.preventDefault();
    const name = boxPerson;
    if (boxBusy || !name) return;
    boxBusy = true;
    boxError = "";
    try {
      must(await api.POST("/v0/users/{name}/mailbox", { params: { path: { name } } }));
      addingBox = false;
      await loadBoxes();
      openBox(name);
    } catch (err) {
      boxError = msg(err);
    } finally {
      boxBusy = false;
    }
  }
  async function addMailPassword(e: SubmitEvent) {
    e.preventDefault();
    const name = boxOpen;
    if (!name || boxBusy) return;
    boxBusy = true;
    boxError = "";
    secret = null;
    try {
      const p = must(await api.POST("/v0/users/{name}/mailbox/passwords", { params: { path: { name } }, body: { description: passwordFor.trim() } }));
      // A drawer closed meanwhile drops the secret; the password can go.
      if (boxOpen === name) {
        secret = { id: p.id, description: p.description, value: p.secret };
        passwordFor = "";
      }
      await loadBoxes();
    } catch (err) {
      boxError = msg(err);
    } finally {
      boxBusy = false;
    }
  }
  async function removeMailPassword(id: string) {
    const name = boxOpen;
    if (!name || boxBusy) return;
    boxBusy = true;
    boxError = "";
    try {
      must(await api.DELETE("/v0/users/{name}/mailbox/passwords/{id}", { params: { path: { name, id } } }));
      if (secret?.id === id) secret = null;
      await loadBoxes();
    } catch (err) {
      boxError = msg(err);
    } finally {
      boxBusy = false;
    }
  }
  async function removeBox() {
    const name = boxOpen;
    const address = box?.address ?? name;
    if (!name || boxBusy) return;
    boxBusy = true;
    boxError = "";
    try {
      must(await api.DELETE("/v0/users/{name}/mailbox", { params: { path: { name } } }));
      closeBox();
      boxNote = { text: `${address} is removed with its mail. Mail to it bounces now.` };
      await loadBoxes();
    } catch (err) {
      boxError = msg(err);
      removingBox = false;
    } finally {
      boxBusy = false;
    }
  }
</script>

<!-- A failed poll keeps what is on screen, open edits included. -->
{#if failed}<p class="fail" role="alert">{failed}</p>{/if}
{#if users}
  <header class="page-head">
    <div>
      <h1>Organization</h1>
      <p>{lede}</p>
    </div>
  </header>

  <section class="sec" aria-labelledby="h-security">
    <div class="sec-head">
      <h2 id="h-security">Security</h2>
      <span>who can sign in, and how</span>
      {#if policy && admin}<span class="end"><Button kind="outline" size="sm" onclick={editPolicy}>Sign-in rules</Button></span>{/if}
    </div>
    {#if securityFailed}<p class="fail" role="alert">{securityFailed}</p>{/if}
    {#if policyNote && !editingPolicy}<p class="note" class:fail={policyNote.bad} role="status">{policyNote.text}</p>{/if}
    {#if policy}
      <div class="panel">
        <p class="line"><Tile icon="lock" tone={policy.secondFactorRequired ? "ok" : "neutral"} size={28} /><span>{policy.secondFactorRequired ? "A second factor is required: whoever has none sets one up at the next sign-in." : "A second factor is up to each person."} New passwords need at least {policy.passwordMinLength} characters.</span></p>
      </div>
    {/if}
    {#if security}
      <ul class="list">
        {#each findings as f (f.key)}
          <li>
            <div class="finding">
              <Tile icon={f.icon} tone={f.warn ? "warn" : f.names.length ? "neutral" : "ok"} size={30} />
              <span class="who"><strong>{f.names.length ? f.title : f.none}</strong><small>{f.why}</small></span>
              <span class="in">
                {#each f.names as n (n)}
                  {@const u = users?.find((x) => x.username === n)}
                  {#if u && admin}<Button kind="plain" size="sm" onclick={() => editPerson(u)}>{u.name || n}</Button>{:else}<Tag>{u?.name || n}</Tag>{/if}
                {/each}
              </span>
            </div>
          </li>
        {/each}
      </ul>
    {/if}
  </section>

  <section class="sec" aria-labelledby="h-people">
    <div class="sec-head">
      <h2 id="h-people">People</h2>
      <span>{people.length}</span>
      {#if admin}<span class="end"><Button kind="outline" size="sm" onclick={() => { adding = true; personNote = null; }}>Add a person</Button></span>{/if}
    </div>
    {#if row === null && !adding}{@render results()}{/if}
    {#snippet results()}
      {#if personNote}<p class="note" class:fail={personNote.bad} role="status">{personNote.text}</p>{/if}
      {#if token}
        <div class="token" role="status">
          <p><strong>{token.title}</strong>, {token.text}</p>
          <div class="copy">
            <code class="mono">{token.value}</code>
            <Button kind="outline" size="sm" onclick={() => copy(token!.value)}>{copied || "Copy"}</Button>
            <Button kind="plain" size="sm" onclick={() => (token = null)}>Done</Button>
          </div>
        </div>
      {/if}
      {#if tokenError}<p class="fail" role="alert">{tokenError}</p>{/if}
    {/snippet}
    <ul class="list">
      {#each people as u (u.username)}
        <li>
          <div class="person row">
            <Avatar name={u.name || u.username} size={30} />
            <span class="who"><strong>{u.name || u.username}</strong><small>{u.username}{u.email ? `, ${u.email}` : ""}</small></span>
            <span class="in">{#if u.machine}<Tag>Machine</Tag>{/if}{#if u.deleteAt}<Tag tone="warn">Removed, deleted on {day(u.deleteAt)}{u.mailboxGoes ? " with the mailbox" : ""}</Tag>{:else if !u.active}<Tag tone="warn">Locked</Tag>{/if}{#if noFactor.has(u.username)}<Tag tone="warn">No second factor</Tag>{/if}{#if dormant.has(u.username)}<Tag>Unused</Tag>{/if}{#each [...new Set(u.groups)] as g (g)}<Tag>{g}</Tag>{/each}</span>
            <span class="acts">
              {#if admin && removing === u.username}
                <small>Remove {u.name || u.username}? Locked now, deleted in 20 days.</small>
                {#if hasBox(u.username)}<label class="pick"><input type="checkbox" bind:checked={withBox} />with the mailbox</label>{/if}
                <Button kind="warn" size="sm" disabled={minting} onclick={() => remove(u)}>Remove</Button>
                <Button kind="plain" size="sm" disabled={minting} onclick={() => (removing = null)}>Keep</Button>
              {:else if admin && deletingNow === u.username}
                <small>Delete {u.name || u.username} for good? No undo.</small>
                {#if hasBox(u.username) && !u.mailboxGoes}<label class="pick"><input type="checkbox" bind:checked={withBox} />with the mailbox</label>{/if}
                <Button kind="warn" size="sm" disabled={minting} onclick={() => remove(u, true)}>Delete now</Button>
                <Button kind="plain" size="sm" disabled={minting} onclick={() => (deletingNow = null)}>Keep</Button>
              {:else if admin && u.deleteAt}
                <Button kind="outline" size="sm" disabled={minting} onclick={() => help(u, "unlock")}>Restore</Button>
                <Button kind="plain" size="sm" disabled={minting} onclick={() => { deletingNow = u.username; withBox = true; }}>Delete now</Button>
              {:else if admin}
                <Button kind="plain" size="sm" onclick={() => editPerson(u)}>Edit</Button>
                {#if u.machine}
                  <Button kind="plain" size="sm" disabled={minting} onclick={() => appPassword(u)}>App password</Button>
                {:else}
                  <Button kind="plain" size="sm" disabled={minting} onclick={() => invite(u)}>Invite</Button>
                {/if}
                <Button kind="plain" size="sm" disabled={minting} onclick={() => { removing = u.username; withBox = true; }}>Remove</Button>
              {/if}
            </span>
          </div>
          {#if row === u.username}<div class="result">{@render results()}</div>{/if}
        </li>
      {:else}
        <li class="empty">No person yet.</li>
      {/each}
    </ul>
  </section>

  <section class="sec" aria-labelledby="h-groups">
    <div class="sec-head">
      <h2 id="h-groups">Groups</h2>
      <span>{teams.length}</span>
      {#if admin}<span class="end"><Button kind="outline" size="sm" onclick={() => { creatingGroup = true; groupNote = null; }}>New group</Button></span>{/if}
    </div>
    {#if groupNote && !creatingGroup}<p class="note" class:fail={groupNote.bad} role="status">{groupNote.text}</p>{/if}
    <ul class="list" aria-label="Who gets which apps">
      <li>
        <div class="group">
          <Tile icon="users" size={30} />
          <span class="who"><strong>Everyone</strong><small>{plural(people.length, "person", "people")}</small></span>
          <span class="faces"></span>
          <span class="apps">
            {#each byGroup.get("") ?? [] as a (a.name)}<Logo app={a} title={title(a)} size={24} />{:else}<small>no app yet</small>{/each}
          </span>
        </div>
      </li>
      {#each tree as g (g.name)}
        {@const members = [...new Set(g.members)]}
        <li class:sub={g.kind === "team" && departments.some((d) => d.name === g.parent)}>
          <a class="group row" href={admin ? itemPath("/organization", g.name) : undefined}>
            <Tile icon={g.name === ADMINS ? "key" : g.kind === "department" ? "building" : "users"} size={30} />
            <span class="who"><strong>{g.name}</strong><small>{groupLine(g, members.length)}</small></span>
            <span class="faces">{#each members.slice(0, 4) as m (m)}<Avatar name={name(m)} size={22} />{/each}{#if members.length > 4}<small>+{members.length - 4}</small>{/if}</span>
            <span class="apps">
              {#each byGroup.get(g.name) ?? [] as a (a.name)}<Logo app={a} title={title(a)} size={24} />{/each}
              {#each inherited(g) as a (a.name)}<span class="from" title="{title(a)}, from {g.parent}"><Logo app={a} title={title(a)} size={24} /></span>{/each}
              {#if g.name === ADMINS}<Tag>runs the console</Tag>{/if}
            </span>
          </a>
        </li>
      {/each}
    </ul>
  </section>

  <section class="sec" aria-labelledby="h-sso">
    <div class="sec-head">
      <h2 id="h-sso">Single sign-on</h2>
      <span>outside services people sign in to with their cell account</span>
      {#if admin}<span class="end"><Button kind="outline" size="sm" onclick={() => editSSO()}>Add a service</Button></span>{/if}
    </div>
    {#if ssoNote && !ssoForm}<p class="note" class:fail={ssoNote.bad} role="status">{ssoNote.text}</p>{/if}
    {#if ssoMade}
      {@const m = ssoMade}
      <div class="token" role="status">
        <p><strong>{m.title} can sign people in with the cell.</strong> Enter these in its single sign-on settings (OIDC). The secret is shown only now; to get a new one, remove the service and add it again.</p>
        {#each [{ label: "Issuer", value: m.issuer ?? "" }, { label: "Client ID", value: m.clientId }, { label: "Client secret", value: m.secret ?? "" }] as cr (cr.label)}
          <div class="copy">
            <span class="cred">{cr.label}</span>
            <code class="mono">{cr.value}</code>
            <Button kind="outline" size="sm" onclick={() => copy(cr.value)}>{copied && copiedValue === cr.value ? copied : "Copy"}</Button>
          </div>
        {/each}
        <div class="copy"><Button kind="plain" size="sm" onclick={() => (ssoMade = null)}>Done</Button></div>
      </div>
    {/if}
    {#if ssoFailed}<p class="fail" role="alert">{ssoFailed}</p>{/if}
    {#if sso}
      <ul class="list">
        {#each sso as c (c.name)}
          <li>
            <div class="person row">
              <Tile icon="external" size={30} />
              <span class="who"><strong>{c.title}</strong><small class="mono">{c.clientId}</small></span>
              <span class="in">
                {#if c.everyone}<Tag>Everyone</Tag>{:else}{#each c.groups as g (g)}<Tag>{g}</Tag>{:else}<Tag tone="warn">Nobody: its groups are gone</Tag>{/each}{/if}
              </span>
              <span class="acts">
                {#if admin && confirmSSO === c.name}
                  <small>Remove {c.title}? Nobody signs in there with the cell after.</small>
                  <Button kind="warn" size="sm" disabled={ssoBusy} onclick={() => removeSSO(c)}>Remove</Button>
                  <Button kind="plain" size="sm" disabled={ssoBusy} onclick={() => (confirmSSO = "")}>Keep</Button>
                {:else if admin}
                  <Button kind="plain" size="sm" onclick={() => editSSO(c)}>Edit</Button>
                  <Button kind="plain" size="sm" onclick={() => (confirmSSO = c.name)}>Remove</Button>
                {/if}
              </span>
            </div>
          </li>
        {:else}
          <li class="empty">No outside service yet. Add one, such as a CRM or a chat, so people sign in there with their cell account and lose access when they are locked or removed.</li>
        {/each}
      </ul>
    {/if}
  </section>

  {#if agentAccounts.length}
    <section class="sec" aria-labelledby="h-agents">
      <div class="sec-head">
        <h2 id="h-agents">Agent accounts</h2>
        <span>{agentAccounts.length === 1 ? "one account that works here too" : `${agentAccounts.length} accounts that work here too`}</span>
      </div>
      <ul class="list">
        {#each agentAccounts as a (a.username)}
          {@const short = a.username.replace(/^agent-/, "")}
          <li class="agent">
            <Tile icon={agentIcon(short)} tone="agent" size={28} />
            <span class="who"><strong>{a.name || short}</strong><small class="mono">{a.username}</small></span>
          </li>
        {/each}
      </ul>
    </section>
  {/if}

  {#snippet recordList(records: MailServer["records"], narrow: boolean)}
    <ul class="records" class:narrow>
      {#each records as r (r.type + r.name)}
        <li>
          <Tag tone={r.set ? "ok" : "warn"}>{r.set ? "Set" : "Missing"}</Tag>
          <code class="mono">{r.type}</code>
          <code class="mono name">{r.name}</code>
          <code class="mono value">{r.value}</code>
        </li>
      {/each}
    </ul>
  {/snippet}

  {#if admin}
  <section class="sec" aria-labelledby="h-mail">
    <div class="sec-head">
      <h2 id="h-mail">System mail</h2>
      <span>invites and warnings to the admins</span>
      <span class="end">
        {#if mail?.ownServer && !mail.own}<Button kind="outline" size="sm" disabled={usingOwn} onclick={useOwnMail}>{usingOwn ? "Checking delivery" : "Use the cell's own server"}</Button>{/if}
        <Button kind="outline" size="sm" onclick={editMail}>{mail?.configured && !mail.own ? "Change" : mail?.ownServer ? "Use another server" : "Set up"}</Button>
      </span>
    </div>
    {#if mailNote && !editingMail}<p class="note" class:fail={mailNote.bad} role="status">{mailNote.text}</p>{/if}
    {#if mailFailed}<p class="fail" role="alert">{mailFailed}</p>{/if}
    {#if waiting.length}<p class="fail" role="alert">The mail passwords of {waiting.join(", ")} are not revoked yet. The platform tries again every 30 seconds.</p>{/if}
    {#if waitingFailed}<p class="fail" role="alert">{waitingFailed}</p>{/if}
    <div class="panel">
      {#if mail?.own}
        <p class="line"><Tile icon="mail" tone="ok" size={28} /><span><Tag mono>{mail.from}</Tag> from the cell's own mail server, straight to each receiver. Admins with a mail address hear when an app needs attention.</span></p>
      {:else if mail?.configured}
        <p class="line"><Tile icon="mail" tone="ok" size={28} /><span><Tag mono>{mail.from}</Tag> through {mail.host}:{mail.port}{mail.username ? ` as ${mail.username}` : ""}, {mail.tls ? "TLS" : "STARTTLS"}. Admins with a mail address hear when an app needs attention.</span></p>
      {:else}
        <p class="line"><Tile icon="mail" size={28} /><span>No mail server yet. Invites come back as links to hand over, and warnings stay in the console.</span></p>
      {/if}
      {#if mail?.ownServer}
        {#each mailStates(mail.ownServer) as m (m.key)}
          <p class="line"><Tile icon={m.icon} tone={m.tone} size={28} /><span>{m.text}{#if m.link}{" "}<a href={m.link.href} target="_blank" rel="noreferrer">{m.link.label}</a>{/if}</span></p>
        {/each}
        {#if mail.own}
          <details class="raw">
            <summary>DNS records</summary>
            {@render recordList(mail.ownServer.records, false)}
          </details>
        {:else}
          <ol class="mail-steps">
            <li>Ask your hosting provider to allow outgoing mail on port 25. Many block it for new servers until asked.</li>
            <li>Set the PTR record below at the hosting provider, in the server's network settings.</li>
            <li>Add the other records below in your DNS. Each shows Set once DNS answers with it.</li>
            <li>Press <em>Use the cell's own server</em>. The cell first checks that it reaches the mail server of a person's address outside the cell's domain, so one person needs such an address, and changes nothing if it does not.</li>
          </ol>
          {@render recordList(mail.ownServer.records, false)}
        {/if}
      {/if}
    </div>
  </section>

  <section class="sec" aria-labelledby="h-channels">
    <div class="sec-head">
      <h2 id="h-channels">Warning channels</h2>
      <span>apps or the cell that need attention, watchdogs and security events, also in chat, push and incident tools</span>
      <span class="end"><Button kind="outline" size="sm" onclick={() => { channelForm = { name: "", url: "" }; channelNote = null; }}>Add a channel</Button></span>
    </div>
    {#if channelNote && !channelForm}<p class="note" class:fail={channelNote.bad} role="status">{channelNote.text}</p>{/if}
    {#if channelsFailed}<p class="fail" role="alert">{channelsFailed}</p>{/if}
    {#if channels}
      <ul class="list">
        {#each channels as c (c.name)}
          <li>
            <div class="person row">
              <Logo keys={[c.service]} icon="alert" size={30} title={serviceName(c.service)} />
              <span class="who"><strong>{c.name}</strong><small>{serviceName(c.service)}</small></span>
              <span class="acts">
                {#if confirmChannel === c.name}
                  <Button kind="warn" size="sm" disabled={!!channelBusy} onclick={() => removeChannel(c.name)}>Remove</Button><Button kind="plain" size="sm" onclick={() => (confirmChannel = "")}>Keep</Button>
                {:else}
                  <Button kind="plain" size="sm" disabled={!!channelBusy} onclick={() => testChannel(c.name)}>{channelBusy === c.name ? "Sending" : "Send a test"}</Button>
                  <Button kind="plain" size="sm" onclick={() => (confirmChannel = c.name)}>Remove</Button>
                {/if}
              </span>
            </div>
          </li>
        {:else}
          <li class="empty">Warnings go by mail only. Add Slack, Teams, Discord, Telegram, ntfy, Matrix, PagerDuty or any webhook to have them there too.</li>
        {/each}
      </ul>
    {/if}
  </section>

  {#if mail?.ownServer}
  <section class="sec" aria-labelledby="h-mailboxes">
    <div class="sec-head">
      <h2 id="h-mailboxes">Mailboxes</h2>
      <span>{boxes ? `${boxes.mailboxes.length} on ${boxes.domain}` : "on the cell's domain"}</span>
      <span class="end">
        <Button kind="outline" size="sm" disabled={!boxes} onclick={openDomain}>Mail domain</Button>
        <Button kind="outline" size="sm" disabled={!boxes || !withoutBox.length} onclick={() => { addingBox = true; boxPerson = withoutBox[0]?.username ?? ""; boxError = ""; boxNote = null; }}>Add a mailbox</Button>
      </span>
    </div>
    {#if boxNote}<p class="note" class:fail={boxNote.bad} role="status">{boxNote.text}</p>{/if}
    {#if boxesFailed}<p class="fail" role="alert">{boxesFailed}</p>{/if}
    {#if boxes}
      <div class="panel">
        {#if mail?.ownServer}
          {@const own = mail.ownServer.domain !== mail.ownServer.cellDomain}
          <p class="line"><Tile icon="globe" tone={own ? "ok" : "neutral"} size={28} /><span>Addresses end in <Tag mono>@{boxes.domain}</Tag>{own ? ", the company's own domain." : ", the cell's domain. The company's own domain can take its place: Mail domain."}</span></p>
        {/if}
        <p class="line"><Tile icon="mail" tone={boxes.mailboxes.length ? "ok" : "neutral"} size={28} /><span>Mail apps sign in at <Tag mono>{boxes.host}</Tag> with the address and a mail password made here: IMAP on port {boxes.imapPort}, SMTP on port {boxes.smtpPort}, both with TLS.</span></p>
        {#each [{ at: "postmaster", to: boxes.adminMail.postmaster, why: "where other mail servers report problems; it stays on the cell, since certificate authorities send domain checks there", fix: "Give an admin a mailbox here." }, { at: "abuse", to: boxes.adminMail.abuse, why: "where others report spam and attacks", fix: `Give an admin a mailbox here, or a mail address outside ${boxes.domain}.` }] as l (l.at)}
          {#if l.to.length}
            <p class="line"><Tile icon="users" tone="ok" size={28} /><span>Mail to {l.at}@{boxes.domain}, {l.why}, goes to the admins: {#each l.to as a (a)}<Tag mono>{a}</Tag> {/each}</span></p>
          {:else}
            <p class="line"><Tile icon="users" tone="warn" size={28} /><span>Mail to {l.at}@{boxes.domain}, {l.why}, reaches nobody and is refused. {l.fix}</span></p>
          {/if}
        {/each}
      </div>
      <ul class="list">
        {#each boxes.mailboxes as m (m.name)}
          <li>
            <div class="person row">
              <Avatar name={m.description || m.name} size={30} />
              <span class="who"><strong>{m.description || m.name}</strong><small class="mono">{m.address}</small></span>
              <span class="in">
                {#if m.person === "locked"}<Tag tone="warn">Locked</Tag>{:else if m.person === "removed"}<Tag tone="warn">Person removed</Tag>{/if}
                <Tag>{m.passwords.length ? plural(m.passwords.length, "mail app") : "No mail app yet"}</Tag>
                <Tag>{bytes(m.used)}</Tag>
              </span>
              <span class="acts"><Button kind="plain" size="sm" onclick={() => openBox(m.name)}>Open</Button></span>
            </div>
          </li>
        {:else}
          <li class="empty">No mailbox yet. Add one for a person, and mail to their address lands there.</li>
        {/each}
      </ul>
    {/if}
  </section>
  {/if}

  <section class="sec" aria-labelledby="h-models">
    <div class="sec-head">
      <h2 id="h-models">Models</h2>
      <span>the providers every agent and app of the cell uses, in order</span>
      <span class="end">
        {#if models?.providers.length}<Button kind="plain" size="sm" onclick={editRouting}>Routing</Button>{/if}
        <Button kind="outline" size="sm" onclick={() => editProvider()}>{models?.providers.length ? "Add provider" : "Set up"}</Button>
      </span>
    </div>
    {#if modelsNote && !providerForm && !routingForm}<p class="note" class:fail={modelsNote.bad} role="status">{modelsNote.text}</p>{/if}
    {#if modelsFailed}<p class="fail" role="alert">{modelsFailed}</p>{/if}
    <div class="panel">
      {#if models?.configured}
        <p class="line"><Tile icon="spark" tone="agent" size={28} /><span><Tag mono>{models.model}</Tag> is the cell's model, for every agent and app; {models.providers.length > 1 ? "a provider that fails twice in a row pauses a minute and the next one serves it" : "add a second provider to take over while it fails"}. {models.tokensPerHour ? `At most ${tokens(models.tokensPerHour)} tokens an hour each.` : "No limit per hour."}</span></p>
      {:else if models?.pending}
        <p class="line"><Tile icon="spark" size={28} /><span><Tag mono>{models.model}</Tag> is starting in the model gateway. The switch runs in the background: agent tasks wait until it runs; app calls may reach the providers before, or fail, until then.</span></p>
      {:else}
        <p class="line"><Tile icon="spark" size={28} /><span>No model provider yet. Agent tasks wait until one is set.</span></p>
      {/if}
      {#if models?.providers.length}
        <ol class="chain" aria-label="Providers in order">
          {#each models.providers as p, i (p.name)}
            <li>
              <span class="rank mono" aria-hidden="true">{i + 1}</span>
              <span class="who"><strong class="mono">{p.provider === "cell" ? p.model : `${p.name}/${p.model}`}</strong><small>{p.name}, {where(p)}{i === 0 ? ", serves the cell's model" : `, takes over from ${models.providers[i - 1]?.name}`}</small></span>
              <span class="acts">
                <button type="button" class="step" disabled={i === 0 || savingModels} onclick={() => move(i, -1)} aria-label="Move {p.name} up" title="Earlier in the order"><Icon name="up" size={14} stroke={2} /></button>
                <button type="button" class="step" disabled={i === models.providers.length - 1 || savingModels} onclick={() => move(i, 1)} aria-label="Move {p.name} down" title="Later in the order"><Icon name="down" size={14} stroke={2} /></button>
                <Button kind="plain" size="sm" onclick={() => editProvider(p)}>Change</Button>
                <Button kind="plain" size="sm" disabled={savingModels} onclick={() => removeProvider(p.name)}>Remove</Button>
              </span>
            </li>
          {/each}
        </ol>
        <p class="hint">{#if models.longContext}A conversation past about 100,000 tokens goes to <span class="mono">{models.longContext.model}</span>, which takes {tokens(models.longContext.tokens)}.{:else}A conversation past about 100,000 tokens drops its oldest tool outputs; under Routing a model for long ones takes it instead.{/if} An agent or a task names another model as provider/model.</p>
      {/if}
      {#if usageFailed}<p class="fail" role="alert">{usageFailed}</p>{/if}
      {#if usage?.length}
        <ul class="usage" aria-label="Tokens per account since the gateway last started">
          {#each usage as a (a.account)}
            <li>
              <span class="acct">{accountName(a.account)}</span>
              <span class="bar" aria-hidden="true">
                <span class="tin" style:width="{(a.inputTokens / usageMax) * 100}%"></span><span class="tout" style:width="{(a.outputTokens / usageMax) * 100}%"></span>
              </span>
              <small class="mono">{tokens(a.inputTokens)} in, {tokens(a.outputTokens)} out</small>
            </li>
          {/each}
        </ul>
        <p class="hint">Tokens since the model gateway last started.</p>
      {/if}
    </div>
  </section>

  <section class="sec" aria-labelledby="h-cell-models">
    <div class="sec-head">
      <h2 id="h-cell-models">Models in the cell</h2>
      <span>open models the cell runs itself, for apps and agents that name them</span>
      <span class="end"><Button kind="outline" size="sm" onclick={() => editCellModel()}>Add a model</Button></span>
    </div>
    {#if cellNote && !cellForm}<p class="note" class:fail={cellNote.bad} role="status">{cellNote.text}</p>{/if}
    {#if cellModelsFailed}<p class="fail" role="alert">{cellModelsFailed}</p>{/if}
    {#if cellModels}
      <ul class="list">
        {#each cellModels as m (m.name)}
          <li>
            <div class="person row">
              <Tile icon="spark" tone={m.waiting ? "warn" : m.ready ? "ok" : "neutral"} size={30} />
              <span class="who"><strong class="mono">{m.model}</strong><small>{m.room ?? m.waiting ?? (m.replicas === 0 ? "stopped" : `${m.ready} of ${plural(m.replicas, "copy", "copies")} answering`)}</small></span>
              <span class="in">
                <Tag mono>{m.memory} each</Tag>
                <Tag>{usedBy(m).length ? `used by ${usedBy(m).join(", ")}` : "unused"}</Tag>
              </span>
              <span class="acts"><Button kind="plain" size="sm" onclick={() => editCellModel(m)}>Change</Button></span>
            </div>
          </li>
        {:else}
          <li class="empty">No model runs in the cell. Add one by its GGUF file; apps ask for it in needs.models as cell- and its name.</li>
        {/each}
      </ul>
      {#if room?.machines.length}
        <div class="room-box">
          <h3>Memory for copies</h3>
          <ModelRoom {room} />
        </div>
      {/if}
    {/if}
  </section>

  <section class="sec" aria-labelledby="h-model-keys">
    <div class="sec-head">
      <h2 id="h-model-keys">Keys from outside</h2>
      <span>for clients beyond the cell, such as an editor on a laptop</span>
      <span class="end"><Button kind="outline" size="sm" onclick={() => { keyName = ""; keyNote = null; }}>Make a key</Button></span>
    </div>
    {#if keyNote && keyName === null}<p class="note" class:fail={keyNote.bad} role="status">{keyNote.text}</p>{/if}
    {#if keyMade}
      {@const k = keyMade}
      <div class="token" role="status">
        <p><strong>Key for {k.name}</strong>, shown only now. {#if k.anthropicUrl}Anthropic clients take <span class="mono">{k.anthropicUrl}</span>, OpenAI-compatible ones <span class="mono">{k.openaiUrl}</span>.{/if}{" "}It reaches default, the cell's models as cell- and their name, and the provider's models, on the cell's provider key, {models?.tokensPerHour ? `at most ${tokens(models.tokensPerHour)} tokens an hour` : "without a token limit"}. A budget for it under Budget bounds what it spends a month.</p>
        <div class="copy">
          <code class="mono">{k.key}</code>
          <Button kind="outline" size="sm" onclick={() => copy(k.key)}>{copied || "Copy"}</Button>
          <Button kind="plain" size="sm" onclick={() => (keyMade = null)}>Done</Button>
        </div>
      </div>
    {/if}
    {#if modelKeysFailed}<p class="fail" role="alert">{modelKeysFailed}</p>{/if}
    {#if modelKeys}
      <ul class="list">
        {#each modelKeys as k (k.name)}
          <li>
            <div class="person row">
              <Tile icon="key" tone={k.stopped ? "warn" : "neutral"} size={30} />
              <span class="who"><strong>{k.name}</strong><small>made by {k.by} on {new Date(k.created).toLocaleDateString("en", { month: "long", day: "numeric" })}{#if k.stopped}; <span class="over">stopped at its budget: refused until next month or a higher budget</span>{/if}</small></span>
              <span class="acts">
                {#if confirmKey === k.name}
                  <Button kind="warn" size="sm" disabled={keyBusy} onclick={() => removeModelKey(k.name)}>Remove</Button><Button kind="plain" size="sm" onclick={() => (confirmKey = "")}>Keep</Button>
                {:else}
                  <Button kind="plain" size="sm" onclick={() => (confirmKey = k.name)}>Remove</Button>
                {/if}
              </span>
            </div>
          </li>
        {:else}
          <li class="empty">No key from outside. Each key calls the models on the cell's provider key, {models?.tokensPerHour ? `at most ${tokens(models.tokensPerHour)} tokens an hour` : "without a token limit"}, and within its budget when it has one.</li>
        {/each}
      </ul>
    {/if}
  </section>

  <section class="sec" aria-labelledby="h-budget">
    <div class="sec-head">
      <h2 id="h-budget">Budget</h2>
      <span>what agents, departments, apps and keys from outside may spend on models each month</span>
      <!-- Only from a loaded budget: an empty form would replace it. -->
      {#if budget}<span class="end"><Button kind="outline" size="sm" onclick={editBudget} disabled={savingBudget}>{bounded ? "Change" : "Set up"}</Button></span>{/if}
    </div>
    {#if budgetNote && !editingBudget}<p class="note" class:fail={budgetNote.bad} role="status">{budgetNote.text}</p>{/if}
    {#if budgetFailed}<p class="fail" role="alert">{budgetFailed}</p>{/if}
    {#if budget}
      {@const b = budget}
      <div class="panel">
        <p class="line">
          <Tile icon="pulse" tone={allReached || allNearly ? "warn" : "agent"} size={28} />
          <span>
            <strong class="mono">{money(b.spent.all)}</strong>
            {#if b.monthly > 0}of {money(b.monthly)} spent this month by all agents.{#if allReached}{" "}Reached: agent tasks wait until next month or a higher budget.{:else if allNearly}{" "}Nearly used.{/if}
            {:else}spent this month. {bounded ? "No budget for all agents together." : "No budget yet: agents spend without a bound."}{/if}
          </span>
        </p>
        {#if b.monthly > 0}
          <span class="bar total" aria-hidden="true"><span class="spend" class:reached={allReached || allNearly} style:width="{Math.min(1, b.spent.all / b.monthly) * 100}%"></span></span>
        {/if}
        {#if spendRows.length}
          <ul class="usage" aria-label="Spend per agent this month">
            {#each spendRows as r (r.name)}
              <li>
                <span class="acct">{r.name} agent</span>
                <span class="bar" aria-hidden="true"><span class="spend" class:reached={r.reached || r.nearly} style:width="{r.share * 100}%"></span></span>
                <small class="mono" class:over={r.reached || r.nearly}>{money(r.spent)}{r.cap ? ` of ${money(r.cap)}` : ""}{r.reached ? ", reached" : r.nearly ? ", nearly used" : ""}</small>
              </li>
            {/each}
          </ul>
        {/if}
        {#if departmentRows.length}
          <ul class="usage" aria-label="Spend on each department's tasks this month">
            {#each departmentRows as r (r.name)}
              <li>
                <span class="acct">{r.name} department</span>
                <span class="bar" aria-hidden="true"><span class="spend" class:reached={r.reached || r.nearly} style:width="{r.share * 100}%"></span></span>
                <small class="mono" class:over={r.reached || r.nearly}>{money(r.spent)}{r.cap ? ` of ${money(r.cap)}` : ""}{r.reached ? ", its tasks wait" : r.nearly ? ", nearly used" : ""}</small>
              </li>
            {/each}
          </ul>
        {/if}
        {#if appRows.length}
          <ul class="usage" aria-label="Spend per app this month">
            {#each appRows as r (r.name)}
              <li>
                <span class="acct">{r.name} app</span>
                <span class="bar" aria-hidden="true"><span class="spend" class:reached={r.reached || r.nearly} style:width="{r.share * 100}%"></span></span>
                <small class="mono" class:over={r.reached || r.nearly}>{money(r.spent)}{r.cap ? ` of ${money(r.cap)}` : ""}{r.reached ? ", stopped" : r.nearly ? ", nearly used" : ""}</small>
              </li>
            {/each}
          </ul>
        {/if}
        {#if keyRows.length}
          <ul class="usage" aria-label="Spend per key from outside this month">
            {#each keyRows as r (r.name)}
              <li>
                <span class="acct">{r.name} key</span>
                <span class="bar" aria-hidden="true"><span class="spend" class:reached={r.reached || r.nearly} style:width="{r.share * 100}%"></span></span>
                <small class="mono" class:over={r.reached || r.nearly}>{money(r.spent)}{r.cap ? ` of ${money(r.cap)}` : ""}{r.reached ? ", stopped" : r.nearly ? ", nearly used" : ""}</small>
              </li>
            {/each}
          </ul>
        {/if}
        {#if b.spent.unpriced.length}
          <p class={bounded ? "fail" : "hint"} role={bounded ? "alert" : undefined}>No price for {b.spent.unpriced.join(", ")}: its tokens are not counted{bounded ? ", so agents with a budget wait and keys with a budget stop until it has one" : ""}.</p>
        {/if}
        <p class="hint">Since {new Date(b.spent.since).toLocaleDateString("en", { month: "long", day: "numeric", timeZone: "UTC" })} (UTC), at the prices set now{price ? `: ${money(price.input)} in, ${money(price.output)} out per million tokens of ${models?.model}` : ""}.</p>
      </div>
    {/if}
  </section>

  {/if}

  {#if adding}
    <Drawer title="Add a person" subtitle="Without a first password the person gets an invite." onclose={() => (adding = false)}>
      <form class="form" onsubmit={addPerson}>
        {#if personNote?.bad}<p class="fail" role="alert">{personNote.text}</p>{/if}
        <label class="field">Username<input bind:value={person.username} required pattern="[a-z0-9][a-z0-9._\-]{'{1,62}'}" autocomplete="off" /></label>
        <label class="field">Name<input bind:value={person.name} required autocomplete="off" /></label>
        <label class="pick"><input type="checkbox" bind:checked={person.machine} />A script's machine account: signs in to the API with an app password, no second factor</label>
        {#if !person.machine}
          <label class="field">Email<input type="email" bind:value={person.email} autocomplete="off" /></label>
          <label class="field">First password<input type="password" bind:value={person.password} minlength={policy?.passwordMinLength} autocomplete="new-password" placeholder="empty: send an invite" /></label>
        {/if}
        <fieldset>
          <legend>Groups</legend>
          {#each teams as g (g.name)}
            <label class="pick"><input type="checkbox" bind:group={person.groups} value={g.name} />{g.name}</label>
          {/each}
        </fieldset>
        <div class="buttons"><Button type="submit" disabled={minting}>Add</Button><Button kind="plain" onclick={() => (adding = false)}>Cancel</Button></div>
      </form>
    </Drawer>
  {/if}

  {#if editing}
    <Drawer title={`Edit ${editing.name || editing.username}`} subtitle={`The username ${editing.username} stays. Invites go to the address on file.`} onclose={closeEdit}>
      <form class="form" onsubmit={savePerson}>
        {#if editError}<p class="fail" role="alert">{editError}</p>{/if}
        <label class="field">Name<input bind:value={edit.name} required autocomplete="off" /></label>
        <label class="field">Email<input type="email" bind:value={edit.email} autocomplete="off" placeholder="empty: invites show the link" /></label>
        <div class="buttons"><Button type="submit" disabled={minting}>Save</Button><Button kind="plain" onclick={closeEdit}>Cancel</Button></div>
      </form>
      {@const u = editing}
      {@const who = u.name || u.username}
      <section class="help" aria-labelledby="h-help">
        <h3 id="h-help">Account help</h3>
        {#if confirming === "lock"}
          <p class="ask">Lock {who}? They cannot sign in, and their sessions, app passwords{hasBox(u.username) ? ", mail passwords" : ""} and open invite end. Unlocking later does not bring the passwords back.</p>
          <div class="buttons"><Button kind="warn" size="sm" disabled={minting} onclick={() => help(u, "lock")}>Lock</Button><Button kind="plain" size="sm" onclick={() => (confirming = null)}>Keep</Button></div>
        {:else if confirming === "factor"}
          <p class="ask">Remove every second factor of {who}? Their password, app passwords and sessions end too, and the invite the cell makes next is the only way back in. With a second factor required, their next sign-in sets up a new one.</p>
          <div class="buttons"><Button kind="warn" size="sm" disabled={minting} onclick={() => help(u, "factor")}>Remove</Button><Button kind="plain" size="sm" onclick={() => (confirming = null)}>Keep</Button></div>
        {:else}
          <ul>
            <li><span><strong>Forgot the password</strong><small>An invite to set a new one: a link mailed, or a one-time password to hand over. It replaces an open invite.</small></span><Button kind="outline" size="sm" disabled={minting || !u.active} onclick={() => resetLink(u)}>Reset password</Button></li>
            <li><span><strong>Lost the second factor</strong><small>Removes their devices and ends the password, app passwords and sessions; an invite sets a new password.</small></span><Button kind="outline" size="sm" disabled={minting} onclick={() => (confirming = "factor")}>Reset second factor</Button></li>
            <li><span><strong>Signed in somewhere else</strong><small>Ends every session and app token the cell gave out. App passwords stay.</small></span><Button kind="outline" size="sm" disabled={minting} onclick={() => help(u, "sessions")}>Sign out everywhere</Button></li>
            {#if u.active}
              <li><span><strong>Left or not to be trusted</strong><small>Stops every sign-in until an admin unlocks the account.</small></span><Button kind="warn" size="sm" disabled={minting} onclick={() => (confirming = "lock")}>Lock</Button></li>
            {:else if u.deleteAt}
              <li><span><strong>Removed</strong><small>Locked, and deleted on {day(u.deleteAt)}. Restore lets them sign in again, in their groups; their old passwords stay revoked.</small></span><Button kind="outline" size="sm" disabled={minting} onclick={() => help(u, "unlock")}>Restore</Button></li>
            {:else}
              <li><span><strong>Locked</strong><small>Cannot sign in. Unlock to let them back in; send an invite after.</small></span><Button kind="outline" size="sm" disabled={minting} onclick={() => help(u, "unlock")}>Unlock</Button></li>
            {/if}
          </ul>
        {/if}
      </section>
    </Drawer>
  {/if}

  {#if creatingGroup}
    <Drawer title="New group" subtitle="Open it afterwards to add people." onclose={() => (creatingGroup = false)}>
      <form class="form" onsubmit={addGroup}>
        {#if groupNote?.bad}<p class="fail" role="alert">{groupNote.text}</p>{/if}
        <label class="field">Name<input bind:value={newGroup.name} placeholder="e.g. studio" pattern="[a-z0-9][a-z0-9._\-]{'{1,62}'}" required autocomplete="off" /><small>lowercase, digits, . _ -</small></label>
        <div class="field">Kind<span><Segmented label="Kind" options={KINDS} bind:value={newGroup.kind} /></span><small>{kindHint[newGroup.kind]}</small></div>
        {#if newGroup.kind === "team"}
          <label class="field">Department
            <select bind:value={newGroup.parent} required>
              <option value="" disabled>{departments.length ? "Pick one" : "No department yet"}</option>
              {#each departments as d (d.name)}<option value={d.name}>{d.name}</option>{/each}
            </select>
          </label>
        {/if}
        <div class="buttons"><Button type="submit">Add group</Button><Button kind="plain" onclick={() => (creatingGroup = false)}>Cancel</Button></div>
      </form>
    </Drawer>
  {/if}

  {#if ssoForm}
    {@const editing = ssoForm.editing}
    <Drawer title={editing ? `Edit ${ssoForm.title || editing}` : "Add a service"} subtitle={editing ? "Its client ID and secret stay." : "People sign in there with their cell account; the secret shows once, after you add it."} onclose={() => (ssoForm = null)}>
      <form class="form" onsubmit={saveSSO}>
        {#if ssoNote?.bad}<p class="fail" role="alert">{ssoNote.text}</p>{/if}
        {#if !editing}
          <label class="field">Name<input bind:value={ssoForm.name} placeholder="e.g. crm" pattern="[a-z]([a-z0-9\-]{'{0,38}'}[a-z0-9])?" required autocomplete="off" /><small>lowercase, digits, -; the client ID becomes cell-sso-{ssoForm.name || "name"}</small></label>
        {/if}
        <label class="field">Title<input bind:value={ssoForm.title} placeholder="e.g. CRM" autocomplete="off" /></label>
        <label class="field">Redirect addresses<textarea bind:value={ssoForm.uris} rows="3" required placeholder="https://crm.example.com/oidc/callback"></textarea><small>the callback the service names in its single sign-on settings, https, one per line</small></label>
        <fieldset>
          <legend>Who may sign in</legend>
          <label class="pick"><input type="checkbox" bind:checked={ssoForm.everyone} />Everyone with a cell account</label>
          {#if !ssoForm.everyone}
            {#each teams as g (g.name)}<label class="pick"><input type="checkbox" bind:group={ssoForm.groups} value={g.name} />{g.name}</label>{/each}
          {/if}
        </fieldset>
        <div class="buttons"><Button type="submit" disabled={ssoBusy || (!ssoForm.everyone && !ssoForm.groups.length)}>{editing ? "Save" : "Add"}</Button><Button kind="plain" onclick={() => (ssoForm = null)}>Cancel</Button></div>
      </form>
    </Drawer>
  {/if}

  {#if editingPolicy}
    <Drawer title="Sign-in rules" subtitle="For people. Agents and apps sign in with tokens of their own." onclose={() => { editingPolicy = false; policyNote = null; }}>
      <form class="form" onsubmit={savePolicy}>
        {#if policyNote?.bad}<p class="fail" role="alert">{policyNote.text}</p>{/if}
        <label class="pick"><input type="checkbox" bind:checked={policyForm.secondFactorRequired} />Everyone needs a second factor</label>
        <label class="field">Password length<input type="number" min="8" max="128" step="1" required bind:value={policyForm.passwordMinLength} /><small>characters at least, for every new password; passwords already set stay until they change</small></label>
        <div class="buttons">
          <Button type="submit" disabled={savingPolicy}>Save</Button>
          <Button kind="plain" onclick={() => { editingPolicy = false; policyNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if editingMail}
    <Drawer title="System mail" onclose={() => { editingMail = false; mailNote = null; }}>
      <form class="form" onsubmit={saveMail}>
        {#if mailNote?.bad}<p class="fail" role="alert">{mailNote.text}</p>{/if}
        <label class="field">Server<input bind:value={mailForm.host} required placeholder="smtp.example.com" autocomplete="off" /></label>
        <label class="field">Port<input type="number" min="1" max="65535" bind:value={mailForm.port} placeholder={mailForm.tls ? "465" : "587"} /></label>
        <label class="field">Sender<input type="email" bind:value={mailForm.from} required placeholder="cell@example.com" autocomplete="off" /></label>
        <label class="field">Login<input bind:value={mailForm.username} autocomplete="off" /></label>
        <label class="field">Password<input type="password" bind:value={mailForm.password} autocomplete="new-password" placeholder={mail?.configured && mailForm.username.trim() && mailForm.username.trim() === mail.username && mailForm.host.trim() === mail.host ? "empty keeps the password" : ""} /></label>
        <label class="pick"><input type="checkbox" bind:checked={mailForm.tls} />TLS from the start (port 465)</label>
        <div class="buttons">
          <Button type="submit" disabled={savingMail}>{savingMail ? "Checking the server" : "Check and save"}</Button>
          <Button kind="plain" onclick={() => { editingMail = false; mailNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if channelForm}
    <Drawer title="Warning channel" onclose={() => { channelForm = null; channelNote = null; }}>
      <form class="form" onsubmit={saveChannel}>
        {#if channelNote?.bad}<p class="fail" role="alert">{channelNote.text}</p>{/if}
        <label class="field">Name<input bind:value={channelForm.name} required pattern="[a-z]([a-z0-9-]{"{"}0,38{"}"}[a-z0-9])?" placeholder="ops-chat" autocomplete="off" /></label>
        <label class="field">Webhook or service URL<input bind:value={channelForm.url} required placeholder="https://hooks.slack.com/services/..." autocomplete="off" spellcheck="false" /></label>
        <dl class="hints">
          {#each channelHints as [who, how] (who)}
            <dt>{who}</dt><dd class:mono={how.includes("://")}>{how}</dd>
          {/each}
        </dl>
        <p class="hint">The URL holds the service's token: the cell keeps it as a secret and never shows it again.</p>
        <div class="buttons">
          <Button type="submit" disabled={!!channelBusy}>{channelBusy ? "Sending a test" : "Send a test and save"}</Button>
          <Button kind="plain" onclick={() => { channelForm = null; channelNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if providerForm}
    {@const f = providerForm}
    <Drawer title={f.known ? `Provider ${f.name}` : "Add a provider"} onclose={() => { providerForm = null; modelsNote = null; }}>
      <form class="form" onsubmit={saveProvider}>
        {#if modelsNote?.bad}<p class="fail" role="alert">{modelsNote.text}</p>{/if}
        <label class="field">Name<input class="mono" bind:value={f.name} disabled={f.known} required={f.provider !== "cell"} pattern={"[a-z]([a-z0-9\\-]{0,22}[a-z0-9])?"} placeholder={f.provider === "cell" ? "open" : f.provider} autocomplete="off" /><small>its models are name/model for agents, tasks and keys</small></label>
        <label class="field">Provider<select bind:value={f.provider}><option value="anthropic">Anthropic</option><option value="openai">OpenAI-compatible</option><option value="cell">Open model in the cell</option></select></label>
        {#if f.provider === "cell"}
          <p class="note">Runs an open model on the cell's own processors: no key, no provider, nothing leaves the cell. It answers slower than a provider, one task at a time, and its first start downloads 2.5 GB.</p>
        {:else}
          <label class="field">Address<input type="url" bind:value={f.baseUrl} required={f.provider === "openai"} placeholder={f.provider === "openai" ? "https://api.openai.com/v1" : "https://api.anthropic.com"} autocomplete="off" /></label>
          <label class="field">Model<input bind:value={f.model} required={f.provider === "openai"} placeholder={f.provider === "openai" ? "gpt-5" : "claude-opus-5-5"} autocomplete="off" /><small>the one it serves the cell's model with</small></label>
          <label class="field">Key<input type="password" bind:value={f.apiKey} autocomplete="new-password" placeholder={f.known ? "empty keeps the key" : ""} /></label>
        {/if}
        <div class="buttons">
          <Button type="submit" disabled={savingModels}>{f.provider === "cell" ? (savingModels ? "Saving" : "Save") : savingModels ? "Checking the key" : "Check and save"}</Button>
          <Button kind="plain" onclick={() => { providerForm = null; modelsNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if routingForm}
    {@const f = routingForm}
    <Drawer title="Routing" onclose={() => { routingForm = null; modelsNote = null; }}>
      <form class="form" onsubmit={saveRouting}>
        {#if modelsNote?.bad}<p class="fail" role="alert">{modelsNote.text}</p>{/if}
        <label class="field">Tokens per hour<input type="number" min="1" step="1" bind:value={f.tokensPerHour} placeholder="no limit" /><small>for each agent and app on its own</small></label>
        <label class="field">Model for long conversations<input class="mono" bind:value={f.longModel} list="long-models" placeholder="none: the oldest tool outputs drop" autocomplete="off" /><small>provider/model; takes an agent's conversation past about 100,000 tokens</small></label>
        <datalist id="long-models">{#each models?.providers ?? [] as p (p.name)}<option value={p.provider === "cell" ? p.model : `${p.name}/${p.model}`}></option>{/each}</datalist>
        {#if f.longModel.trim()}
          <label class="field">Tokens it takes<input type="number" min="1" step="1" bind:value={f.longTokens} required placeholder="1000000" /><small>its context window; the conversation is trimmed to it</small></label>
        {/if}
        <div class="buttons">
          <Button type="submit" disabled={savingModels}>{savingModels ? "Saving" : "Save"}</Button>
          <Button kind="plain" onclick={() => { routingForm = null; modelsNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if cellForm}
    {@const f = cellForm}
    <Drawer title={f.known ? `cell-${f.name}` : "Add a model"} subtitle="The cell downloads the file and serves it with llama.cpp. Nothing is refused for lack of hardware: a copy no machine can take waits and says why." onclose={() => (cellForm = null)}>
      <form class="form" onsubmit={saveCellModel}>
        {#if cellNote?.bad}<p class="fail" role="alert">{cellNote.text}</p>{/if}
        {#if !f.known}<label class="field">Name<input bind:value={f.name} required pattern="[a-z]([a-z0-9\-]{'{0,38}'}[a-z0-9])?" maxlength="40" autocomplete="off" placeholder="qwen" /><small>apps and agents ask for cell-{f.name || "<name>"}</small></label>{/if}
        <label class="field">GGUF file<input type="url" bind:value={f.file} required autocomplete="off" placeholder="https://huggingface.co/<repo>/resolve/<commit>/<file>.gguf" /><small>pinned to a commit</small></label>
        <label class="field">Memory per copy<input bind:value={f.memory} required autocomplete="off" placeholder="8Gi" /><small>for the file and its context</small></label>
        <label class="field">Copies<input type="number" min="0" step="1" bind:value={f.replicas} placeholder="1" /><small>each answers one request at a time; 0 stops it</small></label>
        {#if formRoom && (f.replicas ?? 1) > 0}
          <div class="field room-field">
            <span>Where a copy fits now</span>
            <ModelRoom room={formRoom} asked={f.replicas ?? 1} />
          </div>
        {/if}
        {#if !f.known}<label class="field">Storage<input bind:value={f.storage} autocomplete="off" placeholder="8Gi" /><small>room for the file; stays as made</small></label>{/if}
        <div class="buttons">
          <Button type="submit" disabled={savingCell}>{savingCell ? "Saving" : f.known ? "Save" : "Add"}</Button>
          <Button kind="plain" onclick={() => (cellForm = null)}>Cancel</Button>
        </div>
      </form>
      {#if f.known}
        {#if confirmRemove}
          <p class="note fail" role="alert">{cellFormUsers.length ? `${cellFormUsers.join(", ")} ask for it; their calls fail until they name another model.` : "No app or agent asks for it."} The downloaded file goes with it.</p>
          <div class="buttons"><Button kind="warn" size="sm" disabled={removingCell} onclick={removeCellModel}>Remove</Button><Button kind="plain" size="sm" onclick={() => (confirmRemove = false)}>Keep</Button></div>
        {:else}
          <div class="buttons"><Button kind="warn" size="sm" onclick={() => (confirmRemove = true)}>Remove the model</Button></div>
        {/if}
      {/if}
    </Drawer>
  {/if}

  {#if keyName !== null}
    <Drawer title="Make a key" subtitle="A client outside the cell calls its models with it. The cell keeps only its hash: copy it when it shows." onclose={() => (keyName = null)}>
      <form class="form" onsubmit={addModelKey}>
        {#if keyNote?.bad}<p class="fail" role="alert">{keyNote.text}</p>{/if}
        <label class="field">What it is for<input bind:value={keyName} required pattern="[a-z]([a-z0-9\-]{'{0,38}'}[a-z0-9])?" maxlength="40" autocomplete="off" placeholder="laptop" /><small>its tokens show as {keyName || "<name>"} key</small></label>
        <div class="buttons">
          <Button type="submit" disabled={keyBusy}>{keyBusy ? "Making" : "Make"}</Button>
          <Button kind="plain" onclick={() => (keyName = null)}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if editingBudget}
    <Drawer title="Budget" subtitle="Per calendar month (UTC). An agent that reaches its budget, or the one of all, ends its task; new tasks wait. An app or a key from outside at its budget is refused within a minute." onclose={() => { editingBudget = false; budgetNote = null; }}>
      <form class="form" onsubmit={saveBudget}>
        {#if budgetNote?.bad}<p class="fail" role="alert">{budgetNote.text}</p>{/if}
        <label class="field">Currency<input bind:value={budgetForm.currency} required minlength="3" maxlength="3" autocomplete="off" /></label>
        <label class="field">All agents together<input type="number" min="0" step="0.01" bind:value={budgetForm.monthly} placeholder="no bound" /><small>a month; the agents' own budgets share it</small></label>
        {#each budgetAgents as name (name)}
          <label class="field">{name} agent<input type="number" min="0" step="0.01" bind:value={budgetForm.agents[name]} placeholder="no budget of its own" /></label>
        {/each}
        {#each budgetDepartments as name (name)}
          <label class="field">{name} department<input type="number" min="0" step="0.01" bind:value={budgetForm.departments[name]} placeholder="no budget" /><small>a month for agents' work on tasks of its people and its teams</small></label>
        {/each}
        {#each budgetApps as name (name)}
          <label class="field">{name} app<input type="number" min="0" step="0.01" bind:value={budgetForm.apps[name]} placeholder="no budget" /><small>a month for its own model calls, apart from the agents' budget</small></label>
        {/each}
        {#each budgetKeys as name (name)}
          <label class="field">{name} key<input type="number" min="0" step="0.01" bind:value={budgetForm.keys[name]} placeholder="no budget" /><small>a month, apart from the agents' budget</small></label>
        {/each}
        {#each Object.entries(budgetForm.prices) as [m, p] (m)}
          <!-- Used tokens without a price stop all agents only under the budget of all. -->
          {@const needed = !basePriced(m) && (boundModels.has(m) || (!!budgetForm.monthly && !!budget?.spent.unpriced.includes(m)))}
          <fieldset class="prices">
            <legend>Price of {m}, per million tokens{m === models?.model ? " (in use)" : ""}</legend>
            <label class="field">Input<input type="number" min="0" step="0.001" bind:value={p.input} required={needed || p.output != null} /></label>
            <label class="field">Output<input type="number" min="0" step="0.001" bind:value={p.output} required={needed || p.input != null} /></label>
            {#if prefilled.includes(m)}<small>filled from the price list of this release; check it against your provider</small>
            {:else if m === models?.model}<small>from the provider's price list; cache reads count at the full input price</small>{/if}
          </fieldset>
        {/each}
        <div class="add-price">
          <label class="field">Another model<input bind:value={newModel} placeholder="as the provider names it" autocomplete="off" onkeydown={(e) => { if (e.key === "Enter") { e.preventDefault(); addPrice(); } }} /><small>price it before the cell switches to it</small></label>
          <Button kind="outline" onclick={addPrice} disabled={!newModel.trim()}>Add a price</Button>
        </div>
        <div class="buttons">
          <Button type="submit" disabled={savingBudget}>Save</Button>
          <Button kind="plain" onclick={() => { editingBudget = false; budgetNote = null; }}>Cancel</Button>
        </div>
      </form>
    </Drawer>
  {/if}

  {#if domainOpen && mail?.ownServer}
    {@const cur = mail.ownServer}
    <Drawer title="Mail domain" subtitle={`Mailboxes and the cell's sender are on @${cur.domain}. The server keeps its name ${cur.host}.`} onclose={() => (domainOpen = false)}>
      <form class="form" onsubmit={checkDomain}>
        {#if domainError}<p class="fail" role="alert">{domainError}</p>{/if}
        <label class="field">The company's domain
          <input bind:value={domainName} placeholder="example.com" autocomplete="off" spellcheck="false" required />
        </label>
        <div class="buttons">
          <Button type="submit" kind="outline" disabled={domainBusy}>{domainBusy && !domainPreview ? "Looking up" : "Check DNS"}</Button>
          {#if cur.domain !== cur.cellDomain}<Button kind="plain" disabled={domainBusy} onclick={() => switchDomain("")}>Back to {cur.cellDomain}</Button>{/if}
        </div>
      </form>
      {#if domainPreview}
        {@const p = domainPreview}
        {@const missing = p.records.filter((r) => !r.set).length}
        <section class="help" aria-labelledby="h-domain-check">
          <h3 id="h-domain-check">{p.domain}</h3>
          <p class="line"><Tile icon={p.proven ? "check" : "key"} tone={p.proven ? "ok" : "warn"} size={28} /><span>{p.proven ? `${p.domain} is proven yours: DNS answers with its DKIM key, so receivers trust mail from it.` : `Add the DKIM record below first. It proves ${p.domain} is yours and lets receivers trust mail from it.`}</span></p>
          <p class="line"><Tile icon="mail" tone={missing ? "warn" : "ok"} size={28} /><span>{missing ? `${missing} of ${p.records.length} records still missing. If ${p.domain} has an SPF record already, add the address to it instead of a second one. Set MX last: until then mail to ${p.domain} still goes to its current provider.` : "Every record answers: mail from and to the domain runs through the cell."}</span></p>
          {@render recordList(p.records, true)}
          {#if p.taken?.length}<p class="line"><Tile icon="alert" tone="warn" size={28} /><span>The cell would put the mail to {p.taken.join(", ")} into another person's mailbox. Give them another address or their own mailbox first.</span></p>{/if}
          {#if p.missing?.length}<p class="line"><Tile icon="users" tone="warn" size={28} /><span>No mailbox here yet for {p.missing.join(", ")}: once the cell takes {p.domain}, the mail it sends them bounces. Add their mailboxes first.</span></p>{/if}
          {#if p.domain !== cur.domain}
            <p class="ask">Switch to {p.domain}? Every mailbox and the cell's sender move to @{p.domain}. Mail apps then sign in with the new address, and mail to @{cur.domain} is no longer taken.</p>
            <div class="buttons"><Button disabled={domainBusy || !p.proven || !!p.taken?.length} onclick={() => switchDomain(p.domain)}>Switch to {p.domain}</Button></div>
          {/if}
        </section>
      {/if}
    </Drawer>
  {/if}

  {#if addingBox && boxes}
    <Drawer title="Add a mailbox" subtitle={`The address is the person's username at ${boxes.domain}.`} onclose={() => (addingBox = false)}>
      <form class="form" onsubmit={addBox}>
        {#if boxError}<p class="fail" role="alert">{boxError}</p>{/if}
        <label class="field">Person
          <select bind:value={boxPerson} required>
            {#each withoutBox as u (u.username)}<option value={u.username}>{u.name || u.username}, {u.username}@{boxes.domain}</option>{/each}
          </select>
        </label>
        <div class="buttons"><Button type="submit" disabled={boxBusy}>Add</Button><Button kind="plain" onclick={() => (addingBox = false)}>Cancel</Button></div>
      </form>
    </Drawer>
  {/if}

  {#if box}
    {@const m = box}
    <Drawer title={m.address} subtitle={`${m.description || m.name}, ${bytes(m.used)} of mail`} onclose={closeBox}>
      {#if boxError}<p class="fail" role="alert">{boxError}</p>{/if}
      {#if secret}
        <div class="token" role="status">
          <p><strong>Mail password for {secret.description}</strong>, shown only now. In the mail app: login {m.address} with this password, server {boxes?.host}, IMAP port {boxes?.imapPort} and SMTP port {boxes?.smtpPort}, both with TLS.</p>
          <div class="copy">
            <code class="mono">{secret.value}</code>
            <Button kind="outline" size="sm" onclick={() => copy(secret!.value)}>{copied || "Copy"}</Button>
            <Button kind="plain" size="sm" onclick={() => (secret = null)}>Done</Button>
          </div>
        </div>
      {/if}
      {#if m.person === "active"}
        <form class="form" onsubmit={addMailPassword}>
          <label class="field">New mail password<input bind:value={passwordFor} required maxlength="100" placeholder="where it is used, e.g. Phone" autocomplete="off" /><small>one for each device, so one can go without the others</small></label>
          <div class="buttons"><Button type="submit" disabled={boxBusy}>Make a password</Button></div>
        </form>
      {:else}
        <p class="hint">{m.person === "locked" ? `${m.description || m.name} is locked: no mail password until an admin unlocks them.` : "The person is removed. Their mail stays here until the mailbox is removed."}</p>
      {/if}
      <section class="help" aria-labelledby="h-mail-passwords">
        <h3 id="h-mail-passwords">Mail apps</h3>
        <ul>
          {#each m.passwords as p (p.id)}
            <li><span><strong>{p.description}</strong><small>password made {new Date(p.created).toLocaleDateString()}</small></span><Button kind="outline" size="sm" disabled={boxBusy} onclick={() => removeMailPassword(p.id)}>Remove</Button></li>
          {:else}
            <li><span><small>None yet: mail arrives, but no mail app can read it.</small></span></li>
          {/each}
        </ul>
      </section>
      <section class="help" aria-labelledby="h-mailbox-remove">
        <h3 id="h-mailbox-remove">Remove the mailbox</h3>
        {#if removingBox}
          <p class="ask">Remove {m.address} and every mail in it? This cannot be undone, and mail to it bounces.</p>
          <div class="buttons"><Button kind="warn" size="sm" disabled={boxBusy} onclick={removeBox}>Remove</Button><Button kind="plain" size="sm" onclick={() => (removingBox = false)}>Keep</Button></div>
        {:else}
          <ul><li><span><strong>{bytes(m.used)} of mail</strong><small>Gone for good with the mailbox.</small></span><Button kind="warn" size="sm" disabled={boxBusy} onclick={() => (removingBox = true)}>Remove</Button></li></ul>
        {/if}
      </section>
    </Drawer>
  {/if}

  {#if current && admin}
    {#key current.name}
    <GroupDrawer
      group={current}
      {people}
      apps={(byGroup.get(current.name) ?? []).map(title)}
      inherited={inherited(current).map(title)}
      departments={departments.map((d) => d.name).filter((d) => d !== current.name)}
      teams={teamsOf(current)}
      onclose={() => onnavigate("/organization")}
      onchange={(g) => {
        // The save's answer counts at once, even if the reload fails.
        if (g) groups = replaced(groups, g);
        load();
      }}
    />
    {/key}
  {/if}
{:else if !failed}
  <p class="empty plain">Reading the organization</p>
{/if}

<style>
  .empty.plain {
    padding: 0;
  }
  .room-box {
    margin-top: 14px;
    padding: 14px 16px;
    border: 1px solid var(--color-hairline);
    border-radius: var(--radius-control);
  }
  .room-box h3 {
    margin: 0 0 10px;
    font-size: 12px;
    font-weight: 500;
    color: var(--color-muted);
  }
  .room-field {
    display: grid;
    gap: 8px;
  }
  .room-field > span {
    font-size: 12.5px;
    color: var(--color-text);
  }
  .note {
    margin: 0 0 12px;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-ok-tile);
    color: var(--color-ink);
  }
  .note.fail {
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
  .who {
    flex: 1;
    min-width: 0;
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
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .person,
  .group,
  .agent,
  .finding {
    display: flex;
    align-items: center;
    gap: 14px;
    padding: 12px 20px;
  }
  .in,
  .apps,
  .faces {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
  }
  .in {
    flex: 0 1 auto;
    justify-content: flex-end;
  }
  /* A long list of names moves below the text instead of squeezing it. */
  .finding {
    flex-wrap: wrap;
  }
  .finding .who {
    flex-basis: 16rem;
  }
  .acts {
    flex: none;
    display: flex;
    align-items: center;
    gap: 2px;
  }
  .acts small {
    margin-right: 8px;
    color: var(--color-warn-text);
  }
  .result {
    padding: 0 20px 14px 64px;
  }
  .token {
    margin: 0 0 12px;
    padding: 14px 16px;
    border-radius: var(--radius-box);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
  }
  .result .token {
    margin: 0;
  }
  .token p {
    margin: 0;
    color: var(--color-text);
  }
  .token strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .copy {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    margin-top: 10px;
  }
  .copy .cred {
    flex: 0 0 96px;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .copy code {
    flex: 1 1 260px;
    min-width: 0;
    padding: 8px 12px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 12.5px;
    overflow-wrap: anywhere;
    user-select: all;
  }
  .group .faces {
    flex: 0 0 140px;
    gap: 0;
  }
  .group .faces > :global(*) + :global(*) {
    margin-left: -6px;
  }
  .group .faces small,
  .apps small {
    margin-left: 8px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .group .apps {
    flex: 0 1 280px;
    justify-content: flex-end;
  }
  /* A team sits under its department. */
  .sub .group {
    padding-left: 56px;
  }
  /* An app a team gets from its department. */
  .from {
    display: inline-flex;
    opacity: 0.5;
  }
  .hints {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 6px 14px;
    margin: 0;
    font-size: 12.5px;
  }
  .hints dt {
    color: var(--muted);
  }
  .hints dd {
    margin: 0;
    overflow-wrap: anywhere;
  }
  .panel {
    padding: 18px 20px;
    border-radius: var(--radius-panel);
    background: var(--color-surface-2);
    border: 1px solid var(--color-line);
  }
  .line {
    display: flex;
    align-items: flex-start;
    gap: 12px;
    margin: 0;
    color: var(--color-text);
  }
  .line > span {
    padding-top: 3px;
  }
  .hint {
    margin: 14px 0 0;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .raw {
    margin-top: 12px;
  }
  .raw summary {
    cursor: pointer;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .mail-steps {
    margin: 16px 0 0;
    padding-left: 20px;
    color: var(--color-text);
  }
  .mail-steps li + li {
    margin-top: 4px;
  }
  .records {
    margin: 14px 0 0;
    padding: 0;
    list-style: none;
    border-top: 1px solid var(--color-hairline);
  }
  .records li {
    display: grid;
    grid-template-columns: 76px 56px minmax(0, 1fr) minmax(0, 2fr);
    align-items: center;
    gap: 12px;
    padding: 8px 0;
    border-bottom: 1px solid var(--color-hairline);
    font-size: 12.5px;
  }
  .records code {
    overflow-wrap: anywhere;
  }
  .records .value {
    color: var(--color-text);
  }
  /* In a drawer the value goes under the name. */
  .records.narrow li {
    display: grid;
    grid-template-columns: 64px 40px minmax(0, 1fr);
    row-gap: 2px;
  }
  .records.narrow .value {
    grid-column: 3;
  }
  /* The providers in their order: a rank, the model, and moves. */
  .chain {
    margin: 16px 0 0;
    padding: 0;
    list-style: none;
    border-top: 1px solid var(--color-hairline);
  }
  .chain li {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 10px 0;
    border-bottom: 1px solid var(--color-hairline);
  }
  .rank {
    flex: none;
    display: grid;
    place-items: center;
    width: 22px;
    height: 22px;
    border-radius: 50%;
    border: 1px solid var(--color-line);
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .chain li:first-child .rank {
    border-color: var(--color-agent);
    color: var(--color-ink);
  }
  .step {
    display: grid;
    place-items: center;
    width: 26px;
    height: 26px;
    border: 0;
    border-radius: var(--radius-control);
    background: none;
    color: var(--color-muted);
    cursor: pointer;
  }
  .step:hover:not(:disabled) {
    background: var(--color-surface-2);
    color: var(--color-ink);
  }
  .step:disabled {
    opacity: 0.35;
    cursor: default;
  }
  .usage {
    display: grid;
    gap: 10px;
    margin: 18px 0 0;
    padding: 0;
    list-style: none;
  }
  .usage li {
    display: grid;
    grid-template-columns: 160px minmax(0, 1fr) auto;
    align-items: center;
    gap: 14px;
    font-size: 13px;
  }
  .acct {
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
  }
  .bar {
    display: flex;
    height: 6px;
    border-radius: 3px;
    background: var(--color-track);
    overflow: hidden;
  }
  .tin {
    background: var(--color-agent);
  }
  .tout {
    background: var(--color-agent-edge);
  }
  .usage small {
    font-size: 12px;
    color: var(--color-muted);
  }
  .bar.total {
    height: 8px;
    margin: 14px 0 0 40px;
  }
  .spend {
    background: var(--color-agent);
  }
  .spend.reached {
    background: var(--color-warn);
  }
  .usage small.over,
  .who .over {
    color: var(--color-warn-text);
  }
  .prices {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px 16px;
  }
  .prices legend,
  .prices small {
    grid-column: 1 / -1;
  }
  .add-price {
    display: grid;
    grid-template-columns: 1fr auto;
    gap: 12px;
    align-items: center;
  }
  .form {
    display: grid;
    gap: 16px;
  }
  .field small {
    color: var(--color-muted);
  }
  fieldset {
    display: flex;
    flex-wrap: wrap;
    gap: 8px 16px;
    margin: 0;
    padding: 12px 14px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-control);
  }
  legend {
    padding: 0 4px;
    font-size: 13px;
    color: var(--color-text);
  }
  .pick {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 13.5px;
  }
  .buttons {
    display: flex;
    gap: 8px;
    margin-top: 4px;
  }
  .help {
    margin-top: 28px;
    padding-top: 20px;
    border-top: 1px solid var(--color-line);
  }
  .help h3 {
    margin: 0 0 12px;
    font-size: 14px;
    font-weight: 600;
  }
  .help ul {
    display: grid;
    gap: 14px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .help li {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .help li > span {
    flex: 1;
    min-width: 0;
  }
  .help strong,
  .help small {
    display: block;
  }
  .help strong {
    font-weight: 500;
    font-size: 13.5px;
  }
  .help small {
    font-size: 12.5px;
    color: var(--color-text);
  }
  .help .ask {
    margin: 0 0 8px;
    color: var(--color-warn-text);
  }
  @media (max-width: 860px) {
    .person {
      flex-wrap: wrap;
    }
    .in {
      justify-content: flex-start;
    }
    .acts {
      flex-basis: 100%;
      flex-wrap: wrap;
      margin-left: 30px;
    }
    .result {
      padding-left: 20px;
    }
    .group {
      flex-wrap: wrap;
    }
    .group .faces {
      flex-basis: auto;
    }
    .records li {
      grid-template-columns: 76px 1fr;
    }
    .records .name,
    .records .value {
      grid-column: 1 / -1;
    }
    .usage li {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .usage .bar {
      grid-column: 1 / -1;
      grid-row: 2;
    }
  }
  /* Phones: the name takes its own line, chips and actions go below it. */
  @media (max-width: 720px) {
    .person,
    .group,
    .finding {
      display: grid;
      grid-template-columns: auto minmax(0, 1fr);
      align-items: start;
      gap: 8px 12px;
    }
    .person > :global(:first-child),
    .group > :global(:first-child),
    .finding > :global(:first-child) {
      grid-column: 1;
      grid-row: 1;
    }
    .who {
      grid-column: 2;
      grid-row: 1;
      align-self: center;
    }
    .in,
    .acts,
    .group .faces,
    .group .apps {
      grid-column: 2;
      justify-content: flex-start;
      margin-left: 0;
    }
    .faces:empty {
      display: none;
    }
    .acts {
      grid-column: 1 / -1;
      flex-wrap: wrap;
      gap: 4px 2px;
      margin-left: -10px;
    }
    .acts small {
      flex-basis: 100%;
      margin: 0 0 4px 10px;
    }
    .acts :global(button),
    .acts :global(a) {
      min-height: 32px;
    }
    .sub .group {
      padding-left: 32px;
    }
    .records li {
      grid-template-columns: auto minmax(0, 1fr);
      gap: 4px 12px;
    }
    .help li {
      flex-wrap: wrap;
    }
    .help li > span {
      flex-basis: 100%;
    }
    .buttons {
      flex-wrap: wrap;
    }
  }
</style>
