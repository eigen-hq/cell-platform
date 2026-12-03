# Backlog

All features in one list, without phases (E-37). The order within an area follows the dependencies.

"Learned from" names the project a row takes its design from: we compared our features with leading projects (2026-12-02) and kept only what they do better and what fits.

## Direction (E-78)

An agentic operations platform for any software. It runs the apps of a company, and it gives agents one shared brain over them: context collected in the platform where it can be, MCP tools of the apps where it cannot, each agent getting what its permissions allow. Model access is a core part and provider-agnostic. The work happens in the office UI, an app of the cell like any other: everything it gets from the platform, every app can get.

Every feature is thought through to how it is used in the end: by IT in the console, by staff in the office UI and in the apps' own clients, by agents through the API.

## The boundary

- **Platform and console: technical operation.** Run, monitor, back up, check and approve apps. Here IT sees what happens in the cell and decides everything that applies to more than one person.
- **Office UI: the work.** All employees use the apps there, request new ones, ask for features and try them out for themselves first. The office UI lives in separate repos.
- **The seam:** requests from the office UI arrive through the platform API. What affects only one person runs restricted, without approval. What applies to everyone goes through the approval by IT in the console. The platform enforces which app may see which data.

Status:

- **running**: logic and UI are there (`status.md`)
- **API running**: the logic is there (platform API); the UI is still missing
- **open**: logic and UI are built together, once the feature is next

What the console shows comes from the API. Without an endpoint there is no UI, not even one with sample data.

## Platform and console

### Foundation

| Feature | Status | Depends on |
|---|---|---|
| Console in the browser, login through the identity service | running | |
| Overview: state of the cell, open approvals, latest events | running | |
| Live events | running (overview) | |
| Light and dark tone | running | |
| First setup of a new cell | open | |
| Platform database: one Postgres (`cell-db`) for records that are not desired state (task conversations, model usage, later memory and the context index); only the API reaches it, except own apps writing to the context index; backed up like an app's database, restored by `make dr-test`; after a restore, conversations whose header is gone come back read-only and no run resumes, and the test proves that no finished change runs again; today's tasks move in once | built: `cell-db` with the transcripts of tasks (E-98); backup, `make dr-test`, model usage and the move of today's tasks open | |
| Platform database survives an outage: on a cell with two or more machines, `cell-db` runs a standby on another machine with automatic failover, so a lost Postgres pod or machine does not stop changes through the API (each change writes its audit row first); one machine keeps one instance; the API reconnects without a restart; a test kills the primary and a change succeeds afterwards; later, only if outages show up: audit rows held in Kubernetes while the database is down | open | Platform database |
| Several API pods: the locks for departments, teams and the login policy move into the platform database; today each holds for one process, which is why the API updates with Recreate | open | Platform database |

### Approvals

| Feature | Status | Depends on |
|---|---|---|
| Approve and reject changes | running | |
| Approve requests from the office UI (new app, feature for everyone) | open | Requests API |
| See before approval which data and permissions an app gets | from the manifest built (E-222); open: data it reads from other apps | Data access per app |
| Improve changes, preview, undo with one call | open | |
| Four-eyes principle | open | O-12 |
| Checks on a change: a change names the checks that prove it worked (from a fixed catalog with parameters, each with its data source: healthy, processor or memory below or above a value and no restarts first, response time with the probes, a log line gone once logs are kept), editable before approval; a result is passed, failed or inconclusive, and inconclusive never counts as passed; each kind of change says which rollback it has, and data a rollback would lose is shown before approval; the operator runs the checks in a verify window (rollback where the kind has one) and a watch window (task reopens, IT is warned; a change without a task gets a diagnosis task), keeps their state across restarts, and writes a receipt with before and after | first slice built (E-108): memory below, processor below and no restarts on install, update and restart, verify window of 15 minutes (fails the change, an update rolls back), watch up to 7 days (a diagnosis task), results with peak and before, in the console and as the task page's Verify and Watch; open: editing before approval, response time and log kinds, data a rollback would lose; task reopening and IT warned came with E-109 | Metrics, availability and response times per app |
| Try on a copy: before it proposes a risky change, an agent applies it to a restored copy of the app and runs the checks there | open | Restore as a copy, checks on a change |
| Approval policy: what the platform can undo applies itself, a person decides the rest (E-95) | updates and restarts built (E-205); open: installs from the catalog | Autonomy levels |
| Update policy: a time window, an opt-out per app, no update when the backup before it fails. Learned from: Cloudron | open | O-09 |
| Roles in the console: managers approve for their department, auditors read only | built | E-119 |
| Managers see the details of decided and finished changes of their departments; today these are redacted for them as for viewers | open | Roles in the console |

### Apps in operation

