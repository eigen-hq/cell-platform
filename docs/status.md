# Status

What the platform can do today and how it is verified. One line per capability: what runs and which test, demo step or measurement shows it. Details are in git history and docs/decisions.md.

## Overview

- Last updated: 2026-12-04
- `make demo` runs the target demo against the local cell (steps 2 to 6, each an end-to-end test with a log); step 1 on a fresh VM is `make vm-test`
- Open questions are in `decisions.md`

## Demo

This walkthrough runs without manual work:

1. Fresh VM, one command, and a few minutes later the cell is up.
2. Three apps are installed and are usable at once with single sign-on.
3. One app is broken on purpose. The Ops agent finds the cause, proposes the repair and, after approval, restores the app.
4. An update fails and is rolled back automatically, without data loss.
5. A previously unknown app is packaged and installed by the agent.
6. An MCP client sees the tools of the installed apps through a single endpoint.

## What runs

### Cell by command

Status 2026-11-19:

| Check | How | Result |
|---|---|---|
| Fresh VM to login page | `make vm-test`: Ubuntu 26.04.1 LTS in Lima, 4 vCPU, 8 GiB | 522 s total (149 s VM start incl. image download, 373 s installation) |
| Idempotent | second run of `install.sh` or `make cell-up` | passed (`make vm-test`, `make e2e`) |
| Snapshots | `make vm-test`: PVC on Longhorn, `VolumeSnapshot` `readyToUse` | passed |
| Local cell | `make cell-up` from nothing, images cached | 234 s |
| Resources, empty cell (VM) | `free -m`, `kubectl top` after 60 s idle | 3.4 GB used, 4.5 GB available, 0.36 CPU idle; the identity alone 965 MiB (authentik, before E-235), Longhorn about 450 MiB |
| Resources, empty cell (local) | `kubectl top` | pods 1.05 GiB, node 2.6 GiB (without Longhorn) |
| Automatic address (E-55) | unit tests `internal/names`, `TestACMEAccounts`, `deploy/lib_test.sh` | passed (2026-11-25); not yet: real certificate via Hetzner DNS and Let's Encrypt (needs a zone and a token) |
| Mesh (E-56) | local cell with mesh set up by hand, mesh section of `bootstrap.sh`, `make vm-test`, `deploy/lib_test.sh` | passed (2026-11-25); `make vm-test` with mesh 777 s, second run unchanged; not yet: device login through the browser, clients outside the cell |
| Machine network separate from the address of the cell (E-57) | `bash -n`, `deploy/lib_test.sh` | open: to be shown on the two VPS with a private network |
| Install with little manual work (E-58) | `bash -n`, `shellcheck`, `deploy/lib_test.sh` | open: prompt, DNS check and password display to be shown on the VPS |
| One-command install from the latest release, output as steps with a log (E-59) | `bash -n`, `shellcheck`, `deploy/lib_test.sh` (also `wait_ready`), `make test`, `make e2e`, `TestBootstrapIdempotent`; image GC checked on the test cell (2026-11-29, E-104) | passed (2026-11-29); disk 57 % before, 55 % after an update; not yet: `get.sh` against the published release and the installation on the VPS |
| Platform image built on GitHub for amd64 and arm64 (`ghcr.io/eigen-hq/cell-operator`); the install pulls it, needs no Docker, and a release names it by digest under its signature (E-216) | `deploy/lib_test.sh` (release, `get.sh`), `bash -n`, `shellcheck` | passed locally (2026-12-02); the workflow builds on GitHub, release v0.4.0 (2026-12-04) names its image by digest; not yet: a pull on the test cell |
| An update keeps the release before until the new one is healthy and goes back to it on failure (E-180) | `bash -n`, `shellcheck`, `deploy/lib_test.sh` (fake releases with stub installers) | passed locally (2026-12-02); not yet: a failed update going back on a real cell |
| Signed releases and pinned downloads (E-65) | `bash -n`, `shellcheck`, `deploy/lib_test.sh` (throwaway keys, simulated GitHub) | passed locally; v0.4.0 signed and published on 2026-12-04, get.eigen-platform.com serves the matching `get.sh`; open: an install from it, pinned k3s download, manifests and Flux on a real cell (daily run) |
| Backup target in the console and through the API (E-60) | `go test` (API, operator), `npm run check`, envtest suite in the daily run | open: probe against real S3 (Hetzner Object Storage) and the view in both tones on the VPS |
| Backup retention in days for the cell, set in the console's Backups view (E-174) | `go test ./internal/api` (`TestBackupRetention`), envtest `TestAppRetention`, `TestBackupScriptRetention` (restic calls of the script), `TestBackupPrunesRecords`, `TestBackupRetention`, `TestRestoreChecksBackupBeforeStop`, `TestBaseBackupJobMatchesStore`, `TestArchiveStores`, `npm run check`, `make console-mock` | built; not yet: `make e2e` and `make dr-test` on a fresh cell |
| Database backups and WAL encrypted in the cell (E-67) | `TestGatewayProxy`, `TestArchiveStores`, `TestStoppedAppGetsNewBackupResources`, `TestScheduledBackup` | built; not yet: `make e2e` on a fresh cell, `make dr-test` |
| Backup targets over https only (E-68) | `internal/cell/testdata/endpoints.txt` (30 cases) with `go test ./internal/cell` and `deploy/lib_test.sh`, `go test ./internal/api`, envtest `TestBackupTargetCheck`, `npm run check`, `bash -n`, `shellcheck` | built; not yet: `make e2e` with `CELL_BACKUP_S3_PRIVATE_NETWORK=true` (`TestBootstrapIdempotent`), installer rerun on the two VPS cells (daily run) |
| A target named again by the installer goes through the operator (E-69) | `deploy/lib_test.sh` with fake `kubectl`, `bash -n`, `shellcheck`, envtest `TestBackupTargetCheck` | built; not yet: `make e2e` (`TestBootstrapIdempotent`), installer reruns on the two VPS cells (daily run) |
| Backup targets SFTP (Storage Box), WebDAV and SMB in the console and through the API (E-121) | `go test ./internal/cell`, `go test ./internal/api`, envtest `TestBackupTargetSFTP`, `TestScanHostKeys`, `TestCheckJob`; `npm run check`; form on `make console-mock`; on the test cell (2026-12-01) a Hetzner Storage Box on port 22: check passed with its host key, the first backups of Nextcloud and Forgejo (volumes and database) and continuous WAL archiving went to it, and a scratch pod read Nextcloud back from it: `restic restore` of the volume (900 MiB) plus `restic check --read-data` without errors, `barman-cloud-restore` of the database and `barman-cloud-wal-restore` of a WAL segment; restores of Forgejo and Nextcloud through the operator from the box (`TestBackupAndRestore`, 2026-12-02) | open: SMB and WebDAV against real servers; the view in both tones on the VPS |
| The installer takes only an S3 bucket or no backup target (E-123) | `deploy/lib_test.sh`, `bash -n` | the test cell moved from `/var/lib/cell-backups` to the Storage Box on 2026-12-01 |
| Post-quantum TLS: every https host of the cell agrees on the hybrid key exchange X25519MLKEM768 (E-249) | e2e `TestPostQuantumKeyExchange`; probe with a Go client that offers only X25519MLKEM768 against the test cell (api, auth, console, git, mcp, mesh, models) | probe passed on the test cell (2026-12-04); the e2e test not yet run; mail on 465 and 993 probed from the server itself (2026-12-04); from outside the mail server had banned the prober's address (E-250) |

### Cell across several machines

Further machines join through the platform (E-42, E-44).

Status 2026-11-24:

| Check | How | Result |
|---|---|---|
| Second machine joins | `make vm-test`: two fresh VMs (Ubuntu 24.04.5 LTS in Lima), `POST /v0/nodes/joins` | joined in 21 s; both nodes ready |
| Connected, encrypted | `flannel-wg` on both machines, pod to `cell-api` across machines | passed |
| Image without registry | pod with the platform image on the second machine | passed |
| Join key for one machine (E-64) | `internal/api` `TestJoin`, `TestJoinScriptKey`; envtest `deploy` `TestJoinKeyPolicies`; `internal/controller` `TestJoinKeyDeletedOnJoin`; `machines.spec.ts`; console type check | passed (2026-11-26); not yet: prompt on a real terminal, agent restart after its key is gone (daily run) |
| Storage on the second machine | Longhorn volume and snapshot | passed |
| Server installation | `make vm-test`, first machine | 47 s VM start, 438 s to the login page; second run changes nothing |
| Resources | `kubectl top` after 60 s idle | server 3.6 GiB, agent 0.8 GiB |
| API and key | `make test`, `TestNodes`, `TestJoin` against `api/openapi.yaml`, policy `cell-api-join-keys` | passed |
| Full `make e2e` on two machines (2026-11-27, again 2026-12-02 on main 755ecc9) | test cell (Hetzner 4 vCPU/8 GiB server, ARM agent, ACME certificates, a live Ops agent) | passed; `TestCellCAConstraints` skips with public certificates; on 2026-12-02 `TestMCPGateway` lost its task to the live Ops agent and passed once it paused Ops like the other agent tests |
| Own address for 80/443 (E-53) | Ubuntu VM (Lima), `install.sh`, `node.sh` | passed (2026-11-25); not yet: full `make vm-test` (daily run) |

### App manifest and operator

Status 2026-11-19: Helm through Flux (E-18), manifest sharpened (`app-manifest.md`).

| Check | How | Result |
|---|---|---|
| App from manifest, subdomain, SSO without manual steps | `make e2e`, `TestReferenceApps` | passed for Forgejo, Nextcloud, custom-build placeholder |
| Delete pod | `TestReferenceApps` | passed |
| Removal keeps data | `TestReferenceApps` | passed |
| Apps isolated (E-45) | `make e2e`, `TestReferenceApps`; envtest (`helm-deployer`) | passed (2026-11-25); full `make e2e` 15 min green |
| Narrow rights of operator and API (E-70) | `go test ./deploy`: `TestRightsAllowlist`, `TestRightsAllowlistRejectsBroadRights`; envtest `TestRightsStayOutOfOtherNamespaces`, `TestOperatorScopePolicy`; `TestNodes` | passed (2026-11-26) |
| Operator logic | `make test`: envtest with a real API server | passed |
| Login proxy wait outside the deadline (E-75) | envtest `TestLoginProxyWait`, `TestHealthDeadline` | passed; not yet: a real outpost delay on a fresh proxy app (daily run) |
| Apps of several containers, resources, architectures (E-112) | `go test ./internal/controller -run 'TestExtraContainers\|TestMergeEnv\|TestHelmArchitecture'` | passed (2026-11-29); not yet: a real Compose app with a worker (daily run) |
| A cache of the app's own (E-111) | `go test ./internal/controller -run 'TestCacheWorkload\|TestRolledOut\|TestCacheRemovalRetries'` | passed (2026-11-29); not yet: a real app on the cache (daily run) |
| Deploys from an image, personal and company (E-186, E-190, E-194, E-196, E-197) | envtest `go test ./internal/controller -run 'TestDeploy\|TestByPolicy'`; `go test ./deploy -run TestChangeAndDeployPolicies`; `go test ./internal/api -run TestDeploys` | passed (2026-11-30) |
| Sources and builds in the cell (E-187, E-188, E-198) | `go test ./internal/controller -run 'TestDetect\|TestDeployBuildsFrom\|TestBuildJobLanguage\|TestDeployCompany\|TestRights'`; `go test ./internal/api -run TestUploadDeploy` | unit tests passed (2026-12-01); not yet: a real clone, build and pull on the cell (A-25, A-26, A-28) |
| Run again and updates from source (E-195) | `go test ./internal/controller -run 'TestDeployRunAgain\|TestByPolicy\|TestApprovalWithinScope'` | unit tests passed (2026-12-01); not yet: a real new commit on the cell |
| Egress of personal apps (E-191, A-24) | `go test ./internal/controller -run TestPersonalEgress` | unit test passed (2026-12-01); enforcement proven on the test cell (A-24); not yet: the namespace-wide selector (cache pods too, 2026-12-02) on a cell |
| Credentials only a person knows (E-199) | `go test ./internal/controller -run 'TestDeployWaitsForCredentials\|TestExtraContainers'`; `go test ./internal/api -run TestDeployCredentials` | unit tests passed (2026-12-01); not yet: a run on the cell |
| Deploys in the console (E-186, E-195, E-199) | console `npm run check`, `unit/deploy.test.ts`; walked on `make console-mock` | passed on the mock (2026-12-01); not yet: cancel, a personal start, *Update from source*, *Make it a company app*, a real cell |
| A deploy's setup before it starts (E-255): building blocks as switches, sign-in, ports, names, storage, settings, secrets; applied to the found and the packer's manifest | `go test ./api/v1alpha1 -run TestSetup`; envtest `go test ./internal/controller -run TestDeploySetup`; console `npm run check`, walked on `make console-mock` | unit tests passed (2026-12-05); not yet: a real deploy on the cell |
| Personal apps: owner, namespace, expiry (E-189, E-192) | envtest `go test ./internal/controller -run 'TestDeployImagePersonal\|TestPersonalAppForeignNamespace\|TestExpiry'`; `go test ./internal/keycloak` `TestLive` (against a Keycloak) | passed (2026-11-30); not yet: the login's sign-in events on the cell (A-27) |
| Local run times | first installation including image download | custom-build placeholder 10 s, Forgejo about 2 min, Nextcloud about 2 min |
| Ports beyond the web port per app (E-214): opened on the cell's address, reserved once per cell, kept off the machine's and other apps' ports and the login, in the mesh's rules, decided by an admin | `go test ./internal/controller` `TestAppPorts`, `TestPortOffHostListeners`, `TestPortNameClash`, `TestPortFollowsService`, `TestPortServiceStable`, `TestSkipsLogin`, `TestLoginPortsCloseDuringChange`, `TestMeshPolicy`, `TestDeployImageUDPPorts`, `TestPortsNote`, `TestDeployRunAgainKeepsPortMappings`; `TestOpensPorts`, `TestServiceName`, `TestPortValidation`; `TestListening`; `deploy` `TestExternalIPPolicy`; `internal/api` `TestUpdateChecksManifest`, `TestViewAppHidesStalePorts`; console `unit/ports.test.ts` and `make console-mock` | passed (2026-12-03); not yet on a cell with an outside address (the local cell has none) |
| Shared TURN server per cell (E-252): coturn on the cell's address for every app with `needs.turn` (UDP/TCP 3478, TLS at `turn.<domain>` on 443), relay only to the internet and the cell's address; the mesh's STUN on UDP 41478; the CRD refuses only the ports the cell's services take | `go test ./internal/controller` `TestAppTurn`, `TestPortValidation`, `TestDeployImageUDPPorts`; `deploy/lib_test.sh` | passed (2026-12-04) |
| TURN secret per app and relay guard (E-257): each app's own secret in coturn's database, revoked with the app; the relay kept off the machine's own UDP services; secrets refused as settings | `go test ./internal/controller -run TestAppTurn` (envtest), `go test ./internal/api -run TestDeploys`, `go test ./internal/cell -run TestSecretName`, console `unit/deploy.test.ts`; coturn 4.19.2 and the nftables rule in docker (secrets added and deleted live, relay to a host listener 100 % lost, relay to relay passes) | passed locally (2026-12-05); not yet: a call on the cell |
| Extra hosts per app (E-228): http hosts on the app's Ingress, tcp hosts as TLS on port 443 to the plain service, with the app's certificate, reserved once per cell, decided by an admin, shown in the console | envtest `TestAppHosts`, `TestHostValidation`; `TestOpensHosts`; `internal/api` `TestAppChanges`; `make console-mock` (Meet) | passed locally (2026-12-03); not yet on a cell |

