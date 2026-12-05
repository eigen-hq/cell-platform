package v1alpha1

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// App is an installed app. Its spec is the catalog manifest plus the
// customer's choices; see docs/app-manifest.md.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.status.url`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$')",message="name must be a DNS label of at most 40 characters"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.startsWith('cell-')",message="names starting with cell- belong to the platform (its own clients in the identity)"
type App struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AppSpec   `json:"spec"`
	Status AppStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.source.image) || !has(self.source.image.containers) || self.source.image.containers.all(c, !has(c.mounts) || c.mounts.all(m, has(self.needs) && has(self.needs.volumes) && self.needs.volumes.exists(v, v.name == m.volume)))",message="a container mounts a volume that needs.volumes does not declare"
// +kubebuilder:validation:XValidation:rule="has(self.owner) == has(oldSelf.owner) && (!has(self.owner) || self.owner == oldSelf.owner)",message="owner is set once, at install, and never changes"
// +kubebuilder:validation:XValidation:rule="has(self.copyOf) == has(oldSelf.copyOf) && (!has(self.copyOf) || self.copyOf == oldSelf.copyOf)",message="copyOf is set once, at install, and never changes"
// +kubebuilder:validation:XValidation:rule="!has(self.copyOf) || (!has(self.owner) && !has(self.mcp) && (!has(self.secondCopy) || !self.secondCopy) && (!has(self.access.ports) || size(self.access.ports) == 0) && (!has(self.access.hosts) || size(self.access.hosts) == 0) && (!has(self.needs) || !has(self.needs.bucketPublic) || !self.needs.bucketPublic))",message="a copy (copyOf set) is no personal app and has no MCP, second copy, ports, hosts of its own or public bucket"
// +kubebuilder:validation:XValidation:rule="!has(self.owner) || !has(self.placement) || !has(self.placement.sensitive) || !self.placement.sensitive",message="a personal app never runs on trusted machines, so it cannot be sensitive"
// +kubebuilder:validation:XValidation:rule="!has(self.owner) || (has(self.source.image) && !has(self.mcp) && (!has(self.access.groups) || size(self.access.groups) == 0) && !has(self.needs.models) && !has(self.needs.context) && self.access.auth.mode == 'proxy')",message="a personal app (owner set) runs an image behind the cell login (auth proxy), without MCP, access groups, model access or writing to the context index"
// +kubebuilder:validation:XValidation:rule="!has(self.owner) || !has(self.needs.bucketPublic) || !self.needs.bucketPublic",message="a personal app's bucket stays inside the cell: opening it to the internet needs an admin's approval"
// +kubebuilder:validation:XValidation:rule="!has(self.owner) || !has(self.access.ports) || size(self.access.ports) == 0",message="a personal app opens no ports: only its owner reaches it, through the cell login; start it for the company"
// +kubebuilder:validation:XValidation:rule="!(has(self.owner) || has(self.copyOf)) || (!has(self.access.domain) && (!has(self.access.formerDomains) || size(self.access.formerDomains) == 0))",message="a personal app or a copy has no domain of its own: it stays on the cell's address"
// +kubebuilder:validation:XValidation:rule="!has(self.contextCheck) || (has(self.needs) && has(self.needs.context) && self.needs.context && self.access.auth.mode != 'none')",message="contextCheck needs needs.context and a login with the cell's accounts (auth oidc or proxy)"
type AppSpec struct {
	// Owner makes the app personal (E-189): the identity username of the one
	// person who may reach it. Set at install, never changed.
	// +kubebuilder:validation:MaxLength=150
	Owner string `json:"owner,omitempty"`
	// CopyOf makes the app a copy of another app, restored from one of its
	// backups at an address of its own (E-318): the original's data and
	// generated secrets, read-only access to its backups, none of its own,
	// and no way out of its namespace. Set at install, never changed; only
	// the API's copy sets it.
	CopyOf *CopyOf `json:"copyOf,omitempty"`
	Title  string  `json:"title,omitempty"`
	// Version of the app; templates see it as {{ .app.version }}.
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`
	// Digests maps a version to the sha256 digest of its multi-arch image
	// index. Only the entry of the current version is used: an image gets
	// "@<digest>" appended, templates see it as {{ .app.digest }} (empty
	// without an entry). A version change without a new entry runs by tag.
	// +kubebuilder:validation:MaxProperties=16
	Digests map[string]Digest `json:"digests,omitempty"`
	Source  Source            `json:"source"`
	Needs   Needs             `json:"needs,omitempty"`
	Access  Access            `json:"access"`
	Health  Health            `json:"health,omitempty"`
	Backup  BackupPolicy      `json:"backup,omitempty"`
	// MCP is the app's MCP endpoint, if it has one. The cell's gateway
	// offers its tools to the accounts that may use the app.
	MCP *MCP `json:"mcp,omitempty"`
	// ContextCheck is where the app answers which of its documents marked
	// check a person may read (E-241), for an app that cannot say who reads
	// them when it writes them to the context index.
	ContextCheck *ContextCheck `json:"contextCheck,omitempty"`
	// Architectures are the CPU architectures the app's images run on; its
	// pods run only on machines of one of them. Empty: every architecture.
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	Architectures []Architecture `json:"architectures,omitempty"`
	// SafeConfig names the settings an agent may change without a person
	// (E-237): ones that cannot open the app to more people, run code or
	// reach outside the cell. A change of the list itself waits for one.
	SafeConfig SafeConfig `json:"safeConfig,omitempty"`
	// SecondCopy keeps a second copy of each of the app's volumes, its
	// database's included, on another machine (E-244): it moves off a
	// machine that dies without data loss, for double the disk and writes.
	SecondCopy bool `json:"secondCopy,omitempty"`
	// Placement says where the app may run, in the admin's words (E-350).
	Placement Placement `json:"placement,omitempty"`
	// Downloads are the vendor's apps people install on their computer or
	// phone to use this app, each with where to get it (E-358). The app's
	// page shows them with the address to type in; the server stays here.
	// +kubebuilder:validation:MaxItems=8
	Downloads []Download `json:"downloads,omitempty"`
}

// Download is one app of the vendor's for people's devices.
type Download struct {
	// Name as the store shows it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=60
	Name string `json:"name"`
	// Platform it runs on: desktop (Windows, macOS, Linux), ios (iPhone and
	// iPad) or android.
	// +kubebuilder:validation:Enum=desktop;ios;android
	Platform string `json:"platform"`
	// URL of the vendor's download page or store entry; https only.
	// +kubebuilder:validation:MaxLength=300
	// +kubebuilder:validation:Pattern=`^https://[^\s/]+(/\S*)?$`
	URL string `json:"url"`
}

