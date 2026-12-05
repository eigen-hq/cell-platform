# CLAUDE.md

Instructions for coding agents in this repo.

## What this is

A platform that runs any self-hostable software per customer in a "cell" of its own (a k3s cluster). Its own operator does everything deterministic (install, restart, back up, update, roll back). AI agents take over only what rules cannot cover, and they act only through the platform API.

## Stage: pre-alpha, ship features (read this first)

**We are pre-alpha: the product does not really work yet, and there are no users and no paying customers.** Nothing breaks for anyone when something is unstable, so stability does not matter yet. What matters is progress: build features, fast.

- No backward compatibility (E-226). Nothing keeps old releases, old settings, old data formats or what an earlier install left behind working: no migrations, no code paths for older releases, no cleanup of leftovers, no refusal of retired settings. Remove such code when you meet it. The test cell (the VPS) is moved by hand or reinstalled when a change breaks it; say in your report what to run there.
- Pre-alpha ends with the first user. From then on every change keeps existing cells working and moves them itself.
- Speed beats polish. Ship the working slice, then the next feature.
- This changes once there are paying customers. Until then, do not slow down for robustness nobody needs yet.

## Customer value first, technology second

The platform is deep technical work, and that makes it easy to ship mechanisms instead of value. Every feature starts from the people who use it.

- Before you build, name the real use cases from their side: an IT admin at a small company who is often not technical, staff in the office UI, an agent acting through the API. Write them into the feature's E-xx entry.
- Cut the feature by those use cases, not by the mechanism. People choose what they want in their own words ("keep this app's data in Germany", "run it only on machines we trust"). The mechanism (node selectors, drains, ingress routes, DNS records) stays underneath, at most one click deeper.
- The test: someone without IT knowledge (from HR, from marketing, a teacher) reaches the goal with the console and the agents, without help. A working mechanism alone is not done.
- When the technology and the person's experience pull apart, the person wins unless a guardrail forbids it.
- Speed still beats polish: a small slice that serves a real use case beats a complete mechanism nobody asked for.

## Docs (read on demand, not up front)

Read a doc when the task needs it, and only the part you need. Never read all of them at the start.

| Doc | What it holds |
|---|---|
| `docs/status.md` | What runs today, one line per capability |
| `docs/architecture.md` | Components and how they fit |
| `docs/app-manifest.md` | The app manifest format |
| `docs/backlog.md` | Features to build, platform vs. office UI |
| `docs/decisions.md` | Decisions (E-xx), assumptions (A-xx), open points (O-xx). Large: grep for the entry you need |
| `docs/agents.md`, `docs/installation.md` | Agents; installing a cell |
| `docs/legal/` | Drafts of the managed hosting terms and the data processing agreement |

## How we work

- Features are in `docs/backlog.md`, with the line between the platform (technical operation) and the office UI (the work). A platform feature includes its logic and its screen in the console; both are built together. The console shows only what the API delivers.
- When something new runs: one line in `docs/status.md` (what runs, which test or demo step shows it).
- A new architecture decision or a new dependency: an entry in `docs/decisions.md`.
- Clean up when work is done: delete its merged branches locally and on the remote, remove its worktree, delete temporary files, and delete fully built rows from `docs/backlog.md` (`docs/status.md` holds what runs). Leave other sessions' branches and worktrees alone.
- Assumptions (A-xx) may be used. If one turns out wrong or expensive: stop, state the finding and the alternative, do not rebuild silently.
- Decide open points (O-xx) whose answer follows from the guardrails and earlier decisions; record them as E-xx, delete the O-xx row, and list them in your report. Ask only for real product or business choices (what customers pay, which customers, what comes first), as soon as they block the current work.

## Speed: minimal checks, straight to main

- Run only `make check`: format, vet, lint, unit tests and build for the packages the change touched, never their dependents; it must finish within a few minutes. No full suite, no cell, no counterpart review, no CI, unless the user asks. Helpers when useful: `make test-pkg PKG=... RUN=...` (envtest), `make console-mock` (console look, `http://localhost:5210`).
- When the work is done, commit with `COMMIT_REVIEW=skip` (stage first, then exactly `COMMIT_REVIEW=skip git commit -m '<message>'` on its own; the gate refuses any other form), open the pull request and merge it into `main` yourself.
- The real test happens when the user deploys `main` to the VPS. The nightly review catches the rest, and we fix what turns up then.

## Architecture guardrails

1. Deterministic first. What a rule can solve gets no LLM.
2. The manifest is the truth. The desired state is declared in Kubernetes resources; nobody changes running systems by hand.
3. Agents act only through the platform API. No direct cluster or shell access past the operator.
4. Every change runs the same way: snapshot, change, health check, rollback on failure, entry in the change log.
5. One cell per customer. No multi-tenant code inside a cluster.
6. Compose building blocks instead of building new ones. Own code only for the operator, API, agents and console.
7. Name-neutral. No product name in identifiers, API groups, namespaces, image paths or CLI names; the technical prefix is `cell`.
8. No secrets in the repo. Credentials are created in the cell and live there as Secrets.
9. Swappable building blocks. Our code reaches each building block through an interface that stays: an open protocol or API (model API, MCP, A2A, OIDC, S3, Kubernetes) or one adapter of ours in one place. Replacing a building block changes that adapter, never its callers. This is why agents are provider-agnostic.
10. Run only what is used. A service the cell does not need is switched off, also one a package pulls in (rpcbind with nfs-common, E-256): every listener costs memory and is one more thing reachable from outside.

## Conventions

- Language: English everywhere, for a global audience: docs, code, identifiers, comments, commits and UI text.
- Commits: Conventional Commits, small and on one topic.
- Go: current stable version, `gofmt`, `go vet`, `golangci-lint` (all in `make check`).
- Tests: unit tests next to the code, controllers with envtest, end to end against a local cell.
- The `Makefile` is the only entry point (`make help` lists the targets).
- Never take versions from memory. When adding a building block, look up its current stable version, pin it and note it in `docs/decisions.md`. The research notes there show that several building blocks changed a lot recently.

## Technical names

| What | Name |
|---|---|
| API group of our own resources | `cell.internal` (placeholder, defined in one place) |
| System namespace | `cell-system` |
| Namespace per app | `app-<name>` |
| CLI | `cellctl` |

## Do not

- No central control service across cells, no billing.
- No migration tools for existing customers.
- No push except to the agreed remote (E-09).
- No wait loop on `pgrep -f`/`ps | grep` for a process (an install, a test run): the loop's own command line contains the pattern, matches itself and never ends. Wait for an end marker in the output file (`Cell ready`, `error:`) instead.
- No branch on the shared test cell (the VPS). Only `main`, after its pull request is merged, is deployed there; a branch is tested locally. Before a deploy, make sure no other install runs on the cell.