| Feature | Status | Depends on |
|---|---|---|
| Installed apps with state, version, address | running | |
| Install by IT: catalog, own manifest | running | |
| Default set: apps a new cell starts with (among them parts of the office UI), installed and updated like any catalog app | open | First setup |
| Own domain per app (e.g. the office UI on `eigen-office.com`): DNS check, certificate, login redirects and the app's base URL follow the domain; the cell address stays as a fallback | open | |
| Own clients per app (mobile, desktop, CLI): the manifest declares them, each gets its own login client (public, PKCE) and reaches the app on its domain | open | Own domain per app |
| Model access for apps: an app declares it in the manifest and gets the cell's model gateway with its own key and budget, no provider key in the app | running (E-81, verified on the test cell 2026-11-27) | Model gateway |
| Packaging of an open-source project by an agent (Compose) | running | Helm charts: O-15 |
| Update and remove | running (update by hand; update policy: O-09) | O-09 |
| Enforce data access per app: which people, which data | open | |
| Reachability per app (public, behind login, company network only) | open | O-05 |
| Support tiers (built-in, integrated, generic, custom-built, adapted) | open | |
| Services of the cell (login, ingress, databases, storage, tool gateway, system mail) | open | |
| Apps of several containers: the other services of a Compose file (worker, scheduler, web server in front) in the app's pod, packaged by the agent | built, unit-tested (E-112); waits for the daily run | |
| A cache of the app's own (Valkey, memory only) | built, unit-tested (E-111); waits for the daily run | |
| Outbound ports other than HTTP for apps: an app reaches the internet only on TCP 80 and 443 today (`appEgress`); declared outbound ports (SMTP 587, IMAP 993, STUN over UDP), approved by a person | open | |
| Grow a volume or database of an app; a rollback cannot shrink one, so growing is a one-way change a person approves | open | Approval policy |
| Probes per container from the manifest (start, ready, live) for apps that answer slowly or not on HTTP | open | |
| The packer reads Helm charts too, not only Compose files | open | O-15 |
| Technical actions in an app by an agent (e.g. set up in authentik) | open | O-14, O-18 |

### Building blocks (E-230)

Infrastructure the cell runs for apps, agents and outside clients, so nobody operates it themselves: one contract per block (credentials per client, health, update with rollback, backup when it holds data, change log); a new block is installed when its first client needs it. The platform limits nothing: a block serves one app or many and runs once or several times; it shows what a block needs and how full the machines are. Postgres per app and the cache are built; models are under Models. New blocks come in the order apps need them.

| Feature | Status | Depends on |
|---|---|---|
| Outside clients for a block: another server, a laptop or a BI tool reaches a database or a queue on a port of the cell's address (E-214) with credentials of its own, over TLS, in the mesh by default, public only when a person approves | open; models: built (E-231) | |
| Blocks of the cell on their own: a database (later a queue) without an app, with its own backups, updates and change log; any number of apps bind it by name in `needs` (two apps share one database), outside clients by their credentials | open | Outside clients for a block |
| Further databases for apps (MariaDB, MySQL) | open | |
| Object storage for apps (S3, a bucket of their own) | open | |
| Message queue for apps (AMQP, or the protocol the first app that needs one speaks) | open | |
| Event streaming for apps (the Kafka protocol) | open | |
| Port ranges for apps (WebRTC media over many ports): a TURN relay of the cell that apps declare (`needs.turn`, like `needs.cache`) instead of opening ranges; it also replaces an app's own TURN on UDP 3478, which the mesh holds | open | |
| Mail for apps: an SMTP login of the app's own with the sender bound to the app, never the cell's credential or an open relay | decided (E-113), open | System mail |

### Adapted apps, technical side

What is wanted and tried out happens in the office UI; the platform builds, operates and approves.