// Placement is where an app may run: in one site, and for sensitive data
// only on trusted machines (E-350). Empty: on any machine.
type Placement struct {
	// Site the app and its data stay in; a machine's site is set by an
	// admin. Empty: any site.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
	Site string `json:"site,omitempty"`
	// Sensitive keeps the app on trusted machines, where personal apps
	// (E-189), the apps people try out, never run.
	Sensitive bool `json:"sensitive,omitempty"`
}

// CopyOf names the original of a copy and the backup it came from.
type CopyOf struct {
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`
	App string `json:"app"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Backup string `json:"backup"`
}

// SafeConfig names settings of an image app (source.image).
type SafeConfig struct {
	// Env names variables of the app's container.
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	Env []string `json:"env,omitempty"`
	// Files names paths of its files.
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	Files []string `json:"files,omitempty"`
}

// Architecture is a CPU architecture as Kubernetes names it.
// +kubebuilder:validation:Enum=amd64;arm64
type Architecture string

// MCP names an endpoint on the app's port that speaks the Model Context
// Protocol over streamable HTTP.
type MCP struct {
	// Path of the endpoint, e.g. /mcp.
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Path string `json:"path"`
}

// ContextCheck names an endpoint of the app's service. The API posts
// {"user": "<username>", "ids": [...]} with the app's context key as
// Authorization: Bearer and reads {"ids": [...]}, those the person may
// read. A connector container next to the app can answer on a port of its
// own.
type ContextCheck struct {
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Path string `json:"path"`
	// Port of the service; default: access.port. An image app's service
	// gets it.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`
}