### Day-2 operations

Status 2026-11-19: backups through barman-cloud and restic (E-23 to E-28), local backup target next to the cell.

| Check | How | Result |
|---|---|---|
| Restore in a fresh cell | `make dr-test` | passed; about 12 min including rebuild of the cell |
| Restore in the same cell | `make e2e`, `TestBackupAndRestore` | passed; about 100 s each for Forgejo and Nextcloud |
| Backups through the gateway (E-47) | `make e2e`, `TestBackupAndRestore`, `TestAppSecret` | passed (2026-11-25) |
| Failed update | `make e2e`, `TestFailedUpdateRollsBack` | passed; rollback after the 90 s health deadline |
| Slow Flux does not roll back an update; removal drops the app's TLS Certificate (E-200) | `go test ./internal/controller` `TestHelmReady`, `TestHealthWindowWaitsForFlux`, `TestImageAppLifecycle`, `TestHelmApp` | passed (2026-12-02); not yet seen on a cell |
| Failed restore change rolls back to its safety backup (E-185) | `make test-pkg PKG=./internal/controller RUN=TestRestoreChange`: `TestRestoreChangeDatabaseUnrecoverable`, `TestRestoreChangeVolumesFail`, `TestRestoreChangeSnapshotGone`, `TestRestoreChangeRollbackFails`; unit tests `TestRecoveryFailed`, `TestLookupScript`, `TestResticJobReportsItsError` | passed (2026-12-02); not yet seen on a cell |
| Change log | `make test` (envtest), `make e2e` | passed |
| Control logic | `make test` | passed |
| Restart as a change (E-73) | `make test`: `TestRestartChange`, `TestChangeActionValidation`; `internal/api` `TestAppChanges`; `make e2e` `TestRestart` (compiled with `go vet -tags e2e`) | passed (2026-11-26); not yet: `TestRestart` on a cell (daily run) |
| The agent follows its change (E-109) | `TestNewsOfAChangeThatChangedNothing`, `TestChangeFollowedByItsTask`, `TestChangeFollowWaitsForTheAgent`, `TestChangeFollowFallsBackToDiagnose`, `TestFollowUpWaitsForTheAnswer`, `TestFollowUpAfterTheNews`, `TestFollowedRestartFails`, `TestPackageTaskHandsItsChangeOn`, `TestPausedAgentHandsItsChangeOn`, `TestFollowedFailedChangeAsksNoAgent`, `TestChangeWarnings`, `TestBrokenRollbackOfAFollowedChange`, `TestHealthOfAFollowedRestart`, `TestUnfollowedChangeWarnsThroughItsTasks`; api `TestFinishReceipt`; `internal/agent` `TestPlainAnswerToNewsFails`, `TestFailedChangesEndProposals` | passed locally (2026-11-30) |
| Reject with a reason the agent hears: the reason is kept on the change (admins read it), and the proposing task hears the rejection once as the person's reply (E-178) | `go test ./internal/api` `TestRejectReason`; `make test-pkg PKG=./internal/controller RUN=TestRejectionWakesItsTask`; `npm run check`; `make console-mock` (decline with a reason, "Why declined" on the change) | passed locally and on the mock (2026-12-02) |
| Checks on a change (E-108) | `TestChangeChecksPass`, `TestChangeCheckFailureRollsBack`, `TestChangeCheckInconclusive`, `TestChangeCheckWatch`, `TestChangeCheckWatchEndsWithNextChange`, `TestChangeCheckLateReconcile`, `TestChangeChecksWaitForHealthyApp`, `TestChangeCheckSparseShortSpan`, `TestChangeCheckWholeMinutes`, `TestChangeCheckFirstMinuteSurvivesStoreError`, `TestChangeCheckCountsSamples`, `TestChangeCheckSparseSamplesBeforeStart`, `TestFailedInstallIsTheAppsChange`, `TestChangeCheckRestartsByStartTime`, `TestChangeCheckRestartsInPods`, `TestChangeCheckLateUnhealthy`, `TestChangeActionValidation`; `internal/api` `TestAppChanges`, `TestViewerRedaction`; `make e2e` `TestChangeChecks` | passed locally (2026-11-29); test cell (2026-11-29): `TestChangeChecks` 600 s |
| Cell health: the operator checks machines, their container runtime (pods that do not stop, runtime errors the kubelet reports again and again), Kubernetes and the platform's services every minute; findings count after their grace and show in `GET /v0/health`, the console (Overview, Machines) and `cellctl status`; `GET /v0/health/public` answers ok, degraded or down (E-212) | `go test ./internal/health ./internal/controller -run TestHealthChecker ./internal/api -run Health ./deploy`; `make console-mock` | passed locally (2026-12-03); not yet: on a live cell |
| A disk past the image cleanup line (65 %) with no unused image left warns as `disk/<machine>` instead of failing the runtime and degrading the cell (E-251) | `go test ./internal/health -run TestRuntimeOfAMachine` (fails without the change); `npm run check` | passed locally (2026-12-04); the test cell showed the false failure since 03:32 that day |
| Cell incident to the ops agent and IT: a degraded cell opens one diagnose task about the cell (no app) per incident and mails the admins once; a failure that comes back within the hour is the same incident, and apps it takes down mail nobody while it lasts (E-212) | `go test ./internal/health -run TestTrack ./internal/controller -run 'TestHealthChecker|TestWarnings'`; `npm run check` | passed locally (2026-12-03); not yet: on a live cell |
| Platform update to the joined machines: the DaemonSet `cell-node` runs this release's `node.sh` on every machine but the server, one after the other, with the settings of its join; a failed run shows in the health checks (E-213) | `deploy/lib_test.sh` (`join_settings`); test cell (2026-12-03): busybox `nsenter` + `systemd-run` on `slider-1` (arm64) runs on the host and hands back output and exit code; a DaemonSet created with waiting pods, then changed, rolls one machine after the other | not yet: a full update of `slider-1` with the next deploy of main |
| Machine watchdog: a timer on every machine restarts k3s that does not run or whose kubelet or container runtime does not answer, and on the operator's mark for pods that do not stop; then it reboots, at most once an hour and 3 times a day, and the operator mails each reboot and the stop at its limits (E-212) | `deploy/lib_test.sh` (`watchdog_`); `go test ./internal/health -run TestRuntimeOfAMachine ./internal/controller -run TestHealthCheckerTalksToWatchdogs` | passed locally (2026-12-03); not yet: on a live cell (a real reboot) |
| Move apps off a dead machine: an admin declares a machine gone after 30 minutes away; the operator marks it out of service and restores each app that had a volume on it alone from its last backup, what no backup holds starts empty; declaring it again retries a move that failed (E-229) | `go test ./internal/controller -run "TestLostVolumes|TestHealthCheckerMovesAppsOff|TestRestoreMove|TestRestoreRetriesFailedMove|TestMoveEndsOnlyItsHold|TestChangeGivesWayToMove|TestRestoreGivesWayToMove|TestRestoreKeepsScaledDownClaims|TestRestoreMoveWaitsOnlyForWhatCanCome|TestFailedMoveSkipsMovesThatRecordedNothing"`; `go test ./internal/api -run TestDeclareGone`; `make console-mock` (Machines, m4) | passed locally (2026-12-03); on the test cell (2026-12-04): `slider-1` stopped, declared gone after 30 minutes, journal, nextcloud and notes restored from their last backups within 2 minutes, forgejo's database moved with its data, the machine rejoined and lost its mark |
| Second copy of an app's data, per app: the operator keeps two Longhorn copies of each of the app's volumes on different machines and moves its pods off a machine that is down at once; the API refuses it for personal apps, without Longhorn and with fewer than two machines, and names the extra disk; the app page shows state and cost and asks before turning it on or off (E-244, E-246) | `make test-pkg PKG=./internal/controller RUN='TestKeepCopies|TestMoveCopied'`; `go test ./internal/api -run TestSecondCopy`; `make console-mock` (memos, nextcloud) | passed locally (2026-12-04); a real machine loss on the test cell not shown yet |
| Platform data on the first machine: the platform's databases, mesh, mail, metrics and registry run on the cell's server, and Longhorn keeps each volume's replica where its pod runs (E-233) | `go test ./deploy -run TestPlatformOnFirstMachine` | passed locally and on the test cell (2026-12-04): the platform kept running and lost no data while `slider-1` was away |
| Platform on the first machine, apps on the others: every platform workload, the controllers of its building blocks, Traefik, CoreDNS and the apps' login proxies run on the cell's server; apps prefer joined machines (E-240) | `go test ./deploy -run TestPlatformOnFirstMachine`; `go test ./internal/controller -run 'TestPlacement|TestHelmArchitecture'` | passed locally and on the test cell (2026-12-04): `slider-1` runs only apps, DaemonSets and its Longhorn instance manager |
| Longhorn volumes attach again after an instance manager died: iSCSI sessions to a gone instance manager give up within about 20 minutes instead of blocking the volume on that machine forever (E-242) | `deploy/node.sh` (System packages); on the test cell: Forgejo's database volume on slider-1 | passed on the test cell (2026-12-04): three stale sessions gave up about 18 minutes after the deploy, Forgejo's database volume attached and its database runs |
| A failed Helm install or upgrade is tried again every five minutes instead of stalling for good (E-243) | `go test ./internal/controller -run TestRestoreStartNeedsDeployedRelease` | passed locally (2026-12-04); not yet: a failed then retried release on a live cell |

