# Architecture

Structure of the platform. Building blocks marked "assumption" are proposals and are justified in `decisions.md`.

## Guiding principles

1. **Deterministic first.** Installing, restarting, backing up, updating and rolling back are rules, not an LLM.
2. **Declarative.** The desired state of every app is in a manifest. An operator creates it and keeps it.
3. **Agents only through the API.** They propose changes to the desired state; the operator always does the execution.
4. **Every change is reversible and logged.** Snapshot, change, health check, rollback on failure.
5. **One cell per customer.** The same package runs on any server, hosted or the customer's own.
6. **Compose instead of building anew.** Own code only for operator, API, agents and console.

## Overview

```mermaid
flowchart TB
  UI["Central interface (other repo)"]
  subgraph Cell["Cell: one k3s cluster per customer"]
    KO["Console"]
    API["Platform API"]
    GW["MCP gateway"]
    AG["Ops agents"]
    OP["App operator"]
    subgraph Services["Platform services"]
      ID["Identity"]
      DB["Postgres"]
      ST["Storage"]
      BK["Backup"]
    end
    subgraph Apps["Apps"]
      A1["Office suite"]
      A2["Catalog apps"]
      A3["Custom apps"]
    end
  end
  UI --> API
  UI --> GW
  KO --> API
  AG --> API
  API --> OP
  OP --> Services
  OP --> Apps
  GW --> Apps
```

## The cell

A cell is a k3s cluster with everything a customer needs, on one or more machines (E-42). It is complete in itself and knows no other cells.

- The first machine is the server of the cell (`deploy/install.sh`). Every further machine is added through the console (E-44): the admin creates a join command, runs it on the new machine, and the machine downloads everything it needs from the cell itself.
- All machines of a cell are in one shared network (E-57). Pod traffic runs there encrypted over WireGuard, directly from machine to machine. The machines distribute images among themselves, without a registry.

- Customers are separated at the VM level. This matters because custom apps are foreign code.
- The hosted case and the self-operated case are technically identical.
- A central service across all cells (fleet, billing) is not built yet and does not change the cell.

## Building blocks