// RestoreTest is a restore of the app's newest backup as a copy that the
// operator checked and removed again (E-275).
type RestoreTest struct {
	At     metav1.Time `json:"at"`
	Backup string      `json:"backup"`
	// Passed: the copy came up healthy.
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
}

// Archive is a WAL archive of an app's database in the backup target.
type Archive struct {
	Name  string      `json:"name"`
	Since metav1.Time `json:"since"`
}

// BackupPolicy says how often the platform backs the app up outside the
// cell. Apps without database and volumes are skipped. Backups are kept
// as long as the cell's retention says (30 days and the 3 newest unless
// set, E-174, E-268), or longer if the app says so.
type BackupPolicy struct {
	// +kubebuilder:validation:Enum=none;hourly;daily;weekly
	// +kubebuilder:default=daily
	Schedule string `json:"schedule,omitempty"`
	// KeepDays keeps the app's backups this many days where that is longer
	// than the cell's retention.
	// +kubebuilder:validation:Minimum=7
	// +kubebuilder:validation:Maximum=365
	KeepDays int32 `json:"keepDays,omitempty"`
	// KeepCopies keeps this many of the app's newest completed backups
	// however old, where that is more than the cell's number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	KeepCopies int32 `json:"keepCopies,omitempty"`
}

// Source says where the app comes from. Strings in it may contain
// placeholders such as {{ .database.host }} (Go templates, see docs).
// +kubebuilder:validation:XValidation:rule="has(self.helm) != has(self.image)",message="set exactly one of helm or image"
// +kubebuilder:validation:XValidation:rule="has(self.helm) == has(oldSelf.helm)",message="switching between helm and image is not supported; remove and reinstall the app"
type Source struct {
	Helm  *HelmSource  `json:"helm,omitempty"`
	Image *ImageSource `json:"image,omitempty"`
}

// Digest is a sha256 digest of an image index.
// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
type Digest string

type HelmSource struct {
	// Repo is an HTTP chart repository or an OCI registry path (oci://...).
	// +kubebuilder:validation:Pattern=`^(https://|oci://)`
	Repo  string `json:"repo"`
	Chart string `json:"chart"`
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
}

type ImageSource struct {
	Repository string `json:"repository"`
	// Tag defaults to the app version.
	Tag     string          `json:"tag,omitempty"`
	Command []string        `json:"command,omitempty"`
	Args    []string        `json:"args,omitempty"`
	Env     []corev1.EnvVar `json:"env,omitempty"`
	// Files are mounted read-only into every container.
	Files []File `json:"files,omitempty"`
	// Resources of the app's container: requests the scheduler reserves,
	// limits the machine enforces.
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// Containers run next to the app's container in its pod (workers,
	// sidecars): they start, stop, restart and restore with it, and reach
	// each other and the app at localhost, also under their names.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Containers []Container `json:"containers,omitempty"`
}