### Platform API

Status 2026-11-19: `cell-api` (E-29), approvals through the API (E-30), `ChangeRequest` actions (E-31).

| Check | How | Result |
|---|---|---|
| Apps and operations only through the API | `make e2e`, `make dr-test` | passed |
| Approvals | `make e2e`, `TestChangeApproval` | passed |
| Access | `make e2e`, `TestAccessGroups` | passed |
| OpenAPI file up to date | `make test` | passed |
| Control logic | `make test` | passed |
| System mail and invites (E-79) | `go test ./internal/api` `TestMailAndInvites`; `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./deploy`; `npm run check` (`unit/row.test.ts`) | unit tests passed (2026-11-26); test cell (2026-11-26) and console as admin (2026-11-26, v0.3.1-13) passed; not yet: a public mail provider |
| Model gateway and provider settings (E-80) | `go test ./internal/controller` `TestModelsConfig`, `TestEnsureAgentAccount`; `go test ./internal/api` `TestSetModels`, `TestCheckModels`; `go test ./internal/agent` `TestNoProvider`; `npm run check`; local gateway run | passed (2026-11-26); test cell (2026-11-27) with Anthropic and Haiku 5.5: diagnose task Succeeded in 7 API steps; not yet: parsed mode forwarding Anthropic beta headers, prompt caching and effort; an OpenAI-compatible provider (daily run) |
| Model access for apps, usage and limit (E-81) | `go test ./internal/controller` `TestModelsConfig`, `TestImageAppLifecycle`; `go test ./internal/api` `TestModelsUsageAndLimit`; local gateway run | passed (2026-11-26); test cell (2026-11-27) passed |
| Warnings to IT by mail (E-82) | `go test ./internal/controller` `TestWarnings`, `TestMailSettingsRoundTrip`, `TestMailSync`; `go test ./internal/api` `TestMailAndInvites` | unit tests and test cell passed (2026-11-26); not yet: a task the operator opens for a real failing app |
| The cell's own mail server (E-84; Stalwart in place of Postfix since E-120) | `go test ./internal/api` `TestOwnMail`, `TestCheckDelivery`; Postfix image in Docker | unit tests passed (2026-11-27); test cell (2026-11-27, v0.3.1-18); not yet: delivery to a real mailbox (needs port 25, PTR and DNS records) |
| Identity: Keycloak and oauth2-proxy, branded sign-in (E-235) | `go test ./internal/keycloak` `TestLive` (against a Keycloak 26.8.2 container); `go test ./internal/api ./internal/controller ./deploy`; e2e `TestConsoleLogin`, `TestAccessGroups`, `TestReferenceApps`, `TestPeople` | unit and live adapter tests passed (2026-12-04); test cell (2026-12-04, main c5c02ee): `TestConsoleLogin`, `TestAccessGroups`, `TestPeople` passed, `TestReferenceApps` whoami and nextcloud passed; forgejo passed in full on main cd8b518 (2026-12-04) |
| People and groups in the console | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./internal/api` `TestRemoveUser`, `TestUpdateUser`; `npm run check`; `go test -tags e2e` `TestPeople` | unit tests passed (2026-11-26, name and address 2026-11-29); test cell (2026-11-27, v0.3.1-18; 2026-11-30, v0.3.1-129) passed |
| Action record and audit log with export (E-118) | `make db-test` `TestDBActions`; `go test ./internal/store` `TestMemoryActions`; `go test ./internal/api` `TestActionRecordKeepsInternalErrorsOut`, `TestRecordRuns`, `TestActionRecord`, `TestActionRecordKeepsRefusals`; `npm run check` (`unit/audit.test.ts`); e2e `TestRoles`; Playwright `roles.spec.ts` | unit tests passed (2026-11-30); test cell (2026-11-30, v0.3.1-129) passed |
| Mailboxes on the cell's own mail server (E-120) | `go test ./internal/api` `TestMailboxes`, `TestOwnMail`, `TestAddressDuringInvite`; a lock, reset or removal holds the mail server closed until the passwords are revoked (E-215): `go test ./internal/api` `TestMail*`, `go test ./cmd/api` `TestKeepMailDrainsDuringSetup`, `TestServeBeforeIdentity`, `go test ./internal/cell` `TestMailClosed`, `go test ./deploy` `TestMailRevokeGate`, `TestAPISecretPolicy`, `TestMailGatePolicy`; `go test ./internal/stalwart` `TestErrors`, `TestRevokeMany`; `deploy/lib_test.sh` (server only on the cell's own address, E-122); `npm run check`; Stalwart v1.2.2 in Docker; our build without enterprise code (E-208) on a fresh store with the adapter, arm64 and amd64 | passed (2026-11-30); test cell (2026-11-30, main 9089144): `mail-tls` from Let's Encrypt, mailbox, app password, IMAP 993, submission 465, invite delivered, DKIM-signed; over the internet (2026-12-01): IMAP and 465 from outside, port 25 with STARTTLS, spam filter works; PTR check fixed (reverse zone of a public ingress address goes to public DNS, CoreDNS 1.14.7 in Docker); port 25 offers the login after STARTTLS (E-150, main ddf4f3e, 2026-12-01): no login before TLS, login then mail to an outside address accepted, without a login an outside address still refused (5.7.1) and an own address accepted |
| Auditors and managers (E-119) | `go test ./internal/api` `TestRoleOf`, `TestGrantedRoutes`, `TestAuditor`, `TestManagerDecides`, `TestViewerRedaction`; `make test` envtest `TestApprovalWithinScope`; `npm run check` (`unit/change.test.ts`); e2e `TestRoles`; Playwright `roles.spec.ts` | unit tests passed (2026-11-30); test cell (2026-11-30, v0.3.1-129) passed |
| Departments and teams (E-117) | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./internal/api` `TestIdentity`; `npm run check`; e2e `TestPeople` | unit tests passed (2026-11-30); test cell (2026-11-30, v0.3.1-129) passed |
| Login policy: second factor required, password length (E-116) | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./deploy` `TestInviteSetsOnlyThePassword`, `TestBlueprintsRemoveOnlyWhatIsThere`; `go test ./internal/api` `TestLoginPolicy`; `npm run check`; e2e `TestPeople` | unit tests passed (2026-11-29); test cell (2026-11-30, v0.3.1-129) passed |
| Security overview: admins, no second factor, unused accounts (E-115) | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./internal/api` `TestSecurity`; `npm run check`; e2e `TestPeople` | unit tests passed (2026-11-29); test cell (2026-11-30, v0.3.1-129) passed |
| Account help: reset link, second factor, sign-out, lock (E-114) | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./internal/api` `TestAccountHelp`; `npm run check`; e2e `TestPeople` | unit tests passed (2026-11-29); test cell (2026-11-30, v0.3.1-129) passed |
| Containers on Ubuntu 26.04 machines (E-83) | `deploy/lib_test.sh`; test cell (2026-11-26) | passed (2026-11-26); not yet: a fresh join of such a machine |

### Ops agent

Status 2026-11-19: agent service (E-32), own model and key (E-33), `Task` resource (E-34), dry-run install (E-35). Helm charts are O-15.

| Check | How | Result |
|---|---|---|
| Scenario A | `make e2e`, `TestAgentRepairsApp` | passed |
| Scenario B | `make e2e`, `TestAgentPackagesApp` | passed |
| Every step in the log | `make e2e`, `make test` | passed |
| API creates no apps | `make e2e`, `TestAPICannotCreateApps` | passed |
| Agent | `make test` (scripted model) | passed |
| Own model client (E-94) | `go test ./internal/agent` `TestPackage`, `TestCutTurn`, `TestDiagnose`, `TestTokenLimit`; `go test ./internal/controller -run TestModels` | passed locally; test cell (2026-11-27, Haiku 5.5): scenarios A and B passed; not yet: an OpenAI-compatible model |
| Tools from the API contract (E-96) | `go test ./internal/agent` `TestOperations`, `TestRequest`, `TestDiagnose`, `TestPackage` | passed locally; test cell (2026-11-27, Haiku 5.5): scenarios A and B passed |
| Agents as accounts (E-97) | `go test ./internal/controller -run TestAgent`, `TestAgentTaskFinishedMeanwhile`, `TestAgentTasksAfterListFailure`; `go test ./internal/keycloak` `TestLive` (against a Keycloak); `go test ./internal/api -run TestAgentSpec`; `go test ./internal/agent -run TestAgentSpec` | passed locally; test cell (2026-11-27): *ops* and *packer* ran scenarios A and B in `make e2e`; not yet: model usage per agent in the console |
| Transcripts in the platform database (E-98) | `go test ./internal/api -run TestTranscripts`; `go test ./internal/agent` `TestTranscriptPosts`; `make e2e` `TestAgentRepairsApp`; `npm run check` | passed locally; test cell (2026-11-27) |
| Follow-ups and questions (E-99) | `go test ./internal/api -run TestReply`, `TestReplyNarrowed`; `go test ./internal/agent` `TestFollowUp`, `TestAsk`, `TestReplyAfterRestart`; `go test ./internal/controller -run TestAgentTaskOpenWork`; `make e2e` `TestAgentRepairsApp`; `npm run check` | passed locally; test cell (2026-11-27) |
| Structured answers (E-100) | `go test ./internal/api -run TestFinishAnswer`; `go test ./internal/agent` `TestAnswer`, `TestAnswerWhileAsking`; `npm run check` | passed locally; test cell (2026-11-27) |
| Memory across tasks (E-105) | `go test ./internal/api -run TestNotes`; `go test ./internal/agent -run TestMemory`; `go test ./internal/store`; `make db-test` (Postgres 18.7); `go test -tags e2e -run TestAgentRemembers`; console suite (Memory spec) | passed (test cell 2026-11-29, build 4a390f5) |
| Live progress: the model streams, the task's own stream shows its run, steps, thought and text as they come, the console's task page follows it (E-248) | `go test ./internal/agent -run 'TestStream'`; `go test ./internal/api -run TestTaskStream`; `npm run check` (`unit/live.test.ts`); `make console-mock` | passed locally (2026-12-04); not yet on the test cell against the real gateway |
| Live progress, first slice (E-106) | `go test ./internal/api -run TestTaskEvents`, `TestGrownUnread`; `go test ./internal/agent -run TestWakes`; `npm run check`; `go test -tags e2e -run TestAgentRemembers`; console suite | passed (test cell 2026-11-29, build 9b6782b); console suite 17 of 17 on the second run |
| Stop a task (E-101) | `go test ./internal/api -run TestStop`; `go test ./internal/agent -run TestStop`; `npm run check`; e2e `TestAgentRepairsApp`, `TestConsoleLogin`; Playwright `the admin stops a task` | passed locally; test cell (2026-11-27, 2026-11-28); a stopped agent logged *ended elsewhere* within 2 s |
| Packaging several services (E-112, E-111) | `go test ./internal/agent -run TestPackageServices` | passed (2026-11-29) |
| Install from an own manifest file | `go test ./internal/api -run TestInstallFromManifest`; `npm run check` | passed; test cell (2026-11-27) |
| Ask tasks (E-85) | `go test ./internal/api` `TestCreateTask`; `npm run check`; test cell with Haiku 5.5 | passed (2026-11-27) |
| Context index (E-147), shared with single people (E-161) | `go test ./internal/api -run TestContext`; `go test ./internal/store -run Context`; `make db-test` | passed locally (2026-12-01) |
| Own apps write documents, tickets and people to the context index with a key of their own; people read them as the app shares them (E-239) | `go test ./internal/api -run TestAppDocuments`; `go test ./internal/store -run Context`; `make db-test`; `make test-pkg PKG=./internal/controller RUN=TestImageAppLifecycle` | passed locally (2026-12-04); not yet on a cell |
| Third-party apps in the context index: documents the app checks per person are shown only as its `contextCheck` answers (none when it does not answer), and a connector lists the app's ids to delete what is gone (E-241) | `go test ./internal/api -run TestAppDocumentsChecked`; `make db-test`; `make test-pkg PKG=./internal/controller RUN=TestContextCheckNeedsLogin` | passed locally (2026-12-04); not yet on a cell, no reference connector |
| Agent to agent, A2A 1.0 (E-145, E-146) | `go test ./internal/api -run 'TestA2A|TestRemoteAgents'`; `go test ./internal/agent -run TestAsk` | passed locally (2026-12-01) |
| A2A streaming (`SendStreamingMessage`, `SubscribeToTask`) and push notifications to public https URLs, inbound (E-238) | `go test ./internal/api -run 'TestA2AStream|TestA2APush'` | passed locally (2026-12-04) |
| The cell's agents listed and paused by admins, with their A2A cards, API and console (E-160) | `go test ./internal/api -run TestAgentRoster`; `make console-mock`, Agents | passed locally (2026-12-01) |
| An agent works on several tasks at once, up to its Agent's `maxTasks` (E-164) | `go test ./internal/agent -run TestTasksAtOnce` | passed locally (2026-12-01) |
| An agent hands part of its task to another agent as a child task, with the rights of every agent above it, three deep (E-165) | `go test ./internal/api -run TestAskAgent` | passed locally (2026-12-01) |
| Stopping a task stops its child tasks down to the last; a parent agent answers a child that asks back, and the console keeps such questions out of what waits for you (E-170) | `go test ./internal/api -run TestChildStopAndAnswer`; `make console-mock`, task ask-paperless-backups-r2kd | passed locally (2026-12-01) |
| A task has an effort (quick, balanced, thorough) that sets the model's reasoning effort, what the agent checks and its model calls; the ask box picks it, a child gets its parent's (E-167) | `go test ./internal/agent -run TestEffort`; `go test ./internal/api -run TestAskAgent` | passed locally (2026-12-01); the provider side not yet on a cell |
| A money budget a month for all agents and per agent: admins set it and model prices under Organization, agents record their tokens, and an agent at its budget ends its task and takes no new one (E-169) | `go test ./internal/api -run TestBudget`; `go test ./internal/agent -run TestBudget`; `make db-test`; `npm run check`; console mock | passed locally (2026-12-01); not yet on a cell |
| An agent that restarts takes the tasks it was running up again where they stopped, and the API refuses a change call that already ran (E-184) | `go test ./internal/agent -run 'TestResume|TestFailures|TestLostClaim'`; `go test ./internal/api` | passed locally (2026-12-01) |
| Files in a task: people send images, PDFs and text files with an ask or a reply; the agent reads them through the API and sends them to the model each turn; the console uploads, shows and opens them (E-209) | `go test ./internal/api -run 'TestAttachments|TestFileParts'`; `go test ./internal/store -run Attachments`; `make db-test`; `go test ./internal/agent -run TestFiles`; `npm run check`; `make console-mock` | passed locally (2026-12-02); gateway translation per agentgateway v1.7.0's docs, not yet on a cell |
| Admins give an agent its own model of the cell's provider and edit its instructions and tasks at once, API and console; the gateway routes the model by name (E-201) | `go test ./internal/api -run 'TestUpdateAgent|TestAgentRoster|TestBudget'`; `go test ./internal/agent -run TestAgentModel`; `make test-pkg PKG=./internal/controller RUN=TestModelsConfig`; `make console-mock`, Agents, Edit | passed locally (2026-12-02); routing checked against agentgateway v1.7.0 with a stand-in provider, not yet on a cell |
| An agent proposes the backup target, mail or model provider without credentials; an admin approves it in the task with the credentials, or replies to reject it (E-202) | `go test ./internal/api -run 'TestProposals|TestProposable|TestBackupTarget|TestSetModels'`; console `npm run check`, walked on `make console-mock` | unit tests and the mock (2026-12-02); not yet on a cell |
| Soft budget: at 80 percent of a money budget the admins get one mail per budget and month, and the console shows the budget as nearly used (E-176) | `go test ./internal/api -run TestBudgetSoft`; `npm run check`; console mock | passed locally (2026-12-02); not yet on a cell |
| Model prices prefilled: the budget form fills an empty model price from the list of the release (LiteLLM, E-177); a price set wins | `go test ./internal/modelprices/gen ./internal/api -run 'TestTrim|TestModelPrices'`; `npm run check`; console mock | passed locally (2026-12-02); not yet on a cell |
| Outside MCP servers for agents: admins register them and mark read-only tools, agents call only those (E-163) | `go test ./internal/api -run TestMCPServers` | passed locally (2026-12-01) |
| An agent proposes a call of an outside tool not marked read-only; an admin approves it in the task, it goes once, and the agent hears the answer (E-203) | `go test ./internal/api -run 'TestMCPServers|TestProposals'`; console on `make console-mock` | unit tests and the mock (2026-12-02); not yet on a cell |
| An agent's restart, or an update of only version, tag or resources, without checks applies itself when an active admin or the operator asked, until a change of the task failed or was rejected and while none is open; other configuration, other installs, removals and restores wait; admins set Ask first per agent (E-205) | `go test ./internal/api -run 'TestAgentChangesApplyThemselves|TestUpdateAgent'`; `make test-pkg PKG=./deploy RUN=TestChangeAndDeployPolicies`; `go test ./internal/controller -run TestByPolicy`; `make test-pkg PKG=./internal/controller RUN=TestSelfAppliedRollbackKeepsData`; `make console-mock`, Agents, Edit | unit tests, envtest and the mock (2026-12-02); not yet on a cell |
| An agent's update of settings the app names safe (`safeConfig`, plain values) and its install of a catalog app as the catalog has it apply themselves; the admins get one mail a day of what applied itself (E-237) | `go test ./internal/api -run 'TestAgentChangesApplyThemselves|TestAgentCatalogInstallsApplyThemselves'`; `make test-pkg PKG=./internal/controller RUN='TestByPolicy|TestSummary'`; `make test-pkg PKG=./deploy RUN=TestChangeAndDeployPolicies` | unit tests and envtest (2026-12-04); not yet on a cell |
| Scope of an answer: what was affected, what was checked and found healthy with its steps, and what was not checked; the API checks them like findings, the console shows them at Reasoning depth (E-173) | `go test ./internal/api -run 'TestFinishAnswer|TestRenderScope'`; `npm run check`; `make console-mock` (Nextcloud diagnosis) | passed locally (2026-12-02) |
| Agent answers with light marks (lists, bold, code), app and change names as links and `[step N]` as jumps; the task page keeps the reply box docked and shows depth below its bar; the ask box suggests questions by rule from the cell's state; the effort control is three bars (E-254) | `npm run check` (`unit/prose.test.ts`, `unit/suggest.test.ts`); `go test ./internal/api -run TestRenderUnmarks`; the mock's tasks ask-week-b2rs and diagnose-nextcloud-x4mq | passed locally (2026-12-04) |
| Every step of a task is a row in the platform database with its status and an excerpt of its response; a run holds at most 200 steps and 2000 items, and a reply starts a new run (E-245) | `go test ./internal/store -run Steps`, `make db-test`; `go test ./internal/api -run 'TestReply|TestFinishBlocks|TestAnsweredEmpty'`; `npm run check` | passed locally (2026-12-04) |
| A finding's quote is checked against its steps' results; an option's risk comes from its change; options that name changes exclude each other (approving one rejects the others); an approval names the app's revision it saw and pins the change to it (E-247) | `go test ./internal/api -run 'TestFinishAnswer|TestApprovalOfAnOption|TestManagerDecides'`; `go test ./internal/controller -run TestExclusiveRejectionWakesNoTask`; `npm run check` | passed locally (2026-12-04) |
| A tool result over 30000 bytes keeps a third from its start and the rest from its end, cut on whole characters, with a line between that says how many bytes were left out; the step stays first | `go test ./internal/agent -run TestCutMiddle` | passed locally (2026-12-02) |

The model is scripted in the tests; a run with a real model needs a key (O-16).

### MCP gateway

Status 2026-11-20: agentgateway as MCP gateway (E-36), field `mcp`, Memos first. Open: O-18, O-19, O-20.

| Check | How | Result |
|---|---|---|
| Tools of two apps through one endpoint | `make e2e`, `TestMCPGateway` | passed |
| No access, no tools | `make e2e`, `TestMCPGateway` | passed |
| Access rules | `make test`, `TestGatewayConfig` | passed |
| Memory | gateway idle, local cell | 11 MiB |
| Short-lived tokens (E-74) | `go test ./internal/keycloak` `TestLive` (against a Keycloak); `TestMCPGateway` | unit test passed; not yet: token lifetime and the installer rerun on an existing provider (daily run) |
| Tools per agent: app tools through the API (E-143, E-144) | `go test ./internal/api -run AppTools`; `make e2e`, `TestMCPGateway` | passed locally and on the test cell (2026-12-02) |
| Your own assistant over MCP (E-140 to E-142) | `go test ./internal/controller -run 'GatewayConfig|AssistantContract'`; `go test ./internal/api -run Assistant`; `make e2e`, `TestMCPGateway`; on the test cell (2026-12-02) a call without a token or with a bad one gets 401 naming the resource metadata, which answers 200 | passed locally and on the test cell (2026-12-02) |

### Console

Status 2026-11-27: Svelte console served by `cell-api` (E-39), PKCE login (E-40, E-46), two tones (E-41). Redesign 2026-11-27 (E-93). On the local cell (2026-11-27) `TestConsoleLogin` with all Playwright specs passed, the viewer spec included; not yet run on the test cell.

| Check | How | Result |
|---|---|---|
| Login in the browser | `make e2e`, `TestConsoleLogin` | passed |
| Logout and errors | `TestConsoleLogin` | passed |
| Login protocol | `TestConsoleLogin` | passed |
| Roles from groups (E-46), viewers read only (E-63) | `internal/api` `TestRoleOf`, `TestAuthentication`, `TestViewerRoutes`, `TestViewerRedaction`, `TestEventStream`; `viewer.spec.ts` | passed (2026-11-26); not yet: `viewer.spec.ts` (daily run) |
| Delivery | `make test` `TestConsole`, `TestLogin`; envtest | passed |
| Console without a cell (E-110) | `make console-mock`; `npm run check`; Playwright screenshots | passed (2026-11-29) |
| Restart on the app page (E-73) | `npm run check`; `TestConsoleLogin` (`apps.spec.ts`) | passed (2026-11-27) |
| Viewers see no actions (E-72) | `npm run check`; `TestConsoleLogin` (`viewer.spec.ts`) | passed (2026-11-27) |
| Machines | `TestConsoleLogin` (`machines.spec.ts`); `go test ./internal/api` `TestMarkUnmeasured` | passed (2026-11-27); test cell (2026-11-27, v0.3.1-42): both machines measured |
| Usage history of machines and apps (E-87) | `go test ./internal/api` `TestUsageHistory`; `deploy/rights_test.go`; local VictoriaMetrics | passed; test cell (2026-11-27, v0.3.1-42): 1 h graphs of both machines; 24 h and 7 d fill after 12 and 84 min |
| Apps | `TestConsoleLogin` (`apps.spec.ts`) | passed (2026-11-27) |
| Days as pictures | `npm run check` (`unit/time.test.ts`); `make console-mock` screenshots | passed (2026-11-29); not yet: against a cell |
| Changes | `TestConsoleLogin` (`changes.spec.ts`) | passed (2026-11-27) |
| Agents | `TestConsoleLogin` (`agents.spec.ts`) | passed (2026-11-27) |
| Organization | `TestConsoleLogin` (`organization.spec.ts`); `TestIdentity`, `TestChangeGroupMembers` | passed (2026-11-27) |
| Overview | `TestConsoleLogin` (`home.spec.ts`); `console/unit/home.test.ts` | passed (2026-11-27) |
| Pods and logs per app | `TestConsoleLogin` (`apps.spec.ts`); `go test ./internal/api` `TestDiagnosisReads`, `TestPodUsage` | not yet: daily run; usage live on the test cell (2026-11-27) |
| A container's log, followed live (people only, not agents) | `go test ./internal/api` `TestDiagnosisReads`, `TestBrokenLogStream`, `TestFollowedLogTimesOut`, `TestFollowedLogStalledReader, TestWithheldBody`; `go test ./internal/agent` `TestOperations` | passed locally (2026-12-01); not yet: against a cell |
| Tokens under any name (gitleaks' rules) and more names of secrets withheld before the model (E-204) | `go test ./internal/cell -run 'TestWithhold'`; `go test ./internal/cell -bench Withhold` | passed locally (2026-12-02) |
| App page: containers as cards, one opens a drawer with the live log (follow, filter, copy, run before the restart) and its pod's events; removal in a menu | `npm run check` (`unit/logtail.test.ts`); `make console-mock` both tones, viewer and narrow; `TestConsoleLogin` (`apps.spec.ts`) | mock passed (2026-12-01); not yet: against a cell |
| Update an app from the console | `TestConsoleLogin` (`apps.spec.ts`) | not yet: daily run |
| Package from the console | `TestConsoleLogin` (`apps.spec.ts`); `console/unit/package.test.ts` | not yet: daily run |
| Live events in the console | `TestConsoleLogin` (`home.spec.ts`); `console/unit/live.test.ts` | not yet: daily run |
| Helper functions | `make test` (`npm run check`, `console/unit/`) | passed |
| Task page with stages and depth (E-107) | `npm run check`; console suite on the test cell | passed (test cell 2026-11-29, build 9c0ab5a, 17 of 17) |
| Checks in the console (E-108) | `npm run check` | passed locally (2026-11-29) |
| The agent follows its change in the console (E-109) | `npm run check` | passed locally (2026-11-30) |
| Ask box has one lit border: a turning comet with its own glow at rest, which steps back while the typing signal and the voice fog play on the border (E-125) | `npm run check`; `make console-mock` with a simulated microphone | passed locally (2026-12-01) |
| Speech input: the speech model in the cell (Parakeet TDT 0.6B v3 on the CPU, `cell-speech`) writes down through `POST /v0/transcriptions` what is said to the ask box, up to 5 minutes; no provider hears it (E-162). The words appear at the end of the box while the person speaks, by local agreement over the growing recording, grey and slanted until the person stops; the person can type anywhere meanwhile, and each new word takes the caret back to the end (E-166, E-168, E-171) | `go test ./internal/api -run TestTranscribe`; `node --test unit/dictation.test.ts` (console); German speech with babble at 11 and 6 dB SNR fed in real time to the pinned image; `make console-mock` in Chromium (fake German microphone) and WebKit (mp4 recording): words appear while it speaks; German and English webm and mp4, non-root on a read-only root; in 30 s windows 5 minutes of speech peak at 1.7 GiB, 15 minutes at 2 GiB | passed locally (2026-12-01); on the test cell (4 x86 cores) the model wrote a short request down in 0.55 s and idles at 970 MiB; Safari on a phone wrote down through the console there before E-166; E-168 on a phone not tried yet |
| Answers read aloud: an admin presses Read aloud on an agent's answer; the voice in the cell (Piper over Wyoming, `cell-tts`) reads it in German or English and the console plays it (E-210) | `go test ./internal/api -run TestSpeak`; `go test ./deploy`; `npm run check`; `make console-mock`: the button plays the mock's tone, stops and resets | passed locally (2026-12-02); the image and its voice downloads not yet run on a cell |
| Open model in the cell: an admin picks the provider `cell`; the operator runs Qwen3-4B-Instruct-2507 on llama.cpp in `cell-llm`, agents wait until it runs and then use it through the model gateway, no key and nothing leaving the cell (E-211) | `make test-pkg PKG=./internal/controller RUN=TestOpenModel`; `go test ./internal/api -run TestSetModels`; `npm run check` | passed locally (2026-12-02); not yet on a cell |
| Models as a building block, first slice: a `Model` resource names a GGUF file pinned to a commit and how many copies run; the operator runs them with llama.cpp in StatefulSet `cell-model-<name>`, each copy with its own copy of the file, only the model gateway may reach them, and the gateway sends `cell-<name>` to them from any key without a restart; a `cell-` name no model runs fails instead of reaching a provider or another model, and an agent may run on a `cell-` model under any provider or none and takes tasks once it answers. A copy no machine can take waits and the Model says why; nothing is refused, but every copy states its memory (E-230) | `make test-pkg PKG=./internal/controller RUN='TestModel|TestOpenModel'`; `go test ./deploy ./internal/api ./internal/agent` | passed locally (2026-12-03); not yet on a cell |
| An app names its model in `needs.models`: `default`, `cell-<name>` or a model of the provider; its key reaches only that model (E-230) | `make test-pkg PKG=./internal/controller RUN='TestModelsConfig|TestImageAppLifecycle'` | passed locally (2026-12-03); not yet on a cell |
| Admins list, add, change and remove the models the cell runs in the API and under Organization, Models in the cell; each says which apps and agents ask for it and why a copy waits (E-230) | `go test ./internal/api -run TestCellModels`; `npm run check`; `make console-mock`, Organization | passed locally (2026-12-03); not yet on a cell |
| Keys from outside: an admin makes a key for a client beyond the cell, sees it once and removes it; the client calls the cell's models at `https://models.<domain>` (Anthropic) or `/v1` (OpenAI-compatible), its tokens show as its own account (E-231) | `go test ./internal/api -run TestModelKeys`; `make test-pkg PKG=./internal/controller RUN=TestModelsConfig`; `npm run check`; `make console-mock`, Organization, Keys from outside | passed locally (2026-12-03); not yet on a cell |
| Money budgets for keys from outside: an admin sets one per key under Organization, Budget; the API meters the key's tokens at the gateway each minute, mails the admins at 80 percent and stops the key at its budget until next month or a higher one (E-232) | `go test ./internal/api -run 'TestKeyBudget|TestKeysGrown'`; `make db-test`; `make test-pkg PKG=./internal/controller RUN=TestModelsConfig`; `npm run check`; `make console-mock`, Organization, Budget | passed locally (2026-12-04); not yet on a cell |
| Every console view fits a phone (320 to 768 px wide): no sideways scroll, icon-only tabs, wrapping rows | Playwright overflow audit of all views at 320, 375, 600, 768 and 1280 px on `make console-mock` | passed locally (2026-12-01) |
| Answer blocks: an answer shows what its steps read with the console's own components, read again with the viewer's rights; a chart ends at its step and marks the span's changes (E-126) | `go test ./internal/api -run 'TestFinishBlocks|TestAnswered'`; `go test ./internal/agent`; `npm run check`; `make console-mock` (Nextcloud diagnosis, the week's changes) | passed locally (2026-12-01) |
| Task page as a conversation: each reply of a person opens a turn; earlier turns show as messages, the agent's work folds to one line per turn and stays open while it works; a reply the agent has not read yet shows as sent; `ask` offers two to four answers, picked with one click (E-217) | `go test ./internal/agent -run TestAsk`; `node --test unit/thread.test.ts` (console); `make console-mock`, tasks package-plane-h3tz and ask-m3-disk-p9wn | passed locally (2026-12-03) |
| Messages while the agent works: the ask box stays open on a running task; a message waits in the task's queue, shows as sent, and goes in before the agent's next model call; one sent after its last call starts the next run (E-218) | `go test ./internal/agent -run TestMessageWhileWorking`; `go test ./internal/api -run TestReply`; `make console-mock`, task ask-m3-disk-p9wn | passed locally (2026-12-03) |
| Long conversations: past about 400,000 characters the agent trims the oldest tool outputs before a model call; people's messages and the last turn's outputs stay; the transcript keeps everything (E-219) | `go test ./internal/agent -run TestTrim` | passed locally (2026-12-03) |
| Options with risk, effort and done: each option of an answer shows them; an option without a change goes on with one click (E-220) | `go test ./internal/api ./internal/agent`; `make console-mock`, task diagnose-nextcloud-x4mq | passed locally (2026-12-03) |
| Undo in one click: an update that went through is undone by a new approved update that puts back its manifest; an admin's catalog install approves itself (E-221) | `go test ./internal/api -run TestUndoChange`; `make console-mock`, change forgejo-update-3fd8 | passed locally (2026-12-03) |
| What an app gets, on the approval slip: sign-in, who opens it, ports, data, keys, models, tools, internet by app type (E-222) | `make console-mock`, Changes, change n8n-install-2k8w | passed locally (2026-12-03) |
| A dot per outside tool server: its last call working or failing, the failure under its name (E-223) | `go test ./internal/api -run TestMCPServers`; `make console-mock`, account menu, Outside tools | passed locally (2026-12-03) |
| Admins switch off kinds of task and tools of any agent, the built-in ones too; a release keeps it, the agent is no longer offered a switched-off tool and the API refuses it (E-224) | `go test ./internal/api -run TestAgentRoster`; `make console-mock`, Agents, Edit Ops | passed locally (2026-12-03) |
| A shared context entry carries an optional review-by date; from that day the Knowledge list and the entry mark it as due (E-225) | `go test ./internal/store -run Context`; `make console-mock`, Knowledge, Release checklist for Forgejo | passed locally (2026-12-03) |
| An agent reads the context entries the person who opened its task reads, written by an admin or that person (E-227) | `go test ./internal/api -run TestContext` | passed locally (2026-12-03) |
| A task whose agent read an entry only its requester reads writes no note, calls no outside tool, messages no remote agent and takes replies only from that person; its parents and children are marked with it (E-236) | `go test ./internal/api -run 'TestPrivateTaint|TestAskAgent'` | passed locally (2026-12-04) |
| An agent's call in a task has only the rights of the person the task works for: a viewer's task gets no logs, notes or proposals and sees apps as a viewer, a locked account's task gets nothing (E-234) | `go test ./internal/api -run 'TestAgentCallsWithRequesterRights|TestAsRequesterNamesRoutes'` | passed locally (2026-12-04) |
| Act on an answer: *Correct me* on what the agent understood and *Ask* on a block, finding or step start the follow-up with a quote of it | `npm run check`; `make console-mock` (Nextcloud diagnosis) | passed locally (2026-12-01) |
| Tokens | `TestTokens` | passed |
| Types and contract | `make test` (`svelte-check`) | passed |
| Third-party images pinned by digest | `go test ./deploy` (`images_test.go`); `deploy/lib_test.sh` (`pin_images`) | passed locally; not yet: on a live cell |
| Size | production build (2026-11-27) | JavaScript 235 KB (74 KB gzip), CSS 68 KB (11 KB gzip), fonts Geist and Geist Mono Latin 53 KB |
| Knowledge: search and share with groups, single people (E-161) or everyone (E-147) | `npm run check` (`unit/mock.test.ts`); `TestConsoleLogin` (`knowledge.spec.ts`) | passed on the mock (2026-12-01), e2e not yet: daily run |
| Outside agents drawer for admins (E-146) | `npm run check`; `make console-mock` | passed on the mock (2026-12-01) |
| Outside tools drawer for admins: MCP servers, their tools and read-only marks (E-163) | `npm run check`; `make console-mock` | passed on the mock (2026-12-01) |