| Feature | Status | Depends on |
|---|---|---|
| Deploys: one box for every way in (Git link, image, Compose file, manifest, catalog name, upload), stages the API owns (Queued, Reading, Understood, Build, Start, Check, Ready, waiting for you or for approval, Failed, Cancelled), cancel and retry (E-186) | built, unit-tested (E-186); waits for the test on the cell | |
| Sources and detection: a Git repo fetched in a constrained Job into the cell's registry, detection by rules that never run project code, one plain question where the rules cannot decide (E-187) | built, unit-tested (E-187); waits for the test on the cell | Deploys |
| Build pipeline: registry and builder in the cell, builds as Jobs without credentials in the build step, images by digest (E-188) | built, unit-tested (E-188); waits for the test on the cell | Sources |
| Personal apps, gate 1: one owner, only the owner reaches it, no Helm, MCP, groups, models or backups, fresh namespace, the API decides as `policy:personal` (E-189, E-190) | built, unit-tested (E-189, E-190); waits for the test on the cell | Deploys |
| Expiry of personal apps: 14 days without the owner opening it, warned at day 10, opening it resets the clock (E-192) | built, unit-tested (E-192); waits for the test on the cell | Personal apps, gate 1 |
| Share with the company: a new install of the tested image, approved by an admin (E-193) | built, unit-tested (E-193); waits for the test on the cell | Personal apps, gate 1 |
| Credentials the person enters for a deploy, write-only (E-103, E-199) | built, unit-tested (E-199); waits for the test on the cell | Deploys |
| The packer for every input: reads the source, writes the manifest of the deploy, tries it as a personal app within 5 attempts (E-187) | built, unit-tested (E-187); waits for the test on the cell | Deploys, build pipeline |
| Placement and preflight: an image's platforms decide where it runs; capacity checked before a start | open | Deploys |
| Updates from source: a new commit rebuilds; a personal app updates itself, a company app gets an update change for an admin (E-195) | built, unit-tested (E-195): run again for every kind, commits followed every 5 minutes; waits for the test on the cell | Build pipeline |
| Personal apps, gate 2: every member, behind a sandbox runtime, second domain, quotas (egress limits run for every personal app already); opens after an adversarial run on the test cell (E-191, A-23) | open | Personal apps, gate 1 |
| Reapply adaptations on every update | open | |
| Pin a version set by hand: a deploy pins its image by digest, but a version people change on the app pulls its tag, which can move | open | |

### Monitoring and observability

| Feature | Status | Depends on |
|---|---|---|
| Diagnosis of an app: pods, logs, events | running | |
| Diagnosis by the ops agent | running | |
| Metrics: CPU, RAM, disk per app and cell, history | CPU and memory per container and machine, now and over 1 h, 24 h or 7 d, running (E-87); disk history open | Metrics component |
| Availability and response times per app: two probes per app (blackbox_exporter, read by the collector), one through the public address for what people reach, the login included, and one inside the cell straight to the app's service for the app itself; requests, errors and durations per app from the ingress | open | Metrics |
| Action record: every action in the cell (changes, restores, restarts, rollbacks, machines joining or leaving, cell settings), by people, agents or the operator, with actor, start and end, targets, what it affected, outcome and task; in the platform database | built (E-118): every changing API call, refusals of known callers, the operator's runs and machines joining or leaving; not yet verified on a cell | Platform database |
| Impact of every change: every action record (by people, agents or the operator) is a marker on every chart it touches; each shows the key figures of what it affected 1 hour, 1 day and 1 week before and after, with the other actions in the same window; computed by the API, no model | open | Action record, metrics, availability and response times per app |
| Trends: what shifted in the cell over a period, next to the changes around it | open | Impact of every change |
| Map: wiring, traffic, outbound connections, agents | open | Metrics |
| Findings with an agent action (e.g. unused or duplicate apps) | open | Usage numbers |
| Warnings and notifications to IT | built: a mail to the admins when an app needs attention (E-82); other events and channels open | System mail |
| Default warnings with no setup: out-of-memory kills, restart loops, memory near its limit, disk, certificate expiry; each with its own level to raise and to clear, one mail per incident, and a diagnose task where it helps (today only failed changes, restores and health checks reach the agent). Learned from: Netdata (stock alerts), HolmesGPT (alert investigation) | open | Warnings and notifications, metrics |
| Capacity: when the cell needs to grow | open | Metrics |
| Disk warning per machine: a warning to IT well before Longhorn stops scheduling at 75 % use, with what takes the space (images, volumes, logs, outside the cell); both disk leaks so far showed only after volumes faulted | open | Metrics (disk history), warnings and notifications |
| Memory and CPU limits per app: set in the manifest, changed as a change with approval, shown next to the use | set in the manifest (`resources`, E-112), built; shown next to the use open | Metrics |

### Backups and data

| Feature | Status | Depends on |
|---|---|---|
| Backups per app, trigger a backup now | running | |
| Restore over the current state | running | |
| Restore as a copy, at an address of its own next to the original. Learned from: Cloudron (clone) | open | |
| Set and change the backup target (console, API) | running | |
| Backup retention by count and per app; the cell's retention in days runs (E-174). Learned from: Cloudron, Velero, Coolify | open | |
| Keep a single backup beyond retention (Cloudron). To solve first: a keep confirmed on the old target after a target switch (E-60), and keeps a replacement cell inherits from the bucket but cannot list or release | open | |
| Retention for database archives a restore retired: barman prunes only the archive the database writes to now, so base backups and WAL of earlier archives stay in the bucket (E-174) | open | |
| Backup health: the target is checked again on a schedule, not only when it is set, and IT is warned when an app's scheduled backup did not arrive in time. Learned from: Velero (location check every minute), Coolify | open | Warnings and notifications |
| Apps without a working backup in one view: no backup yet, the last one failed, or older than its schedule | open | Backup health |
| A Storage Box as backup target: SFTP with password or SSH key, WebDAV and SMB, set in the console and the API and switched to on a live cell (E-121) | built, not yet verified on a cell: a backup and a restore through a real Storage Box (A-13) | |
| Backup of the whole cell or selected apps at once | open | |
| Include app-own backups (hooks in the manifest: app export, maintenance mode): before and after, fail or continue on error, a timeout, the result kept on the backup. Learned from: Velero (backup hooks) | open | E-52 |
| Restore test: the latest backup restored on a schedule as a copy, checked and removed again. Learned from: Cloudron | open | Restore as a copy |
| Export of all data and move to own infrastructure | open | |