// Container is a further container of an image app.
// +kubebuilder:validation:XValidation:rule="!(self.name in ['app', 'localhost-bridge'])",message="containers app and localhost-bridge belong to the platform"
// +kubebuilder:validation:XValidation:rule="!has(self.repository) || has(self.tag)",message="a container with its own repository needs a tag"
type Container struct {
	// Name, also a host name that resolves to the pod.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`
	// Repository of the image; default: the app's, with its tag and digest.
	Repository string `json:"repository,omitempty"`
	// Tag of the image, may end in @sha256:<digest>; default: the app's.
	Tag     string   `json:"tag,omitempty"`
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Env of the container. A container of the app's image (no repository)
	// gets the app's env first, so a worker shares the app's settings.
	Env []corev1.EnvVar `json:"env,omitempty"`
	// Mounts of the app's volumes (needs.volumes).
	// +kubebuilder:validation:MaxItems=16
	Mounts    []Mount                     `json:"mounts,omitempty"`
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

type Mount struct {
	// Volume is the name of an entry of needs.volumes.
	// +kubebuilder:validation:MaxLength=63
	Volume string `json:"volume"`
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`
}

type File struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Executable bool   `json:"executable,omitempty"`
}

// Needs are shared services the platform provides.
// +kubebuilder:validation:XValidation:rule="!has(self.bucketPublic) || !self.bucketPublic || (has(self.bucket) && self.bucket)",message="bucketPublic needs bucket"
type Needs struct {
	Database *Database `json:"database,omitempty"`
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Volumes []Volume `json:"volumes,omitempty"`
	// Secrets are generated once (key "password") and kept across reinstalls;
	// templates see their names as {{ .secrets.<name> }}.
	Secrets []string `json:"secrets,omitempty"`
	// Credentials are values only a person knows, such as another service's
	// key: entered write-only at the deploy that installs the app (E-199),
	// never generated and never shown to a model. An image app gets each as
	// an env variable of its name; templates see the Secret that holds them
	// as {{ .credentials.secretName }}, one key per name.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Credentials []Credential `json:"credentials,omitempty"`
	// Models names the model the app asks the cell's model gateway for,
	// with a key of its own (E-81, E-230): default for the model of the
	// cell's provider, cell-<name> for a model the cell runs, or one of the
	// provider's models by its name. Templates see
	// {{ .models.url }}, {{ .models.model }} and {{ .models.secretName }}.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._:/@-]+$`
	Models string `json:"models,omitempty"`
	// Cache gives the app a Valkey (Redis protocol) of its own; templates
	// see {{ .cache.host }}, {{ .cache.port }} and {{ .cache.secretName }}.
	Cache *Cache `json:"cache,omitempty"`
	// Context gives the app a key to write what it holds (documents,
	// tickets, people) to the cell's context index (E-239), where people
	// and agents find it; templates see {{ .context.url }} and
	// {{ .context.secretName }} (key "key"). The app's entries go when
	// this is unset or the app is removed.
	Context bool `json:"context,omitempty"`
	// Turn gives the app the cell's shared TURN server for calls (E-252),
	// instead of one of its own on UDP 3478; templates see {{ .turn.host }}
	// and {{ .turn.port }} (UDP and TCP), {{ .turn.tlsHost }} (TURN over
	// TLS on 443), {{ .turn.iceServers }} (a JSON list of RTCIceServer
	// without credentials) and {{ .turn.secretName }} (key "secret", the
	// server's shared secret for time-limited credentials, coturn's
	// use-auth-secret).
	Turn bool `json:"turn,omitempty"`
	// Bucket gives the app an S3 bucket of its own in the cell's object
	// storage (E-300), with a key that reaches only that bucket; templates
	// see {{ .bucket.url }} (the S3 endpoint, path-style), {{ .bucket.host }},
	// {{ .bucket.port }}, {{ .bucket.name }}, {{ .bucket.region }} and
	// {{ .bucket.secretName }} (keys "accessKeyId" and "secretAccessKey").
	// Its objects are part of the app's backups and go with its data
	// (E-303).
	Bucket bool `json:"bucket,omitempty"`
	// BucketPublic also opens the bucket to browsers at
	// https://s3.<cell domain> (E-305): signed links only, for presigned
	// downloads and direct uploads from the app's own pages (CORS allows
	// its hosts). Templates see {{ .bucket.publicUrl }}. Company apps only:
	// an admin approves what opens to the internet.
	BucketPublic bool `json:"bucketPublic,omitempty"`
	// Mail gives the app a login of its own on the cell's mail server
	// (E-341), which sends only as <app>@<mail domain>, From: header
	// included: templates see {{ .mail.host }} and {{ .mail.port }} (plain
	// SMTP inside the cell, AUTH LOGIN), {{ .mail.from }} and
	// {{ .mail.username }} (the address) and {{ .mail.secretName }} (keys
	// "username" and "password"). The login goes with the app or when this
	// is unset. A personal app or a copy gets a login that sends nothing.
	Mail bool `json:"mail,omitempty"`
}

type Credential struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// Description tells the person what to enter.
	// +kubebuilder:validation:MaxLength=200
	Description string `json:"description,omitempty"`
}

