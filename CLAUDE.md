# CLAUDE.md

Instructions for coding agents in this repo.

## What this is

A platform that runs any self-hostable software per customer in a "cell" of its own (a k3s cluster). Its own operator does everything deterministic (install, restart, back up, update, roll back). AI agents take over only what rules cannot cover, and they act only through the platform API.

## Stage: pre-alpha, ship features (read this first)

**We are pre-alpha: the product does not really work yet, and there are no users and no paying customers.** Nothing breaks for anyone when something is unstable, so stability does not matter yet. What matters is progress: build features, fast.

- No backward compatibility (E-226). Nothing keeps old releases, old settings, old data formats or what an earlier install left behind working: no migrations, no code paths for older releases, no cleanup of leftovers, no refusal of retired settings. Remove such code when you meet it. The test cell (the VPS) is moved by hand or reinstalled when a change breaks it; say in your report what to run there.
- Pre-alpha ends with the first user. From then on every change keeps existing cells working and moves them itself.
- Speed beats polish. Ship the working slice, then the next feature.
- Quality assurance is secondary and happens now and then, not on every change: the daily review (security, bugs, cleanups) runs every night and fixes what it finds on main, and the user tests `main` on the VPS by deploying it.
- You decide when a test run is worth its time. Run the least that proves the change works (see Testing). When a feature is fully done, test it once completely.
- No CI and no pull request checks. They cost time and are not wanted.
- This changes once there are paying customers. Until then, do not slow down for robustness nobody needs yet.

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

- Before the first code: a short implementation plan (files, order, risks), then build.
- Features are in `docs/backlog.md`, with the line between the platform (technical operation) and the office UI (the work). A platform feature includes its logic and its screen in the console; both are built together. The console shows only what the API delivers.
- Smallest working slice first. New logic gets a test first (red, then green); a trivial change needs none.
- When something new runs: one line in `docs/status.md` (what runs, which test or demo step shows it).
- A new architecture decision or a new dependency: an entry in `docs/decisions.md`.
- Clean up when work is done: delete its merged branches locally and on the remote, remove its worktree, delete temporary files, and delete fully built rows from `docs/backlog.md` (`docs/status.md` holds what runs). Leave other sessions' branches and worktrees alone.
- Assumptions (A-xx) may be used. If one turns out wrong or expensive: stop, state the finding and the alternative, do not rebuild silently.
- Decide open points (O-xx) whose answer follows from the guardrails and earlier decisions; record them as E-xx, delete the O-xx row, and list them in your report. Ask only for real product or business choices (what customers pay, which customers, what comes first), as soon as they block the current work.

## Testing

Run what the change needs, nothing more. Never start a cell (10+ minutes) to check a single change.

| Change | Run |
|---|---|
| Docs only | Nothing |
| Any code | `make check`: format, vet, lint, unit tests and build for the parts the change touches; seconds. The commit gate runs it on every commit. `BASE=origin/main make check` covers a whole branch |
| Controller or policy logic (envtest) | `make test-pkg PKG=./internal/controller RUN=TestName`, only the tests you touched |
| Console look, layout, texts | `make console-mock` (`http://localhost:5210`, made-up data in `console/mock/`, E-110); add fixtures there when a view lacks data, restart the mock after changing them |
| Feature fully done | `make test` once (10-20 min). Only if the feature needs a running cell: `make cell-up`, then `make e2e RUN=TestName` for the touched flows |

`make demo`, `make dr-test`, `make db-test` and `make vm-test` are for when you change exactly what they cover.

## Commit review: optional

The commit gate always runs the secrets scan and `make check`. The counterpart review on top (GPT 6.2 Sol at xhigh) is optional here: skip it whenever it is not worth the time. Stage first, then run exactly `COMMIT_REVIEW=skip git commit -m '<message>'` on its own (single quotes, no `-C`, nothing chained); the gate refuses any other form.

Why: in the last two weeks a review took about 1 to 3 minutes when it passed and about 3 to 5 when it blocked. Blocks were frequent (over 250 blocked rounds), and each one costs another round of fixes and another review. That was about 15 hours of waiting in two weeks.

Use the review only for critical code: authentication and authorization, secrets handling, input from AI agents or API callers that reaches the cluster or a shell, backup and restore, data loss paths. Skip it for everything else (features, console, docs, tests, refactors). The skip is refused while a review that blocked a commit is still open: fix those findings first.

## Review findings: fix what is worth it

A finding from any review (the commit gate, a counterpart review, the daily review) gets fixed when it can happen in realistic use and the fix is worth its code: simple, maintainable, efficient, no new tech debt. Do not build complicated code for an unrealistic edge case (a hostile caller, an exotic environment, a failing system call, a variant of a finding already fixed). Name such a finding and the reason in your report instead; a real but rare limit that stays goes into the matching E-xx.

The number of review rounds does not matter. Keep going until the reviewer is satisfied, as long as each fix passes this bar.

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
- No branch on the shared test cell (the VPS). Only `main`, after its pull request is merged, is deployed there; a branch is tested locally. Before a deploy, make sure no other install runs on the cell.