### Audit and security

| Feature | Status | Depends on |
|---|---|---|
| Change history with originator and result | running | |
| Audit log with export | built (E-118): console audit log per period with CSV export; not yet verified on a cell | Action record |
| Security overview: second factor, orphaned accounts, admins (E-115) | built, not yet verified on a cell | |
| What goes to the model provider | open | E-48 |
| Who can open what, what leaves the cell | open | Data access per app |
| Private context stays with its requester (E-226 limits): an agent that read requester-only entries cannot carry them into a note, an outside tool call or a message to a remote agent (taint on the task), and replies to such a task come only from the requester; tasks a deploy opens record the opener's account id too | open | Context index (E-226) |
| Security warnings from the action record: an admin role granted or revoked, a second factor reset, an admin added by an agent; a mail to the admins. The data is recorded already, nobody is told. Learned from: Google Workspace (alert center) | open | Action record, warnings and notifications |
| Escalation to human support (only with consent, time-limited, logged): a request with a reason, approved by an admin, expiring by itself. Learned from: Teleport (access requests) | open | |
| Check and fix: the MCP gateway's agents listener (`internal/controller/gateway.go`, port `AppToolsPort`, routes `/apps/<name>/mcp`) may take tool calls from any pod in the cluster and trust identity headers the caller sets (`x-authentik-*`). Flagged by an automated review on 2026-12-01, not yet verified. If real: let only the API's pods reach the port (NetworkPolicy) and drop caller-set identity headers on that route | open | |

### Before the first customer cell (E-52)

| Feature | Status | Depends on |
|---|---|---|
| Own service account in authentik with narrow permissions | running, not yet verified (E-77; a superuser, see there) | |
| Pin third-party images by digest | running (`deploy/images.lock`, E-76) | |
| Short-lived tokens for the tool gateway | running, not yet verified (E-74) | |
| Do not count the wait for the login proxy against the deadline of the app | running, not yet verified (E-75) | |
| Restart of an app as an API action | running | E-73 |
| Console: hide actions for viewers | running | E-72 |
| Encrypt database backups and their WAL in the cell before they leave it (today only volume backups are encrypted with the backup key) | running, not yet verified (E-67) | |
| Backup targets over HTTPS only, plain HTTP only for a private network on purpose | running, not yet verified (E-68) | |
| A target set again by the installer goes through the operator's checked switch under the gateway lock | running, not yet verified (E-69) | |
| Join keys: the joining machine reads the key without the command line, the key expires on join, the policy bounds its lifetime | running, not yet verified on a real cell (E-64) | |
| Namespaced permissions for operator and API instead of cluster-wide ones | running, not yet verified (E-70) | |
| Signed releases: the installer checks the release and its downloads against a signature | running, release key committed; not yet verified (E-65) | |
| Identity without open-core code (E-207): Keycloak replaces authentik, oauth2-proxy signs people in to apps without their own OIDC; the adapter `internal/authentik` becomes one for Keycloak with the same API: accounts, groups, departments and teams, login clients per app, login proxy, login policy and second factor, invitations, account help, events; the owner records in `cell-mailboxes` (E-208) name authentik's fixed user ids and move to Keycloak's | open | |
| Backward compatible formats: the manifest, the API, settings and data formats carry a version; a new field has a default or a conversion, so apps and cells made by an earlier release keep working after an update and move themselves (the end of E-226). Required from a beta release or the first user on, whichever comes first; until then nothing is built for it | open | |

### Identity

| Feature | Status | Depends on |
|---|---|---|
| Accounts and groups, members, app password | running | |
| Access per app through groups | running | |
| Departments and teams as structure of the identity service (E-117) | built, not yet verified on a cell | |
| Invite a person: a mail with a link, the person sets password and second factor; no credentials sent by hand | built, not yet verified on a cell | System mail |
| Remove a person (admins; not themselves, superusers or service accounts) | built, not yet verified on a cell | |
| Removing a person locks them at once and deletes them after 20 days; until then one click restores them. Learned from: Google Workspace | open | Remove a person |
| Change a person's name and mail address (admins, console and API; not superusers or service accounts) | built, not yet verified on a cell | |
| Person changes with approval | open | |
| Account help: reset link, second factor, sign-out, lock (E-114) | built, not yet verified on a cell | |
| Login policy: second factor required, password length (E-116) | built, not yet verified on a cell | |