## Risks

- Every app needs its own manual steps for login: three deliberately different reference apps; move the pattern into the manifest.
- Volumes live on one machine by default (one replica, E-14): the app is gone until it returns, or until an admin declares the machine gone and the app comes back from its last backup (E-229); what no backup holds is lost. An app with a second copy (E-244) moves on its own; how fast on a real machine loss is not measured yet.
- Ports between the machines open without a firewall: machines talk only on the shared network (E-57); the firewall blocks 6443, 10250, 5001 and 51820 from outside.
- Base services need too much memory for a small VM: measured (see Cell by command); swap components if needed.
- "Runs" is not "integrated": show two levels in the catalog, generic and integrated.
- Trust in agents: every change waits for approval until checks on a change run; then agents apply what the platform can undo and a person decides the rest (E-95); log from the start.
- An admin can point the mail host or the model address at a service inside the cell and read its answer in the check error (security review 2026-11-27, low): admins only, accepted for now; with narrower admin roles refuse cluster, private and loopback addresses, require https for a remote model address, drop the remote's text from check errors.

## Local development

- For the fast cycle, a local cell (k3s in Docker) has no snapshot-capable storage; everything around snapshots and restore is accepted on a real VM.
- A local cell made before the registry (E-188) lacks the mirror `apps.cell.internal`: k3d takes it only when it creates the cluster, so run `make cell-down` and `make cell-up` once.