// Cache holds its data in memory only: it starts empty after every restart
// and is never backed up, fit for a cache or a job queue the app refills.
type Cache struct {
	// Memory the cache holds at most; beyond it writes fail (nothing is
	// evicted, so a job queue loses nothing silently).
	// +kubebuilder:default="256Mi"
	Memory resource.Quantity `json:"memory,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.size == oldSelf.size",message="resizing the database is not supported yet"
// +kubebuilder:validation:XValidation:rule="self.engine == oldSelf.engine",message="the engine of a database cannot change"
type Database struct {
	// Engine: postgres (CloudNativePG), mariadb or mysql (E-301).
	// +kubebuilder:validation:Enum=postgres;mariadb;mysql
	Engine string `json:"engine"`
	// +kubebuilder:default="1Gi"
	Size resource.Quantity `json:"size,omitempty"`
	// Memory the database server gets, requested and its limit. Empty:
	// Postgres runs without a limit, MariaDB and MySQL get 256Mi and may
	// grow to 1Gi.
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// Resizing is not supported yet: a change could grow a volume, but its
// rollback could not shrink it again.
// +kubebuilder:validation:XValidation:rule="self.size == oldSelf.size",message="resizing a volume is not supported yet"
type Volume struct {
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string            `json:"name"`
	Size resource.Quantity `json:"size"`
	// MountPath in the container (image apps).
	MountPath string `json:"mountPath,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.groups) || size(self.groups) == 0 || self.auth.mode != 'none'",message="groups need a login (auth mode oidc or proxy)"
// +kubebuilder:validation:XValidation:rule="!(self.subdomain in ['auth', 'api', 'mcp', 'models', 'console', 'turn', 's3'])",message="subdomains auth, api, mcp, models, console, turn and s3 belong to the cell (identity, platform API, MCP gateway, model gateway, console, TURN server and object storage)"
// +kubebuilder:validation:XValidation:rule="!has(self.hosts) || self.hosts.all(h, h.subdomain != self.subdomain && self.hosts.exists_one(g, g.subdomain == h.subdomain))",message="each host has a subdomain of its own, not the app's"
// +kubebuilder:validation:XValidation:rule="!has(self.hosts) || size(self.hosts) == 0 || self.auth.mode != 'proxy'",message="an app behind the cell login (auth proxy) serves only its subdomain: another host would skip the login"
// +kubebuilder:validation:XValidation:rule="!has(self.clients) || size(self.clients) == 0 || self.auth.mode == 'oidc'",message="own clients need the app's own login (auth oidc): the app checks their tokens, the cell login takes none"
// +kubebuilder:validation:XValidation:rule="!has(self.domain) || !has(self.formerDomains) || !(self.domain in self.formerDomains)",message="the domain is not one of the former domains"
type Access struct {
	// Subdomain of the cell domain the app is reachable at.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	Subdomain string `json:"subdomain"`
	Port      int32  `json:"port"`
	// Service to route to; default: the app name. May use placeholders.
	Service string `json:"service,omitempty"`
	Auth    Auth   `json:"auth"`
	// Groups of the identity whose members may use the app; empty means
	// every user of the cell.
	// +kubebuilder:validation:MaxItems=32
	Groups []string `json:"groups,omitempty"`
	// Ports the app takes on the cell's address besides its web port
	// (E-214): a call's media, a game server, a mail or chat protocol. They
	// are open to everyone who reaches the address, the mesh's devices
	// included; the app checks who talks to it. Templates see the address
	// as {{ .cell.address }}.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q.port == p.port && q.protocol == p.protocol))",message="each port is opened once per protocol"
	Ports []Port `json:"ports,omitempty"`
	// Hosts are names of the cell's domain the app serves besides its
	// subdomain (E-228): a call's signalling, TURN over TLS. Like ports they
	// skip the cell login; the app checks who talks to it. Templates see
	// each as {{ .access.hosts.<name> }}.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=4
	Hosts []Host `json:"hosts,omitempty"`
	// Domain is a name of the company's own, outside the cell's domain,
	// the app is reached at (E-330): wiki.example.com. Once DNS points it
	// at the cell and its certificate is issued, it is the app's address
	// (templates read it as {{ .access.host }}); the cell address stays.
	// +kubebuilder:validation:MaxLength=240
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`
	Domain string `json:"domain,omitempty"`
	// FormerDomains are names the app moved away from (E-330): each sends
	// people on to the app's address (308), so links keep working. No
	// sign-in returns to them.
	// +listType=set
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:MaxLength=240
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`
	FormerDomains []string `json:"formerDomains,omitempty"`
	// Clients are the app's own clients on people's devices (E-331): a
	// phone or desktop app, a CLI. Each signs people in with their cell
	// account through a login client of its own, public (code with PKCE,
	// no secret), whose tokens are meant for the app; who may sign in
	// follows access.groups. Templates read each one's client ID as
	// {{ .clients.<name>.clientId }}.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=4
	Clients []Client `json:"clients,omitempty"`
}

// Client is one of an app's own clients on people's devices.
type Client struct {
	// Name of the client in templates: letters and digits only.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]{0,14}$`
	Name string `json:"name"`
	// RedirectURIs are where the client receives the sign-in: a path on
	// the app's addresses (/app/callback: its cell address and its own
	// domain, for links that open the phone app), a loopback address with
	// any port (http://127.0.0.1/callback, for a desktop app or a CLI), or
	// a scheme of the client's own (com.example.office:/callback). No
	// other site: a sign-in sent there would hand it the person's tokens.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:Pattern=`^(/[^\s*#]*|http://(127\.0\.0\.1|localhost|\[::1\])(/[^\s*#]*)?|[a-z][a-z0-9+-]*(\.[a-z0-9+-]+)+:/[^\s*#]*)$`
	RedirectURIs []string `json:"redirectUris"`
}

// Host is one more name of the cell's domain that leads to the app, with
// the app's certificate. An http host is a web address like the app's
// subdomain; on a tcp host the TLS ends at the cell's ingress (port 443)
// and the app gets the plain TCP stream, for any protocol over TLS.
// +kubebuilder:validation:XValidation:rule="!(self.subdomain in ['auth', 'api', 'mcp', 'models', 'console', 'turn', 's3'])",message="subdomains auth, api, mcp, models, console, turn and s3 belong to the cell (identity, platform API, MCP gateway, model gateway, console, TURN server and object storage)"
type Host struct {
	// Name of the host in templates: letters and digits only.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]{0,14}$`
	Name string `json:"name"`
	// Subdomain of the cell domain.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Subdomain string `json:"subdomain"`
	// +kubebuilder:validation:Enum=http;tcp
	// +kubebuilder:default=http
	Kind string `json:"kind,omitempty"`
	// Port of the service; default: access.port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`
	// Service to route to; default: access.service. May use
	// {{ .app.name }} and {{ .app.namespace }}, no other placeholder.
	// +kubebuilder:validation:MaxLength=253
	Service string `json:"service,omitempty"`
}

// Port is one port of the cell's address that leads to the app. The rules
// refuse the ports the cell's own services take on the address (the web,
// mail, the TURN server and its relay ports, the mesh relay, node ports,
// E-252); a port the machine itself listens on (SSH, the cluster, its
// network) stays closed by the live report of cmd/hostports (E-214).
// +kubebuilder:validation:XValidation:rule="self.protocol != 'TCP' || !(self.port in [25, 80, 443, 465, 993, 3478])",message="TCP ports 25, 80, 443, 465, 993 and 3478 belong to the cell (mail, web, TURN server; an app that needs TURN declares needs.turn)"
// +kubebuilder:validation:XValidation:rule="self.protocol != 'UDP' || !(self.port == 3478 || self.port == 41478 || (self.port >= 49152 && self.port <= 49407))",message="UDP ports 3478, 41478 and 49152 to 49407 belong to the cell (TURN server and its relay, mesh relay; an app that needs TURN declares needs.turn)"
// +kubebuilder:validation:XValidation:rule="self.port < 30000 || self.port > 32767",message="ports 30000 to 32767 belong to the cluster's node ports"
type Port struct {
	// Name of the port, short: also the name of its Service (port-<name>).
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,13}[a-z0-9])?$`
	Name string `json:"name"`
	// Description tells people what the port is for.
	// +kubebuilder:validation:MaxLength=200
	Description string `json:"description,omitempty"`
	// Port on the cell's address.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +kubebuilder:validation:Enum=TCP;UDP
	// +kubebuilder:default=TCP
	Protocol corev1.Protocol `json:"protocol,omitempty"`
	// TargetPort the app listens on; default: Port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	TargetPort int32 `json:"targetPort,omitempty"`
	// Service whose pods take the port; default: access.service. May use
	// {{ .app.name }} and {{ .app.namespace }}, no other placeholder.
	// +kubebuilder:validation:MaxLength=253
	Service string `json:"service,omitempty"`
}

// CellPort tells whether the cell keeps port n of proto for itself: the
// rules on Port refuse it. Keep both in step.
func CellPort(proto string, n int32) bool {
	if n >= 30000 && n <= 32767 {
		return true
	}
	if proto == "UDP" {
		return n == 3478 || n == 41478 || n >= 49152 && n <= 49407
	}
	return slices.Contains([]int32{25, 80, 443, 465, 993, 3478}, n)
}

// Target is the port the app listens on.
func (p Port) Target() int32 {
	if p.TargetPort != 0 {
		return p.TargetPort
	}
	return p.Port
}

// +kubebuilder:validation:XValidation:rule="self.mode == oldSelf.mode",message="changing the login mode is not supported; remove and reinstall the app"
type Auth struct {
	// +kubebuilder:validation:Enum=oidc;proxy;none
	Mode string `json:"mode"`
	// RedirectPaths are the OIDC callback paths of the app (mode oidc).
	RedirectPaths []string `json:"redirectPaths,omitempty"`
	// SecretKeys names the keys of the client secret ({{ .auth.secretName }})
	// the way the app or chart expects them.
	SecretKeys SecretKeys `json:"secretKeys,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.clientId) ? self.clientId : 'clientId') != (has(self.clientSecret) ? self.clientSecret : 'clientSecret')",message="clientId and clientSecret must be different keys"