### Agents

How people work with agents is in `agents.md`, the design in `architecture.md` (Agent harness), the reasons in E-88 to E-90. The tables are in dependency order. Each feature counts as running only with its check: the scripted-model tests (a fake of the model API) for everything around the model, `make e2e` for the flow through the API, Playwright for the console.

#### Harness and conversation

| Feature | Status | Depends on |
|---|---|---|
| Agent tasks with all steps | running | |
| Free-form tasks for the ops agent from the console (ask box on Home and per app, E-85), acting through the API, with approval | running (asks about the cell verified on the test cell); cell settings with credentials built (E-202), not yet on a cell | |
| Neutral model API: the agent's own lean loop and a thin client for one open, stateless model API through the model gateway; no provider SDK in agent code (anthropic-sdk-go goes). Same behaviour as today: scenarios A and B and the agent tests pass against a scripted fake of the new API. Wire API Chat Completions (E-94). First check on the test cell: the gateway's Chat Completions route with tool calls and reasoning against an Anthropic and an OpenAI-compatible provider | built, fake-tested; check on the test cell open | Model gateway |
| Conversations: a task holds turns of typed items; follow-ups on any task, also a finished one; the agent asks back and the task waits for you; several tasks at once, up to a limit per agent; resume after a restart without acting twice (one owner per run, an idempotency key on every tool call, catch-up before events; checked by scripted crash tests); an effort level per task; stop, also of child tasks; every step keeps an excerpt of its response, without the cap of 200 | built: turns in the transcript (E-98), follow-ups and questions (E-99), stop of a task and of its child tasks (E-101, E-170), several tasks at once up to the Agent's `maxTasks` (E-164), effort per task (E-167), resume after a restart without acting twice (E-184); the step excerpts open; the 200 steps and 2000 items still count over the whole conversation | Neutral model API, platform database |
| Live progress: run, step, tool call, text, stage and waiting-for-input on the event stream; the console and the agent stop polling; task content only on the task's own stream, `GET /v0/events` says only that a task changed; the model client streams | built: `GET /v0/events` tells of a task's phase, step and transcript without its content, to admins and to the agent that may take it; the agent wakes at a pending task, the console's task list and task page follow the stream (E-106); the task's own stream with its content, stages and the model client's streaming open | Conversations |
| Task thread in the console: reply box, *Waiting for you* with the agent's question, stop | built: reply box on every task an agent finished, *Waiting for your reply* with the question on Home and in Agents, replies in the conversation (E-99); *Stop* on a task that runs or waits (E-101); the task page reads as a conversation, with the agent's work folded per turn and its questions answered with one click (E-217) | Conversations, live progress |
| Memory across tasks: what agents learned per app and about the cell, shown to admins, who can correct or delete it | built: notes per app and for the cell in the platform database, read at the claim, kept, corrected and forgotten by agents through three tools, admins add, correct, forget, restore and delete them under Agents (E-105) | Conversations |

#### Answers

| Feature | Status | Depends on |
|---|---|---|
| Structured answers: a turn ends in `answer` or `ask`; Understood, Causes (confirmed, ruled out, suspected, each with its evidence steps), Options (change, risk and reversibility from the API, effort, checks that define done, a recommendation with its reason), Receipt; the options of one answer exclude each other and an approval names the revision it saw; the figures a claim rests on are kept with the answer; the API rejects evidence that is not a step of the task and marks claims without evidence | built: `answer` with summary, understood, findings with steps the API checks, options with the change of each; every tool result starts with its step; console view, claims without steps marked (E-100); risk, effort and done per option from the agent, one click to go on (E-220); open: the part of a response behind a claim, risk and checks per option from the API, exclusive options, approval of the revision seen | Conversations |
| Task page with stages (Understood, Causes, Options, Approval, Apply, Verify, Watch, Done) and depth (Summary, Reasoning, Evidence, Raw) | built (E-107): stages of an answered task from its answer and the change it recommends, depth Summary to Raw kept per browser; Verify and Watch from the checks of its change (E-108) | Structured answers |
| The agent follows its change: a verify or watch result wakes the task; the agent writes the receipt or proposes the next step | built (E-109): the change's end, a failed or inconclusive check and the watch's end wake the task that proposed it, once each; its answer carries a receipt (worked, didNotWork, unclear) the API checks against the change; three failed changes end proposals in a task; IT warned per failure; a task that cannot take it hands on to diagnose tasks | Structured answers, checks on a change |

