# App manifest

Status: v1alpha1 (sharpened against the three reference apps). The manifest is the central abstraction of the platform: an app describes what it needs, and the platform provides it. The Go types are in `api/v1alpha1/app_types.go`, the CRD in `deploy/crd/`.

The model is the Cloudron manifest, where database, login and mail are requested as shared services of the platform.

## Basic idea

- The app brings only itself (Helm chart or container image).
- It requests everything shared: database, volumes, generated secrets, login, subdomain.
- The platform fills in the concrete values at install time (placeholders).
- The customer states only what only the customer can know, for example the desired subdomain.

A catalog manifest (`catalog/<app>/manifest.yaml`) is itself an `App`. Installing means: create this object, possibly with a changed subdomain. Its annotations `cell.internal/description` (one plain sentence on what the app is for) and `cell.internal/category` are what the console's catalog shows; they stay in the catalog, not on the installed app.

## Example

Shortened from `test/apps/forgejo/manifest.yaml` (a reference app the tests install):

```yaml
apiVersion: cell.internal/v1alpha1
kind: App
metadata:
  name: forgejo                     # yields namespace app-forgejo
spec:
  title: Forgejo
  version: "15.0.11"                # available as {{ .app.version }}
  source:
    helm:                           # alternatively: image
      repo: oci://code.forgejo.org/forgejo-helm
      chart: forgejo
      version: "17.3.2"
      values:
        image:
          tag: "{{ .app.version }}"
        gitea:
          oauth:
            - name: cell
              provider: openidConnect
              existingSecret: "{{ .auth.secretName }}"
              autoDiscoverUrl: "{{ .auth.discoveryUrl }}"
          config:
            database:
              HOST: "{{ .database.host }}:{{ .database.port }}"
  needs:
    database:
      engine: postgres
      size: 2Gi
  access:
    subdomain: git                  # yields git.<domain-of-the-cell>
    port: 3000
    service: "{{ .app.name }}-http" # service of the chart
    auth:
      mode: oidc
      redirectPaths: [/user/oauth2/cell/callback]
      secretKeys: {clientId: key, clientSecret: secret}
    groups: [entwicklung]           # only these groups; empty: all users
  health:
    path: /api/healthz
    timeoutSeconds: 600
```

## Fields