| Building block | Task | Implementation |
|---|---|---|
| Base | Run containers, self-healing, rollouts | k3s (assumption) |
| Network between machines | Pods on different machines talk to each other encrypted | WireGuard from k3s (`wireguard-native`, E-42) |
| Images between machines | Machines share the images they pulled; the platform image comes from ghcr.io (E-216) | built-in mirror of k3s (Spegel, E-42) |
| Network for people | Access to the cell, connection to the company network | Headscale in the cell (E-43, E-56) |
| Ingress and TLS | Every app on its own subdomain | Traefik from k3s, cert-manager |
| Ports of apps | Ports other than HTTP on the cell's address | Services with `externalIPs` and kube-proxy, a reporter of the machine's own ports (E-214) |
| App operator | Read the manifest, create and keep the state | Own development, Go with Kubebuilder (assumption) |
| Identity | One account for all apps, groups, agent accounts, a branded sign-in page | Keycloak, realm `cell`; oauth2-proxy per app for apps without their own login (E-235) |
| Databases | One Postgres database per app, continuous backup | CloudNativePG (assumption) |
| Volumes | Files of the apps, snapshots before changes | Longhorn (assumption, checked on a real VM) |
| Metrics | Processor and memory of every machine and container, 30 days | VictoriaMetrics: a collector per machine sends to one store (E-87) |
| Logs | The apps' container logs, 7 days, for the checks on a change | VictoriaLogs: a collector per machine (vlagent) sends to one store (E-316) |
| Object storage | S3 for apps that need it | Open, only on demand |
| Backup | Daily backup outside the cell, restore | Volume backups and database archive into an S3 bucket |
| Platform API | The only door for UI, CLI and agents | Own development, thin layer over the resources |
| Platform database | Records that are not desired state: task conversations, notes agents keep across tasks (E-105), model usage, the context index (E-147) | CloudNativePG cluster `cell-db`, reached only by the API, except own apps writing to the context index (planned, E-92); today it holds the transcripts of tasks (E-98) |
| MCP gateway | One endpoint for the tools of all apps, with permission check | agentgateway, configuration by the operator (E-36) |
| Model gateway | One open model API for agents and apps, any provider behind it | agentgateway in standalone mode, `cell-models` (E-80) |
| Speech model | Writes down what a person says to the ask box, on the CPU and offline | Parakeet TDT 0.6B v3 in `cell-speech` (achetronic/parakeet), reached only by the API (E-162) |
| Voice | Reads an agent's answer aloud, on the CPU | Piper in `cell-tts` (rhasspy/wyoming-piper) over Wyoming, reached only by the API (E-210) |
| Open model | The cell's own model provider when an admin picks it, on the CPU | llama.cpp server with Qwen3-4B-Instruct-2507 in `cell-llm`, run by the operator, reached only by the model gateway (E-211) |
| Models | Language models the cell runs as building blocks, as many and with as many copies as wanted, each reached as `cell-<name>` through the model gateway | `Model` resources; the operator runs each as llama.cpp in StatefulSet `cell-model-<name>`, one volume per copy, reached only by the model gateway (E-230) |
| Ops agents | Diagnosis, asks, packaging; later more agents | Own development in Go: an own loop on one open model API, Chat Completions (E-88, E-94), see [Agent harness](#agent-harness) |

## Own resources

All are in the API group `cell.internal`.

- **`App`**: an installed app. The spec is the manifest plus the customer's inputs; the status shows phase, version, URL and last backup. For the structure see `app-manifest.md`.
- **`ChangeRequest`**: a proposed or executed change. It holds the originator (human, agent, operator), the diff on the `App` spec, the reason, risk level, snapshot reference and result. The sum of all `ChangeRequest`s is the change log.
- **`Backup`** and **`Restore`**: a backup or a restore of an app, respectively.
- **`Task`**: a job for an agent (diagnosis, ask or packaging), with its answer. Together with the `ChangeRequest`s it names, it belongs to the change log (E-34). Its transcript, the items of the conversation (E-98), and its steps, every API call of the agent with an excerpt of the response (E-245), live in the platform database; the `Task` is the header of the conversation (state, links, answer).

The catalog is a folder in the repo (`catalog/<app>/manifest.yaml`), not a resource of its own.

## Flows

**Installation**

1. An `App` is created through the API from a catalog manifest and the customer's inputs.
2. The operator creates, in order: namespace, database with credentials, login client in the identity service, the app itself with the values filled in, subdomain with certificate, backup plan.
3. When the health check is green, the app is `Ready` and its URL is in the status.

**Crash**

Kubernetes restarts the app. If it stays unhealthy beyond a threshold, the operator sets `NeedsAttention` and creates a diagnosis task for the ops agent.

**Update**

1. A new version is set: automatically according to the update rule in the manifest, or through a `ChangeRequest`.
2. The operator takes a snapshot of volumes and database, runs the upgrade and checks the health check.
3. On success the `ChangeRequest` is closed. On failure the operator restores the snapshot and the old version and sets `NeedsAttention`.

**Agent intervention**

Today:

1. Trigger: a `Task`, created by the operator on `NeedsAttention` or by an admin (diagnosis, ask, an app to be packaged).
2. The agent takes it and reads status, pods, logs and events through the API; every call is a step in the task.
3. It proposes a `ChangeRequest` with diff and reason, only for the app of its task; the API sets the risk level.
4. It ends the task with its answer: cause, evidence, proposed change.
5. After approval the operator runs the change like an update, with backup and rollback.

Planned (E-89, stages as in `agents.md`): steps 2 to 4 become turns of a conversation that ends in a structured answer (Understood, Causes, Options). The chosen option's `ChangeRequest` carries checks; after the health check the operator runs them in a verify window (rollback on failure) and a watch window (the task reopens on failure), and writes the receipt. The task reopening and the agent's receipt run since E-109.

**Grant access**

"John needs access to app X" becomes a group binding in the identity service. The app sees John at the next login, or he is actively created in it, depending on what its manifest specifies under `provisioning`.

## Agent model

Agents are accounts in the identity service with their own permissions, one per `Agent` resource (E-97). Their tools are exclusively calls to the platform API.

| Level | Examples | Rule |
|---|---|---|
| 0 Read | Status, logs, events, metrics | Always allowed |
| 1 Reversible | Restart, configuration change, update with snapshot, install from the catalog | With approval today; decided: applies itself with its checks and automatic rollback once checks on a change are built (E-95) |
| 2 Risky | Delete data or backups, restore over the current state, uninstall, install from a manifest outside the catalog, a patch to source, needs or subdomain, spend, anything outside the cell, widening of rights | Always with approval by a person signed in to the console (E-95) |

Agents reach their language model only through the cell's model gateway (E-80): one provider an admin sets, with the customer's key, which stays in the gateway; each agent has its own key to the gateway. The provider is replaceable without touching an agent.

## Agent harness

Planned (E-88 to E-90). What runs today is the loop of E-32 on our own Chat Completions client (E-94), without a provider SDK, with the transcript in the platform database (E-98) and replies and questions (E-99): an admin's reply sets the task pending for the same agent, which rebuilds the conversation from the transcript and goes on; the model asks with the tool `ask`, and the task waits as `WaitingForInput`. An admin stops a task: it fails at once, the API refuses its agent's later calls in it, and a reply goes on (E-101). Agents remember across tasks with notes in the platform database: the claim hands a task the notes about its app and the cell, and the agent keeps, corrects and forgets them through the API (E-105). The model ends a task with the tool `answer`, in parts the API checks against the task: findings name the task's steps, which every tool result carries, and options the changes of the task (E-100). How people use it is in `agents.md`; the order of the work is in `backlog.md`.

```mermaid
flowchart LR
  P["Console, office UI"] --> API
  X["Own assistant (MCP)"] --> MCP["cell-mcp"]
  O["Outside agent (A2A)"] --> MCP
  MCP --> API["Platform API"]
  API --> DB[("cell-db: conversations")]
  API --> K["Task, ChangeRequest"]
  AG["Agent: loop"] --> API
  AG --> M["cell-models"] --> PR["Provider"]
  OP["Operator: apply, checks"] --> K
  OP --> VM[("Metrics")]
  API -. events .-> P
  API -. events .-> AG
```

**The loop.** Our own in Go, in each agent's Deployment `cell-agent-<name>`, without an agent framework. For each turn it reads the task's conversation from the API, sends it to the model gateway, runs the tool calls the model returns through the platform API (each one a step, as today), appends what came back, and repeats until the model ends the turn or a limit is hit (model calls per turn, the account's token limit). The model may call tools on any turn, several at once; the calls of one turn run side by side and their results go back in order. A turn cut at the token limit or by a filter is dropped and runs none of its calls: the model hears so and does it again, and a second cut in a row ends the run. The agent keeps no state of its own: everything is in the API, so after a restart a task continues from its last item. Tasks run in parallel, each in its own goroutine, up to a limit per agent; the rest wait as *queued*.

**Durable runs** (E-184). One agent process works on a run: each Agent has one pod (Recreate), and a pod being replaced stops all its calls at SIGTERM, and the claim attempt each call carries fences the old one if a force delete or a cut-off node leaves two; a lease comes when agents run more than one replica. A claim records where the run starts in the task's transcript. When the agent starts, it claims again every task that still runs for it (at most 3 times, then the task fails as interrupted) and goes on from the transcript: a turn that ended in text is the answer, a turn that asked waits again, calls without an output run again. Every call in a task goes to the API with the place of its `function_call` item as key; the API records the key with the task's step and refuses a change call whose key ran before with 409 and that step's outcome, so the model checks what happened instead of acting twice. On start and after every reconnect the agent first lists the work waiting for it in the API, then follows the event stream from its last event ID: events only wake it, the list is the truth. Scripted tests stop the agent as it records a change's output and after a turn that asked.

**The model API.** One open API between the agent and the gateway, stateless: every call carries the whole conversation (Chat Completions, E-94). A thin client of our own covers only what the loop uses: one streamed completion with function tools and the provider's reasoning passed back (E-248). The gateway translates to the provider. No provider SDK and no provider's message format in agent code; only the client knows the wire format.

**The transcript.** Typed items of our own, named after Open Responses: `message` (a role and parts), `function_call`, `function_call_output`, `reasoning` (a summary, or the provider's opaque content passed back unchanged), and items of our own with the prefix `cell:` (`cell:answer`, `cell:ask`, `cell:event` for a check result or another wake-up). A part has a media type and either inline content or a reference to an attachment, so images, audio and video fit without a new format. The API stores items in the platform database; steps keep an excerpt of every response, without the cap of 200 that a `Task` status has today.

**What the model sees.** The stored transcript is not sent as it is: for every call the loop builds the model's input from it. `message`, `function_call` and `function_call_output` map one to one to the wire API's messages and tool calls; `cell:answer` and `cell:ask` go as the call of the `answer` or `ask` tool with its arguments and a short result; `cell:event` goes as a message with a fixed text; an attachment the model cannot read becomes a line with its name and type. Opaque reasoning goes back only to the provider and model that wrote it; after a switch only its summary goes, as text. The input has a token budget per model: the newest turns in full, older turns as their answer and step excerpts. If a task still does not fit, it stops in the visible state *limit reached*, and an admin raises the limit or starts a new task from its summary. A child task gets a part of its parent's remaining budget, never more, and children nest only to a fixed depth. A test replays a stored conversation through the pinned gateway to an Anthropic and an OpenAI-compatible backend, and again after a switch of provider.

**Turns end in structure.** The model ends a turn by calling one of two tools, `answer` or `ask`, whose parameters are the answer schema (Understood, Causes, Options, Receipt) or a question with form fields. Tool calls work on every model that matters, unlike strict structured output. The API checks an answer before it stores it: every evidence reference names a step of this task, every option names a `ChangeRequest` draft the API has priced (risk, reversibility, diff). The options of one answer form a group: approving one closes the others in the same call, and a new answer or a correction closes the open options of the answer before. An approval names the exact revision it saw (the change, its checks and the app's generation); the API refuses it if any of them moved, and the operator checks the app's generation again before it starts, so a stale proposal goes back to the agent instead of running. A form field for a secret is a question the API issues, with its own ID, its purpose and its destination (which Secret and key, chosen by the API from the purpose, never by the model); the value goes from the console straight into that Secret and never into an item, an event, a log line or an error message.

**Tools.** Generated from `api/openapi.yaml` (E-96): an operation marked `x-agent` becomes a tool named by its operationId, with its description, and its path and query parameters and the properties of its JSON body as one argument object, every `$ref` inlined. The agent builds the catalog once at start, sorted by name, and refuses to start on a broken one. The agent offers the model only the tools its `Agent` names (E-97); the API stays the only place that enforces rights and refuses every other call. The same catalog serves the loop and, through the MCP gateway, outside assistants (Interop). Tools of apps and of outside MCP servers also go through the API: it calls them through the gateway with the agent's identity and records call and result as a step; an agent never calls an MCP server itself. An outside tool that an admin has not marked as read-only is a proposal that needs approval, marked as one the cell cannot undo.

**Whose rights.** A task records who asked: a person, an assistant on a person's behalf, another agent, or the operator. Every call in the task gets only the rights that both the agent's account and the requester have, and a child task inherits them, never more. The API checks this on every call, not once at the start, so when a person loses a right, the next call of the task that needs it fails and the task shows why. Who may read a task, its items, attachments and children stays as today (E-63), plus the person who asked.

**Live progress.** The API publishes the agent's progress with the vocabulary of AG-UI: run started and finished, step started and finished (each recorded call), text and reasoning deltas as the model streams them, waiting for input (E-248). Stages are no events: the console draws them from the answer (E-107). These events carry task content, so they go out only on the stream of their task (`GET /v0/tasks/{name}/stream`), with the rights needed to read its transcript, also on replay; the deltas are shown, never kept. The cell's stream (`GET /v0/events`) carries only that a task changed: its name, app and phase. Viewers get none, since they read no tasks, and an agent only those of the tasks it may take (E-106). The console shows it live; it polls slowly only against a stream that hangs.

**Answer blocks.** A block in an answer names a component of the console and a step of its task, never numbers or a query (E-126; A2UI component shape, E-92). The API resolves the step's recorded call to the reading operation and its values and refuses a step that read nothing, read what the component does not show, or read another app. The console reads it again with the viewer's own rights and renders it the same way as on the app's own page. A chart shows the span that ended at the step, with a switch to now; other blocks show the present and are marked *live*. Facts the platform checked (figures, check results, steps) look different from the model's conclusions. An evidence step keeps the part of the response the agent saw; Raw shows every item as the model received it.

**Checks and the watch window.** A `ChangeRequest` of an install, update or restart may carry `spec.checks[]` (E-108): a kind from a fixed catalog, a bound and a span (`memoryBelow` and `cpuBelow` with `max`, `noRestarts`; `for` in whole minutes, from a minute to a week). A kind enters the catalog only together with its data source: processor, memory and restarts (the containers' start times) from the metrics store (E-87), response times and availability with the probes, a log line only once the cell keeps log history. The checks start on the whole minute after the app is healthy with the change and had two minutes to settle. The operator asks the store itself (its NetworkPolicy admits the operator) with a few instant queries per check and pass (peak and minutes measured, by minute over the span so far), and keeps every decided result in the change's status, so it resumes after a restart. A check is *passed*, *failed* or *inconclusive* (store away, too few minutes measured), and inconclusive never counts as passed; it fails as soon as the bound is reached and passes only at the end of its span. A check longer than the verify window is judged there only up to the window's end, and the change ends only on a healthy app; unhealthiness that begins after the window is the app's own case, not the change's. In the verify window, the first 15 minutes, the change holds the app, so no other change of it starts: a failure fails the change, an update rolls back as on a failed health check, a failed install stays installed and a restart has no rollback (E-31, E-73); each opens a diagnosis task, and so does a check still inconclusive at the end. A check longer than the verify window runs on in the watch window after the change succeeded, every five minutes; a failure or an inconclusive end opens a diagnosis task, and the next change of the app ends it. A change an agent proposed in a task is followed by that task instead (E-109): the operator wakes it with the news of the change's end, of a failed check and of the watch's end, the agent answers with a receipt, and IT is warned per failure; a task that cannot go on hands the change to diagnosis tasks. The model only picks kinds and bounds; it never writes a query. Planned: editing the checks before approval, response time and log kinds, and the data a rollback would lose (what came in after the backup) shown before approval.

**Actions and impact.** Every action in the cell writes an action record: approved changes, restores, restarts, automatic rollbacks, machines joining or leaving, and changes to the cell's settings (mail, models, backup target), by a person, an agent or the operator. A record holds the actor, when the action started and ended, its targets and what it affected (the cell, machines, apps), its outcome and its task, if any; the API writes it to the platform database. The impact is computed by the API on read, without a model: for every record, the key figures of what it affected over the same window before and after (1 hour, 1 day, 1 week), and the other records in that window. Markers on charts come from the same records. Availability and response times come from two probes per app: one through its public address, which measures what people reach, the login included, and one from inside the cell straight to the app's service, which measures the app.

**Interop.** Outside assistants use the cell through `cell-mcp`: app tools as today, plus platform tools and task tools, signed in through the identity (E-92). Today the API accepts only tokens of its own client and the console's, and the gateway removes the Authorization header before every backend. So the gateway passes the person's token on to the platform backend only, and the API accepts a token of the MCP client only on the routes for assistants and records both the person and the assistant (E-92). The API refuses an approval made with such a token; hiding the tool is not enough.

Agents in other systems reach the cell's agents over A2A through an adapter in the API, not a gateway backend, because an A2A task that has ended takes no more messages. Each agent has an agent card. A cell `Task` is an A2A context, and each run of the agent in it is an A2A task that ends with the turn (*input-required* when the agent asks). A follow-up is a new A2A task in the same context, and later results (approval, verify, watch) go to the caller as push notifications. Cancelling an A2A task stops the agent's run, not an approved change. Everything ends in the platform API; nothing reaches the cluster past it.

**Records and recovery.** `cell-db` is backed up like an app's database and restored by `make dr-test` with the apps. `Task` headers and `ChangeRequest`s live in the cluster and are lost with it, so a conversation whose header is gone comes back read-only, and no run resumes after a restore: the API starts a new epoch and refuses claims from before it, so nothing done before is done again. The tasks of today move into the database once, as read-only conversations. A conversation is deleted with its task, except what an action record still refers to (its answer and figures), which stays as long as the record. The DR test proves that no finished change runs again.

**Later: more media.** Speech in and out run in the cell (E-162, E-210). Live voice would run over a separate realtime connection whose transcript is appended to the task as items; it does not change the loop.

## Integration and data

The data of third-party apps stays in the apps. Only what is common to all is held centrally, in three layers:

1. **Identity and organization** (built): accounts, groups and roles for humans and agents.
2. **Tool directory** (built, minimal): every app names its MCP endpoint in the manifest. The gateway bundles all endpoints and checks the permissions of the calling account on every call.
3. **Context index** (first cut built, E-147): entries people share with everyone, groups or single people, a text or a link to where the rest lives, searched in full text by people, their assistants and the agents working for them. Later: references to documents, tickets and people across all apps, written directly by apps from our own development and indexed from third-party apps.

What agents learn while they operate the cell is a separate record: the notes of E-105, about the cell or one app, in the platform database and reached only through the API. The context index uses the same scopes (the cell, an app by name), so a task reads both through one rule: what it is about decides what it sees; of the context index, only what an admin shared and every admin may read, since every admin reads the task and an agent must not act on a person's text past that person's rights.

## Interface to the UI

REST with an OpenAPI description (`api/openapi.yaml`), login through tokens of the identity service. Roles come from groups of the identity service: admins may do everything, agents read and propose changes within their `Agent` (E-97), viewers read the state of the cell only, without people, tasks, pods, events or logs (E-63), all other accounts see nothing (E-46). Every change to an app is created as a `ChangeRequest` without a decision; an admin approves it in a separate call (E-30).

| Area | Purpose |
|---|---|
| `/catalog` | Available apps |
| `/apps` | Install, status, update, remove |
| `/apps/{name}/restart` | New pods, spec and data unchanged (E-73) |
| `/apps/{name}/backups`, `/apps/{name}/restore` | Backups |
| `/backup-target` | Backup target of the cell: read, set after a probe (E-60) |
| `/apps/{name}/access` | Who may use the app |
| `/users`, `/groups` | Organization structure |
| `/changes` | Change log, approve and reject |
| `/apps/{name}/pods`, `/logs`, `/events` | Diagnosis (admins and agents) |
| `/tasks` | Tasks for agents with their steps (admins and agents; answers can quote logs) |
| `/events` | Live events as a stream |
| `/nodes`, `/nodes/joins` | Machines of the cell, join command for another one (E-44) |

The console of the cell (`https://console.<domain>`, E-39) is a client of this API like any other: its own login client in the identity service (`cell-console`, PKCE, E-40), no logic of its own on the server. `GET /v0/login` tells custom clients where and how to log in.

In addition there is the one MCP endpoint of the gateway for the agents in the UI: `https://mcp.<domain>/mcp`, with tokens of the identity service for the client `cell-mcp` (E-36) that last five minutes, because the gateway checks them without asking the identity (E-74).

## Security

- Every app sits behind the login of the identity service. Apps without a login of their own get a login proxy in front.
- Credentials are created in the cell and stay there as secrets.
- The agent service has no cluster permissions, only an API account.
- Join keys are valid for one hour. The API may create only such keys in `kube-system` and may not read secrets (role `cell-api-join-keys` and the admission policy of the same name).
- Only 80 and 443 (TCP), the TURN server (3478 TCP and UDP, relay 49152 to 49407 UDP) and the mesh's STUN (41478 UDP) on the address of the cell are reachable from the internet (E-57, E-252), besides the mail ports and the ports apps open. The machines use the ports between machines (6443, 5001 TCP, 51820 UDP) only in their shared network; the load of each machine goes out from the machine itself (E-87); the firewall blocks them from outside. They still listen on all addresses of the machine: without a firewall they would be open (6443 and 10250 require certificates, WireGuard requires keys, the mirror on 5001 is unchecked).
- The mesh is running (E-56); "apps reachable only in the mesh" is not built yet.

## Not built yet

Removing machines and moving apps between machines, apps reachable only in the mesh, a central service for fleet and billing, the agent harness of E-88 to E-90 (conversations, structured answers, checks after a change, impact of changes, MCP and A2A for outside agents), indexing the apps' own context, build pipeline for custom apps, migration of existing customers, running open language models in the cell.