#### Tools and agents

| Feature | Status | Depends on |
|---|---|---|
| Tool gateway for all apps | API running | O-18, O-19, O-20 |
| Tools from the API contract: every operation in `api/openapi.yaml` marked for agents is a tool with its description and schema; one catalog for the loop and for MCP; replaces the 12 hand-written tools | running for the loop (E-96); MCP with Interop | Neutral model API |
| Agents as accounts with permissions per app: an `Agent` resource with its own account, instructions, tools, apps, model and budget; Ops and Packer become two of them; an agent can hand part of a task to another (a child task, with at most the rights and the remaining budget of its parent, nested to a fixed depth); every call in a task has only the rights that both the agent and the requester have | API running for accounts, kinds, apps, tools and instructions (E-97); console lists, pauses and edits them, a model of the cell's provider per agent (E-160, E-201); child tasks with the rights of every agent above, three deep (E-165); money budget per agent, a child's calls count against its own agent (E-169); a parent stops its children and answers one that asks back (E-170); admins take kinds and tools from any agent, also the built-in ones, and it outlasts each release (E-224); open: requester rights, which matter once people other than admins open tasks (today only admins do, E-141) | Tools from the API contract |
| Autonomy levels, the rest: configuration changes (env, files, chart values) that cannot widen access or reach outside apply themselves (needs a per-app list of safe keys); agent installs from the catalog apply themselves; a daily summary to IT of what applied itself (E-95; updates, restarts and Ask first per agent run, E-205; undo of an update in one click and admin catalog installs in one click, E-221) | open | Improve changes, undo with one call |
| Context index, the rest: agents read what people other than admins and the requester wrote, once an agent calls with only its requester's rights (E-227 reads the requester's view, written by admins or the requester) | open | Context index (E-147) |
| Context from the apps: documents, tickets, people and their references across all apps, in the platform's database and storage; own apps write directly, third-party apps are indexed; permissions per document come from the app, a document is private when they are unknown, checked at query time when an app cannot export them, and removed when deleted in the app. Learned from: Onyx (the pattern only, own code: Onyx's code for this is under its enterprise license) | open | Context index, data access per app |
| Evals with real models: scenarios with a score per model and prompt; when reopened, fixed broken-app scenarios scored per model. Learned from: HolmesGPT | deliberately not now (E-89) | |

#### Other assistants and agents

| Feature | Status | Depends on |
|---|---|---|
| A2A, the rest: streaming and push notifications for later results (E-145, E-146 built without; the cards are listed, E-160) | open | Agent to agent (E-145, E-146) |

### Models

A core part of the platform, not an add-on (E-78): agents and apps reach models only through the cell's gateway, in one open API, so a provider can be swapped without changing an agent or an app.