| Field | Meaning |
|---|---|
| `version` | Version of the app. For images the default tag, for charts available through `{{ .app.version }}` in the values |
| `digests` | Map of version to the sha256 digest of the multi-arch image index. Only the entry of the current `version` applies: images get `@<digest>` appended, chart values use `{{ .app.digest }}` (empty without an entry). A version-only update therefore never keeps the digest of the old version; it runs by tag until `digests` has an entry for the new version (patch both together to stay pinned) |
| `source.helm` | `repo` (`https://…` or `oci://…`), `chart`, `version`, `values` with placeholders |
| `source.image` | `repository`, `tag` (default: `version`; the image gets `@<digest>` from `digests` for the current version), `command`, `args`, `env` (as in Kubernetes, including `valueFrom`), `files` |
| `source.image.files` | Files that go into every container read-only (`path`, `content`, `executable`). This is how app-specific steps run after installation, for example as a start hook of the image |
| `source.image.resources` | Requests and limits of the app's container, as in Kubernetes. Empty: no limits |
| `source.image.containers` | More containers in the app's pod, at most 8: the other services of a Compose file (a worker, a scheduler, a web server in front). Each has `name`, `repository` and `tag` (empty repository: the app's image, its digest and its `env`, a variable of the container replacing one of the same name), `command`, `args`, `env`, `mounts` (`volume` from `needs.volumes`, `path`) and `resources`. They share the pod: they reach each other at `localhost` or by their name (the app's own container as `app`), start, stop, update and restore together, and see the cell CA and `files`. Two of them cannot listen on the same port. The Service sends `access.port` to whichever container listens on it |
| `needs.database` | `engine`, `size`, `memory` (requested and the limit; empty: Postgres without a limit, MariaDB and MySQL 256Mi up to 1Gi). `postgres`: one CloudNativePG database per app. `mariadb` (MariaDB 12.3 LTS) or `mysql` (MySQL 9.7 LTS): a server of the app's own, Deployment, Service and volume `cell-mysql` (E-301); the app's user owns its database. The engine cannot change |
| `needs.volumes` | `name`, `size`, `mountPath` (image apps), at most 16. Charts create their volumes themselves. As with the database, the size cannot be changed yet, because a rollback cannot shrink a volume |
| `needs.secrets` | Names of generated secrets (key `password`), created once, kept across reinstalls |
| `needs.credentials` | Values only a person knows, such as another service's API key, at most 16: `name` (an env variable name) and `description` (what to enter). The deploy that installs the app waits until the person entered each (E-199); the values are written once and never shown again, to people or agents. Every container of an image app gets each as an env variable of its name, after the manifest's own env, which can refer to it as `$(NAME)` |
| `needs.models` | The model the app asks for (E-81, E-230): `default` for the model of the cell's provider, `cell-<name>` for a model the cell runs, or one of the provider's models by its name. The app reaches the cell's model gateway with a key of its own, never the provider's. Its tokens count for the account `app-<name>` and stop at the cell's limit per hour |
| `needs.context` | `true`: the app writes its documents, tickets and people to the cell's context index with a key of its own (E-239). Not for personal apps. A third-party app does it through a connector container of its own that reads the app's API (E-241) |
| `needs.turn` | `true`: the app gets the cell's shared TURN server for calls instead of one of its own on UDP 3478 (E-252): STUN and TURN on 3478 of the cell's address, TURN over TLS at `turn.<domain>` on 443, and a secret of the app's own for time-limited credentials (coturn's `use-auth-secret`, the TURN REST scheme; E-257). Only on a cell with an address of its own |
| `needs.mail` | `true`: the app sends mail with a login of its own on the cell's mail server (E-341): `<app>@<mail domain>`, bound to that sender in the envelope and the From header, relayed through the admin's provider when one is set. Never the cell's credential. Only a company app sends: a personal app or a copy gets the same settings with a login that does not work. Needs the cell's own mail server: without it the app waits |
| `contextCheck` | For an app that cannot say who reads a document (E-241): `path` and `port` (default `access.port`) where the app, or its connector, answers which documents a person may read. The API posts `{"user": "<username>", "ids": [...]}` with the app's context key as `Authorization: Bearer` and reads `{"ids": [...]}`. Documents written with `check: true` are shown only as it answers, and not at all when it does not. Needs `needs.context` and a login with the cell's accounts (`oidc` or `proxy`) |
| `needs.cache` | `memory` (default `256Mi`): a Valkey (Redis protocol) of the app's own (E-111). Memory only: empty after every restart, never backed up. Beyond `memory`, writes fail |
| `needs.bucket` | `true`: an S3 bucket of the app's own in the cell's object storage (E-300), with a key that reaches only that bucket (read and write; not its owner, so no CORS or website settings). Its objects are part of the app's backups and come back with a restore. Reached inside the cell only, over plain HTTP, path-style. Dropping it keeps the bucket and the key; the bucket goes with the app's data (a personal app's removal, `deleteData`, E-303). Personal apps get one too |
| `needs.bucketPublic` | `true` (with `needs.bucket`, company apps only): the bucket is also reached from outside the cell at `https://s3.<cell domain>` (E-305), so the app can hand browsers presigned links and let its pages upload directly (CORS allows the app's own hosts). The cell opens that address while at least one app asks for it. Templates: `.bucket.publicUrl` |
| `metadata.name` | Name of the app, at most 40 characters; names starting with `cell-` belong to the platform (its own clients in the identity service) |
| `access` | `subdomain` (not `auth`, `api`, `mcp`, `models` and `console`, which belong to the cell; only once per cell: a host that another route already serves stays with that route; otherwise the operator reserves the host atomically as ConfigMap `host-<subdomain>` in `cell-system` before it sets anything up; whoever reserves first keeps it until its routes have left it or the app is removed), `port`, `service` (default: app name), `auth`, `groups` |
| `access.auth` | `mode`, `redirectPaths` (OIDC callback paths), `secretKeys` (key names in the client secret, as the chart or app expects them) |
| `access.groups` | Groups of the identity service whose members may use the app; empty means all users of the cell. Needs a login (`oidc` or `proxy`); others are rejected at login |
| `access.ports` | Ports other than the web one that clients reach from outside the cell, at most 16 (E-214): `name` (lowercase, at most 15 characters), `description`, `port` on the cell's address, `protocol` (`TCP` default, or `UDP`), `targetPort` (default `port`), `service` (default `access.service`; may use `{{ .app.name }}` and `{{ .app.namespace }}` only). Open to everyone who reaches the address, the mesh's devices included: the app checks who talks to it. The cell's own ports and 30000 to 32767 are refused; a port another app or the machine holds stays closed. Each port's state is in `status.ports`. An admin decides every port opened |
| `access.hosts` | Names of the cell domain the app serves besides its subdomain, at most 4 (E-228): `name` (lowercase letters and digits, at most 15; templates read the host as `{{ .access.hosts.<name> }}`), `subdomain` (not the app's, not another app's, not `auth`, `api`, `mcp`, `models` or `console`), `kind` (`http` default: a web address on the app's Ingress; `tcp`: TLS ends at the cell's ingress on port 443 and the app gets the plain stream, for TURN over TLS and any other protocol over TLS), `port` (default `access.port`), `service` (default `access.service`; may use `{{ .app.name }}` and `{{ .app.namespace }}` only). They share the app's certificate and skip the cell login: an app behind it (`auth.mode: proxy`, personal apps too) has none. Where each is served is in `status.hosts`. An admin decides every host added or moved |
| `access.domain` | A name of the company's own the app is reached at besides its cell address (E-330): `wiki.example.com`, or an apex like `example.com`. Not under the cell's domain (that is a subdomain), not for personal apps and copies, once per cell. The operator asks for its certificate once DNS points the name at the cell's public address (`status.domain` shows the record and how far it is: `Waiting`, `Issuing`, `Live`); from then on it is the app's address (`.access.host`, `.access.url`, `status.url`) and the cell address stays. Sign-ins return to both names. Needs a cell with certificates from Let's Encrypt over HTTP (O-50) |
| `access.formerDomains` | Names the app moved away from (E-330), at most 4, not the domain itself: each sends people on to the app's address, path and query kept (308 to its live own domain, 307 to its cell address), with its own certificate, once DNS points it at the cell. No sign-in returns to them. `status.formerDomains` says how far each is |
| `access.clients` | The app's own clients on people's devices (E-331), at most 4: `name` (lowercase letters and digits, at most 15) and `redirectUris`, where the client receives the sign-in: a path on the app's names (`/app/callback`, on its cell address and its own domain), a loopback address with any port (`http://127.0.0.1/callback`), or a scheme of the client's own (`com.example.office:/callback`); no other site, no wildcards. Each gets a public login client `<app>_<name>` (code with PKCE, no secret) whose tokens carry the app's client ID as audience; who may sign in follows `access.groups`. Only with `auth.mode: oidc`. `status.clients` lists each client ID and the issuer |
| `health` | `path` (default `/`) and `timeoutSeconds` (default 300), see Status. Also the deadline within which an update must become healthy. An app that passes its own check and waits only for the login proxy gets 10 minutes more (E-75) |
| `mcp` | `path` of the MCP endpoint of the app (Streamable HTTP on `access.port`). Once the app has been healthy, the MCP gateway of the cell offers its tools, with the app name in front (`notes_memo_list_memos`), only to accounts that may use the app (`access.groups`). The status shows the internal address (`mcpEndpoint`) |
| `backup.schedule` | `none`, `hourly`, `daily` (default), `weekly`. Apps with a database or volumes are backed up, the first time right after installation. Retention is the cell's, 30 days at first (E-174) |
| `backup.keepDays`, `backup.keepCopies` | The app's own retention where it keeps more than the cell's (E-268): days a copy stays, 7 to 365, and how many of its newest completed copies stay however old, 1 to 100. The cell keeps 30 days and the 3 newest at first; an app cannot keep less, as the cell's retention is an admin's |
| `safeConfig` | `env` (variable names) and `files` (paths of `source.image.files`): settings an agent may change without a person, as plain values (E-237). Name only ones that cannot open the app to more people, run code or reach outside the cell. A change of the list itself waits for a person |
| `architectures` | `amd64`, `arm64`: the CPU architectures the app's images run on. With one, the app's pods (for charts: Deployments, StatefulSets and Jobs) run only on machines of it. Empty: every machine |
| `secondCopy` | `true`: each of the app's volumes, the database's included, keeps a second copy on another machine, so the app moves off a dead machine on its own and loses nothing (E-244, E-246). Costs the same disk again, and every write goes to both machines. Needs Longhorn and two ready machines the app can run on. Default `false` |
| `downloads` | The vendor's apps people install on their computer or phone to use the app, at most 8: `name` (as the store shows it), `platform` (`desktop`, `ios`, `android`), `url` (the vendor's download page or store entry, https). The app's page shows them with the site each link leads to and the address to type in (E-358). Only official apps that sign in on the app's own page: the cell's login proxy takes no app. The catalog's entries list them by hand; agents only as the app's own files or the vendor's own site give them (E-359) |

Not implemented yet and therefore not in the schema: backup hooks (O-10), `update` (O-09), `provisioning`, MCP server as a separate container (O-19), object storage.

## Login modes

| `auth.mode` | When | What the platform does | Reference app |
|---|---|---|---|
| `oidc` | App supports OpenID Connect | Creates a client in the identity (Keycloak realm `cell`, no consent screen) and a secret `oidc` with client ID and secret | Forgejo (chart), Nextcloud (through `user_oidc`, set up by a start hook) |
| `proxy` | App has no login of its own | A login proxy of its own (oauth2-proxy in the app's namespace) behind a Traefik forward-auth middleware; the app receives the user as `X-Auth-Request-*` headers (`-User`, `-Email`, `-Preferred-Username`, `-Groups`) | Custom-app placeholder (`traefik/whoami`) |
| `none` | App is deliberately open or manages users itself | Nothing | - |

`ldap` is planned but will be implemented only when an app needs it.

## Placeholders

Strings in `source`, `access.service`, `access.ports[].service` and `access.hosts[].service` are Go templates. A placeholder that does not exist for the app (for example `.database.host` without a database) is an error and appears in the status. Passwords are never available as placeholders, only secret names.

| Placeholder | Content |
|---|---|
| `.app.name`, `.app.version`, `.app.namespace` | Name, version, namespace `app-<name>` |
| `.cell.domain`, `.cell.caConfigMap`, `.cell.address` | Domain of the cell; ConfigMap with `ca.crt` (cell CA) and `ca-certificates.crt` (public roots plus cell CA); the address clients reach `access.ports` at (empty on a local cell) |
| `.access.host`, `.access.url`, `.access.cellHost` | Hostname and `https://` URL of the app: its own domain once that is live (E-330), else its cell name; the cell name always |
| `.database.host`, `.port`, `.name`, `.user`, `.secretName`, `.scheme` | Database (`.scheme` is `postgresql`, or `mysql` for MariaDB and MySQL); the secret has `username` and `password` (MariaDB and MySQL: Secret `cell-mysql`; the root password, which only the platform's dump uses, is in `cell-mysql-root`). Port 5432 for Postgres, 3306 for MariaDB and MySQL |
| `.auth.issuer`, `.auth.discoveryUrl`, `.auth.clientId`, `.auth.secretName` | OIDC values; the secret has the keys from `secretKeys` |
| `.auth.authorizeUrl`, `.auth.tokenUrl`, `.auth.userinfoUrl` | The identity's OAuth 2.0 endpoints, for apps that take them one by one instead of discovering them (Memos, HedgeDoc) |
| `.clients.<name>.clientId` | The client ID of one of the app's own clients (`access.clients`), for an app that tells its clients where to sign in |
| `.volumes.<name>.claim` | Name of the PersistentVolumeClaim |
| `.secrets.<name>` | Name of the generated secret |
| `.credentials.secretName` | The secret with the entered credentials, one key per name |
| `.credentials.version` | Changes when a person enters a credential anew; the operator puts it on the pods of the app (image or chart), so they restart with the new value |
| `.models.url`, `.models.openaiUrl`, `.models.model`, `.models.secretName` | Model gateway: the Anthropic Messages address, the OpenAI-compatible one (with `/v1`), the model name to ask for (`needs.models`), the secret with the key in `apiKey`, sent as `Authorization: Bearer` |
| `.turn.host`, `.port`, `.tlsHost`, `.iceServers`, `.secretName` | TURN server: the cell's address and port (UDP and TCP), the name for TURN over TLS on 443, a JSON list of `RTCIceServer` (STUN and TURN apart, without credentials), the Secret with the app's own key in `secret`. Eigen Office: `CALL_ICE_SERVERS: '{{ .turn.iceServers }}'` and `CALL_TURN_SECRET` from the secret |
| `.mail.host`, `.port`, `.from`, `.username`, `.secretName` | Mail (`needs.mail`): the cell's mail server and its port for apps (2525, plain inside the cell, AUTH LOGIN), the app's address as sender and login, the Secret with `password`. Nextcloud: `mail_smtphost`, `mail_smtpport`, `mail_smtpauthtype: LOGIN`, `mail_smtpsecure: ''` |
| `.context.url`, `.context.secretName` | Context index: the address the app posts to (`{"documents": [...], "deleted": [...]}`, see E-239), the secret with the key in `key`, sent as `Authorization: Bearer` |
| `.cache.host`, `.port`, `.secretName` | Cache; the secret has `password`. A URL is built in `env` from a variable that reads it: `redis://:$(CACHE_PASSWORD)@{{ .cache.host }}:{{ .cache.port }}` |
| `.bucket.url`, `.host`, `.port`, `.name`, `.region`, `.secretName`, `.publicUrl` | Bucket: the S3 endpoint (`http://cell-s3.cell-system.svc.cluster.local:3900`), its host and port, the bucket's name, the region to sign with (`us-east-1`), the secret with `accessKeyId` and `secretAccessKey`; with `needs.bucketPublic` the address browsers reach (`https://s3.<cell domain>`). Forgejo: `[storage] STORAGE_TYPE = minio`, `MINIO_ENDPOINT: "{{ .bucket.host }}:{{ .bucket.port }}"`, `MINIO_BUCKET: "{{ .bucket.name }}"`, `MINIO_LOCATION: "{{ .bucket.region }}"`, `MINIO_USE_SSL: false`, the keys from the secret |

## What the operator creates

In this order, each step with its own condition in the status:

1. Namespace `app-<name>` and ConfigMap `cell-ca`
2. generated secrets, database (`DatabaseReady`), waits until it is ready
3. Login client in the identity (`LoginReady`); rewritten on spec change, after an operator restart and every 10 minutes, so that drift heals
4. Workload (`WorkloadReady`): image apps as Deployment (strategy `Recreate`), Service, PVCs; Helm apps as Flux `OCIRepository`/`HelmRepository` and `HelmRelease`
5. Ingress with certificate from the ClusterIssuer `cell`; with `proxy` additionally the login proxy, its middleware and its route under `/oauth2`
6. Health check directly against the service (`Ready`); with `proxy` then the check through the login proxy, as a browser would come (`Ready=False` with reason `LoginProxyPending` while only this one fails)

Image apps trust the cell CA automatically (mounted bundle, `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`). Helm apps mount `{{ .cell.caConfigMap }}` through their chart values. In local cells (`*.localhost`) image apps additionally get the loopback bridge (E-21).

## Status

- `phase`: `Installing` until the first successful health check, then `Ready`. If an app stays unhealthy for longer than `health.timeoutSeconds`, or its last change failed, it becomes `NeedsAttention`. `Updating` during a change, `RollingBack` during a rollback, `Restoring` during a restore, `Removing` during removal.
- `version`: version with which the last health check passed
- `lastBackup`: name and time of the last complete backup
- `url`: address of the app
- `clients`: the login clients of its own clients (`access.clients`): name, client ID, issuer
- `domain`: its own domain, the DNS record that points it at the cell and how far it is (`Waiting`, `Issuing`, `Live`, E-330); `formerDomains` the same for the names it moved away from
- `data`: size and number of the app's volumes, how many have their second copy, and `secondCopy`: `Off`, `Copying`, `On` or `Waiting` (fewer than two machines the app can run on). Only on cells with Longhorn
- `conditions`: `DatabaseReady`, `LoginReady`, `WorkloadReady`, `Ready`, after a failed change `LastChangeSucceeded=False`, each with a readable reason

## Day-2 operation

Besides `App` there are three resources (`api/v1alpha1/operations_types.go`):

- **`Backup`**: database (base backup through barman-cloud; a MariaDB or MySQL as a dump in the restic snapshot, E-301), volumes and the objects of its bucket (restic; rclone copies the bucket into the snapshot first, E-300) of an app in the bucket of the cell. Created on schedule, before every change or on request. Waits while a change or restore of the app is running, and the other way round. A running backup aborts on deletion: the database backup and the job are deleted, restic releases the lock on the repository, and the backup holds the app until no pod of the job is running.
- **`Restore`**: stops the app, restores volumes and database from a backup (name or `latest`) and starts it. Also works in a fresh cell that knows the backup only in the bucket. Starts only when the app is set up (namespace, volumes) and its backup credentials match the backup target of the cell, so that it does not hold up the installation. An app without data (no database, no volumes, no bucket, no chart) cannot be restored. Before the start the operator configures the app for its current spec (for Helm apps: Flux has rolled out the release for it), so that no workloads run with a different configuration on the restored data. If Flux gives up in the process, the restore fails and the app stays stopped.
- **`ChangeRequest`**: originator, reason, risk level, action, approval. The sum of the `ChangeRequest`s is the change log. Every action waits for the approval, which an admin records through the platform API in a separate call (E-30), and backs up the app beforehand if it has data:
  - `update`: JSON Merge Patch on the app spec, health check within `health.timeoutSeconds`, on failure back to the previous spec and restore of the backup.
  - `install`: creates the app with the spec from `patch` and ends with its first health check. If it does not become healthy, the change fails and the app stays installed for diagnosis. If a `remove` of the same app is still running, the installation waits until it is done, instead of taking over its data.
  - `remove`: deletes the app as described in the section Removal; with `deleteData` afterwards also its namespace with volumes, database and secrets, and its bucket. Backups in the bucket stay.
  - `restore`: restores the backup `backup` (always by name) and waits for the health check. If the app does not become healthy within `health.timeoutSeconds`, the change fails and releases the app; the backup taken before the change holds the earlier state.

  The name is at most 244 characters long, because backup and rollback are named `<name>-pre`, `<name>-rollback` and `<name>-restore`.

## A manifest in a repository

A repository or upload that holds `cell.yaml` in the app's folder is deployed by it: a deploy reads the file as the app's manifest instead of detecting Compose, a Dockerfile or a language (E-187). It is an `App` as above that names published images; nothing is built. The deploy pins every image by digest before anyone starts it, and the name a person starts it under replaces `metadata.name` (images named by the app's name are pinned again). A personal start still applies the personal profile (E-189) whatever the file asks for.

## Tasks for agents

A **`Task`** (`kind: diagnose` or `package`) is work for the ops agent. The operator creates a diagnosis when an app becomes `NeedsAttention`, one per cause (health checks fail for longer than the manifest allows; a failed change; a failed restore; name `<app>-diagnose-<checksum of the cause>`), with the conditions of the app as `input`. An admin creates diagnoses or packagings through `POST /v0/tasks`; for `package`, `input` is the Compose file and `app` is the name of the new app. The agent takes the task, works only through the API (every call a step in `status.steps`) and ends it with its answer in `status.result`. If it loses a task (restart, lost API response), it ends the task as failed on its next poll; an admin can ask again. What it wants to change, it proposes as a `ChangeRequest` with `spec.task`; a packaged manifest as `install` with high risk, which the cluster checks before approval (E-35).

## Removal

Deleting an `App` removes workload, ingress and login client. The data stays as a last backup: volumes stay, the database is put to sleep (CloudNativePG hibernation), the namespace gets the label `cell.internal/retained=true`. PVCs from charts are protected from uninstall by a post-renderer with `helm.sh/resource-policy: keep`. If the app is created again, it takes over the data. If a change, restore or backup is running, removal waits until it has ended (a change aborts its running backup in the process and releases the app only when the job of that backup has stopped); a restore that has not replaced any data yet aborts, and new ones no longer start. Data is deleted for good only with an approved `remove` change with `deleteData` (through the API: `DELETE /v0/apps/{name}?deleteData=true`).

## Two tiers in the catalog

- **Integrated**: maintained manifest with login, tested updates and, where available, MCP. The curated default set.
- **Generic**: manifest derived from a Compose file (charts: O-15), generated by the ops agent and installed through `POST /v0/apps` with `manifest`. Runs with subdomain, backup and restart, but without a guarantee for login and updates.

## Answers to the open points of the first version

- **App-specific steps after installation**: as files in the manifest (`source.image.files`), mostly as a start hook of the image that runs idempotently on every start (Nextcloud: install `user_oidc` and create the provider). For charts, through their own mechanisms (Forgejo creates the OAuth source in the init container).
- **Placeholders or a translation layer**: placeholders are enough for all three apps. Two small additions were needed: `secretKeys` (charts expect their own key names) and placeholders in `access.service` (the service name depends on the release name).
- **Apps made of several containers without a chart**: `source.image.containers` runs them in the app's pod (E-112); the agent packages such Compose files.