type SecretKeys struct {
	// +kubebuilder:default=clientId
	ClientID string `json:"clientId,omitempty"`
	// +kubebuilder:default=clientSecret
	ClientSecret string `json:"clientSecret,omitempty"`
}

type Health struct {
	// +kubebuilder:default="/"
	Path string `json:"path,omitempty"`
	// TimeoutSeconds after which an unhealthy app needs attention.
	// +kubebuilder:default=300
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}

// +kubebuilder:validation:Enum=Installing;Ready;Updating;RollingBack;Restoring;NeedsAttention;Removing
type Phase string

const (
	PhaseInstalling     Phase = "Installing"
	PhaseReady          Phase = "Ready"
	PhaseUpdating       Phase = "Updating"
	PhaseRollingBack    Phase = "RollingBack"
	PhaseRestoring      Phase = "Restoring"
	PhaseNeedsAttention Phase = "NeedsAttention"
	PhaseRemoving       Phase = "Removing"
)

type AppStatus struct {
	Phase              Phase  `json:"phase,omitempty"`
	Version            string `json:"version,omitempty"`
	URL                string `json:"url,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	// LastBackup is the newest completed backup.
	LastBackup *LastBackup `json:"lastBackup,omitempty"`
	// RestoreTest is how the app's last restore test went (E-275).
	RestoreTest *RestoreTest `json:"restoreTest,omitempty"`
	// Archives are the WAL archives the app's database wrote to, oldest
	// first, each with when it became the one written to; the last is in
	// use. An earlier one goes once no backup needs it (E-269).
	Archives []Archive `json:"archives,omitempty"`
	// PausedBy names the Restore the operator stopped managing the app for.
	PausedBy string `json:"pausedBy,omitempty"`
	// WorkloadGeneration is the spec generation the operator configured the
	// workloads for (for Helm apps: and Flux applied) since the app was last
	// paused; 0 while paused.
	WorkloadGeneration int64 `json:"workloadGeneration,omitempty"`
	// MCPEndpoint is where the cell's gateway reaches the app's MCP
	// endpoint; set once the app's service is up.
	MCPEndpoint string `json:"mcpEndpoint,omitempty"`
	// RestartChecked is the UID of the running restart change whose new
	// pods passed a health check after they rolled out.
	RestartChecked string `json:"restartChecked,omitempty"`
	// ExpiresAt is when the operator removes a personal app unless its
	// owner opens it before (E-192); unset for a company app.
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// ExpiryWarned is the expiresAt the owner was warned of.
	ExpiryWarned *metav1.Time `json:"expiryWarned,omitempty"`
	// Ports says for each port of access.ports whether it is open.
	// +listType=map
	// +listMapKey=name
	Ports []PortStatus `json:"ports,omitempty"`
	// Hosts says where each host of access.hosts is served, once it is.
	// +listType=map
	// +listMapKey=name
	Hosts []HostStatus `json:"hosts,omitempty"`
	// Domain says how far the app's own domain is (E-330).
	Domain *DomainStatus `json:"domain,omitempty"`
	// FormerDomains say how far each name the app moved from is: Live
	// once it sends people on.
	FormerDomains []DomainStatus `json:"formerDomains,omitempty"`
	// Clients are the login clients of the app's own clients (E-331), as
	// the identity has them.
	// +listType=map
	// +listMapKey=name
	Clients []ClientStatus `json:"clients,omitempty"`
	// Data is what the app keeps on its volumes; set on cells with
	// Longhorn storage.
	Data *DataStatus `json:"data,omitempty"`
	// Mail is how the app sends mail (E-341); set once its login is there.
	Mail *MailStatus `json:"mail,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Where the second copy of an app's data stands (E-244).
const (
	CopyOff     = "Off"     // one copy of each volume
	CopyCopying = "Copying" // a second copy is being made
	CopyOn      = "On"      // each volume has a copy on two machines
	CopyWaiting = "Waiting" // for a second machine the app can run on
)

// MailStatus is how an app that declares mail sends it (E-341).
type MailStatus struct {
	// Address is the app's sender address and the login's name.
	Address string `json:"address"`
	// Sends is false for a personal app or a copy: their login does not
	// work, so they send nothing as the company.
	Sends bool `json:"sends"`
	// Relay is the admin's mail server the app's mail goes out through;
	// empty while the cell's own server delivers it.
	Relay string `json:"relay,omitempty"`
}

// DataStatus is the size of an app's volumes and their copies.
type DataStatus struct {
	// Size is what the app's volume claims ask for together.
	Size resource.Quantity `json:"size"`
	// Volumes counts the app's volumes, Copied those with a healthy copy
	// on two machines.
	Volumes int32 `json:"volumes"`
	Copied  int32 `json:"copied"`
	// SecondCopy is Off, Copying, On or Waiting.
	SecondCopy string `json:"secondCopy"`
	// Machines hold a healthy copy of the app's volumes, sorted (E-350).
	Machines []string `json:"machines,omitempty"`
}

// States of an app's port.
const (
	PortOpen     = "Open"     // on Address
	PortInternal = "Internal" // the cell has no outside address: reached inside it only
	PortWaiting  = "Waiting"  // for its service
	PortBlocked  = "Blocked"  // another app holds it, or its service cannot take it
)

// PortStatus is where a port of the app is reached, or why it is not.
type PortStatus struct {
	Name string `json:"name"`
	// State: Open, Internal, Waiting or Blocked; Message says why.
	State string `json:"state"`
	// Address the port is open on; empty unless Open.
	Address string `json:"address,omitempty"`
	Message string `json:"message,omitempty"`
}

// HostStatus is where a host of the app is reached: https://<host> for an
// http host, <host>:443 for a tcp host.
type HostStatus struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// How far an app's own domain is (E-330).
const (
	DomainWaiting = "Waiting" // for DNS to point the name at the cell
	DomainIssuing = "Issuing" // its certificate
	DomainLive    = "Live"    // the app's address
)

// DomainStatus is the app's own domain: the DNS record that points it at
// the cell, and how far it is.
type DomainStatus struct {
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=Waiting;Issuing;Live
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// Record is the DNS record to set at the domain's provider; empty on a
	// cell that cannot serve the domain.
	Record *DNSRecord `json:"record,omitempty"`
}

// ClientStatus is the login client of one of the app's own clients.
type ClientStatus struct {
	Name     string `json:"name"`
	ClientID string `json:"clientId"`
	// Issuer is where the client signs people in (OpenID Connect).
	Issuer string `json:"issuer"`
}

// DNSRecord is one record to set in DNS.
type DNSRecord struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

type LastBackup struct {
	Name string      `json:"name"`
	At   metav1.Time `json:"at"`
}

// +kubebuilder:object:root=true
type AppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []App `json:"items"`
}

func init() {
	register(&App{}, &AppList{})
}