| Feature | Status | Depends on |
|---|---|---|
| Model gateway: one open model API in the cell, any provider or own model behind it; no agent code bound to one provider's SDK | built (E-80); the agent speaks Chat Completions to it (E-94) | |
| Providers and keys in the console and the API (the customer's own keys), not only at install (`CELL_LLM_API_KEY`) | built (E-80) | Model gateway |
| Model per task: several providers in the gateway at once (today one entry for all models), which model an agent uses, fallback to another provider: an ordered list, a pause for a provider after repeated failures, another model when the context is too long. Learned from: LiteLLM (router) | built: a model of the cell's one provider per agent (E-201); open: several providers, fallback, a model per task | Neutral model API, providers and keys |
| Usage and costs, budget and limits per agent, app or department | built: tokens per account and one hourly token limit for each (E-81); a money budget a month for all agents and per agent, with usage kept in the platform database (E-169); a money budget a month per key from outside, metered at the gateway (E-232); open: budgets per app or department (E-102) | Model gateway, platform database |
| Soft budget, the line in the task: a task says in its answer that its budget is nearly used (the mail to the admins is built, E-176). Learned from: LiteLLM | open | Usage and costs |
| System 1 decision models: a small, fast model answers a typed question (pick 1 of K, yes or no, a score) with probabilities in one pass and hands over to the full agent below a calibrated threshold. Only where fuzzy input must become a typed answer; a decision a rule can make stays a rule (guardrail 1). First candidate: a gate before the operator's diagnose task (transient, known cause, or needs the full agent); then sorting asks to agent, kind and app; screening logs and manifests for prompt injection only as an extra layer. Why not now: no volume, so nothing to save, and measured savings are small (arXiv 2610.02267: a claimed 23.9 % saving was 4.3 % once the gate's own tokens counted, a strict threshold cost 4.7 % more); confidence needs calibration per decision from real runs (26 % of an open model's answers at 0.9 or more were wrong, a 5 % miss target became up to 17 % on new data, about 50 runs per workflow, arXiv 2611.23751); not a safety gate (the open model missed about half of the injections hidden in documents); the wire API is unknown, an endpoint of its own would be a second adapter (guardrail 9, E-88, E-94); the strongest model is hosted only, against own models and EU hosting (E-48); its confidence is never a platform number (`agents.md`) and never decides an irreversible step (E-95). Meanwhile Model per task gives a simple task a smaller chat model through the same API, and the transcripts (E-98) already keep the typed steps a calibration needs. Revisit when paying cells make model cost or latency measurable: an open model behind the gateway as one more provider, judged by its miss rate on held-out runs and its full cost | deliberately not now | Model per task, Evals with real models |
| Live voice: speech to speech on its own realtime connection; the transcript lands in the task | open | |
| The cell's own model as a Model: the provider `cell` (E-211) becomes a `Model` like any other, so its copies, memory and file follow the same contract and `cell-llm` goes | open: later, once a test machine has room for it | |
| What a model needs and how full the machines are: memory per copy (later GPUs) against what each machine has free, before a start (on the approval slip, E-222) and while it runs (under Models in the cell), so a person sees why a copy would wait before it does; nothing is refused (E-87, E-230) | open | |
| Agents propose models: an agent that installs or diagnoses an app proposes the model it needs as a `Model` (file pinned to a commit, memory, copies), and an admin approves it in the task, as with a provider (E-202) | open | |
| GPU machines: driver and container runtime set up by install and join, GPUs visible to the cluster, the operator places GPU apps and models on those machines, the console shows the GPUs per machine | open: no GPU to test on yet | |

### Cell

| Feature | Status | Depends on |
|---|---|---|
| Cell and domain | open | |
| DNS records written through the customer's DNS provider (an API token), so the cell sets its own records instead of showing them. Learned from: Cloudron | open | Cell and domain |
| System mail of the cell (send only: invitations, password links, warnings) | built (invitations, warnings), through a mail server of the admin's or the cell's own (E-84) | |
| Mailboxes for people on the cell domain: `<username>@<domain>` on the cell's own mail server, app passwords for mail clients, revoked when a person is locked or removed (E-120) | running (test cell, 2026-12-01: mail from outside, IMAP and SMTP over the internet) | System mail |
| Mail in the backups: the mailboxes into the cell's backup target (Stalwart's export) and back on a restore | open | Mailboxes |
| A mail domain of its own (`example.com` instead of the cell domain), with its DNS records shown like the cell domain's | open | Mailboxes |
| Mail to `postmaster@` and `abuse@` reaches the admins (aliases to the admins' mailboxes or a forward to their mail addresses) | open | Mailboxes |
| Mail health beyond DNS: blocklists, certificate expiry, MTA-STS; checked again daily, a mail to the admins when something changes. Learned from: Mail-in-a-Box (status checks) | open | Mailboxes |
| Check from outside whether 25, 465 and 993 reach the cell, so the console can say which port the customer's firewall still blocks | open | Mailboxes |
| Removing a person offers to remove their mailbox in the same step, so a later person under the same username starts empty | open | Mailboxes |
| Switching on the own mail server checks only addresses that can take mail: the delivery check skips the cell's own domain (the start admin's `admin@<domain>`, which the send-only server never receives) and domains with a null MX, and when none is left it says that a person needs a real mail address instead of blaming port 25 | open | System mail |
| Bug: removing the cell's own mail server (the installer's E-122 stop, `deploy/lib.sh` `no_mail_server`) leaves the Secret `cell-mail-admin`, so the API keeps its Stalwart client on: removing a person then fails with 502, locking a person and resetting a second factor fail with 502 halfway. Drop the Secret (or switch the API's mail off without a `mail` deployment) and restart the API | open | |
| Inside the cell every name under the cell domain except the apex, `www` and `mail` resolves to the ingress (CoreDNS view, E-151), also names the cell does not serve, such as `get.` (GitHub Pages). Harmless today; limit the rewrite to the hosts the cell serves once a pod needs such a name | open | |

### Distributed cell

One cluster across all machines, WireGuard in between (E-42); network for people through a mesh of its own (E-43); machines are added through the console (E-44). Running (`status.md`): machines with state, join command from the console, hardware load per machine with its apps, WireGuard between the machines. The rest is open.

- Machines and sites of a cell with state
- Add a machine: join command from the console (E-44)
- Add a machine over SSH from the console, building on the join command
- Remove a machine (apps and volumes move beforehand)
- Placement: which app runs where, bind an app to a site
- Hardware load per machine and app
- Capacity and redistribution (agent proposes moving or more hardware)
- Failure of a machine or site: what keeps running, what moves
- Latency per site
- Connection between the machines (WireGuard, E-42)
- Access for people through the mesh (running, E-56); console shows how a device joins; apps reachable only in the mesh; connection to the company network

### Seam to the office UI

| Feature | Status | Depends on |
|---|---|---|
| Requests API: new app, feature request, personal trial version, with group of people and data access; status for the requesters | open | O-27 |
| Events for apps, the office UI one of them (request approved, app ready) | open | O-27 |
| Shared login (own client per UI) | open | E-52 |
| Office UI as a catalog app of the cell, on its own domain; no special path in the platform (E-78) | open | Own domain per app, shared login |

### Self-hosting

| Feature | Status | Depends on |
|---|---|---|
| Cell across two servers without a private network (node traffic over public addresses, firewall per server) | running, not yet verified (E-61) | Add machine |
| Machines of mixed CPU architecture: place apps only where their images run | built: `architectures` in the manifest (E-112); found out from the image itself open | |
| Update of the platform to a release tag | running (E-59) | |
| Install and join check free disk, memory and the OS before they start; today they check only ports and architecture | open | |
| Short install address `get.eigen-platform.com` | running (E-59) | |

### The platform's own development on a cell

The platform's own development and releases run on a cell, as the first real user of it.

| Feature | Status | Depends on |
|---|---|---|
| Git hosting and CI as apps of the cell (Forgejo with Forgejo Actions) | open | |
| Image registry in the cell (Forgejo's container registry; Zot or Harbor if it falls short) | open | |
| Releases, install address and platform images served from the cell | open | Git hosting, image registry |
| Test runs keep their caches bounded on the cell's disk: the end-to-end runs on the test cell leave npm, Playwright and Go build caches under `/root` (3.5 GB on 2026-11-29, 2 GB of it from recent runs) | open | |

### Native clients (E-172)

Not needed yet. Each row is large product work of its own, measured in weeks to months, not a slice of a day; none starts before it is asked for. Stacks, scope and the reasons are in E-172. Until then the console in the browser is the only client.

| Feature | Status | Depends on |
|---|---|---|
| API groundwork: a login client per native app (public, PKCE, app redirect), refresh tokens in Keychain or Keystore, pairing a device with a cell by a QR code from the console, several cells per app, a version handshake between app and cell | not needed yet; large | |
| Devices per person: list them in the console, remove one, cut all off when the person is locked or removed | not needed yet; medium | API groundwork |
| Approvals from an app client with a biometric check per decision (assistant tokens stay refused) | not needed yet; medium | API groundwork |
| Push relay in our own cell: stateless, passes payloads encrypted for the device to APNs and FCM; our Apple and Google keys never go into a cell | not needed yet; large | Apple and Google developer accounts |
| Console as an installable PWA with Web Push (a key per cell, no relay) | not needed yet; medium | |
| Generated API clients (Swift, Kotlin) from `api/openapi.yaml` and design tokens for Swift and Kotlin from `console/tokens/` | not needed yet; medium | |
| Apple app in SwiftUI for iPhone, iPad and Apple Watch: an agent companion (approvals, state at a glance, ask, follow a task live), the six answer blocks drawn natively, widgets, notifications with actions, watch complications; store release | not needed yet; very large | API groundwork, devices, approvals from an app, push relay, generated clients, Apple developer account, demo cell for the app review |
| Android and Wear OS app in Kotlin with Compose, the same scope as the Apple app; store release | not needed yet; very large | API groundwork, devices, approvals from an app, push relay, generated clients, Google Play developer account |
| Desktop shell in Electron for macOS, Windows and Linux: loads the cell's own console, tray, notifications, signed builds and auto-update | not needed yet; large | PWA |
| Later surfaces: CarPlay, Android Auto, visionOS, Apple TV, a Mac menu bar app; Garmin, Huawei and other watches only through the phone's mirrored notifications | not needed yet | Apple app, Android app |

## Belongs to the office UI

Only what the platform provides for it is listed here.

| Feature | What the platform provides |
|---|---|
| Launch the apps one may use | List of apps per person (API running) |
| Request a new app, for certain people, with certain data access | Requests API, approval in the console |
| Ask for a feature for an app | Requests API, build pipeline |
| Try out a requested feature for yourself first | Personal trial version |
| Give agents jobs in your own words | Tasks through the API |
| Guided flows: someone joins, someone leaves, a team needs a tool, create a team, give a department an app, something is broken, get something back | Requests API; execution and approval in the platform |
| Connect your own assistant | Tool gateway, tokens, your own assistant over MCP (E-140) |
| Appearance per customer | - |
| Mail, mailboxes, central launcher for all tools | - |

## Deliberately out

- Migration of existing IT landscapes
- Billing, central service across several cells
- Device management
