package v1alpha1

import (
	"cmp"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"text/template"

	jsonpatch "github.com/evanphx/json-patch/v5"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Lifecycle of Backup, Restore, ChangeRequest and Task.
// +kubebuilder:validation:Enum=Pending;WaitingForApproval;WaitingForInput;Running;Completed;Failed;Succeeded;RolledBack;Rejected
type RunPhase string

const (
	RunPending            RunPhase = "Pending"
	RunWaitingForApproval RunPhase = "WaitingForApproval"
	RunWaitingForInput    RunPhase = "WaitingForInput"
	RunRunning            RunPhase = "Running"
	RunCompleted          RunPhase = "Completed"
	RunFailed             RunPhase = "Failed"
	RunSucceeded          RunPhase = "Succeeded"
	RunRolledBack         RunPhase = "RolledBack"
	RunRejected           RunPhase = "Rejected"
)

// Backup is one backup of an app outside the cell: its database (base
// backup in the object store, WAL archived continuously) and its volumes
// (restic snapshot tagged with the backup name and database backup).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.app`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Completed",type=date,JSONPath=`.status.completedAt`
type Backup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BackupSpec   `json:"spec"`
	Status BackupStatus `json:"status,omitempty"`
}

type BackupSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="app is immutable"
	App string `json:"app"`
	// Reason: scheduled, manual, pre-change or a free text.
	Reason string `json:"reason,omitempty"`
}

type BackupStatus struct {
	Phase       RunPhase     `json:"phase,omitempty"`
	Message     string       `json:"message,omitempty"`
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// Database is set when the app has a database.
	Database *DatabaseBackup `json:"database,omitempty"`
	// Volumes is the restic snapshot of the app's volumes.
	VolumesSnapshot string `json:"volumesSnapshot,omitempty"`
	// Claims are the volumes in the snapshot.
	Claims []string `json:"claims,omitempty"`
	// ClaimsRecorded is true when Claims is the complete list (also when
	// empty); older backups did not record their volumes.
	ClaimsRecorded bool `json:"claimsRecorded,omitempty"`
	// Bucket is true when the snapshot holds the objects of the app's
	// bucket (E-300).
	Bucket bool `json:"bucket,omitempty"`
	// Dump names the engine (mariadb or mysql) of the app's database whose
	// dump the snapshot holds (E-301).
	Dump string `json:"dump,omitempty"`
}

// NewestCompleted is the app's backup that completed last, if any.
func NewestCompleted(backups []Backup, app string) *Backup {
	var last *Backup
	for i := range backups {
		b := &backups[i]
		if b.Spec.App == app && b.Status.Phase == RunCompleted && b.Status.CompletedAt != nil &&
			(last == nil || b.Status.CompletedAt.After(last.Status.CompletedAt.Time)) {
			last = b
		}
	}
	return last
}

type DatabaseBackup struct {
	// ServerName is the archive the backup and its WAL live in.
	ServerName string `json:"serverName"`
	BackupID   string `json:"backupId,omitempty"`
}

// +kubebuilder:object:root=true
type BackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Backup `json:"items"`
}

// Restore brings an app back to the state of a backup: it stops the app,
// restores its volumes and database, and starts it again. The backup is
// found by name in the object store, so a fresh cell can restore too.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.app`
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.spec.backup`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
type Restore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RestoreSpec   `json:"spec"`
	Status RestoreStatus `json:"status,omitempty"`
}

type RestoreSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="app is immutable"
	App string `json:"app"`
	// Backup name, or "latest" for the newest backup of the app.
	// +kubebuilder:default=latest
	Backup string `json:"backup,omitempty"`
	// Change names the ChangeRequest this restore rolls back; it then runs
	// under that change's hold on the app.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="change is immutable"
	Change string `json:"change,omitempty"`
	// Machine names a machine declared gone: the restore brings back only
	// the volumes whose only copy was on it, and the database only if its
	// volume was there. The app keeps all else as it is.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="machine is immutable"
	Machine string `json:"machine,omitempty"`
}

// LostClaim is a volume claim of the app whose only copy was on a machine
// declared gone, as it was: the restore makes it again from this.
type LostClaim struct {
	Name            string                           `json:"name"`
	UID             string                           `json:"uid"`
	Labels          map[string]string                `json:"labels,omitempty"`
	Annotations     map[string]string                `json:"annotations,omitempty"`
	OwnerReferences []metav1.OwnerReference          `json:"ownerReferences,omitempty"`
	Spec            corev1.PersistentVolumeClaimSpec `json:"spec"`
}

type RestoreStatus struct {
	Phase       RunPhase     `json:"phase,omitempty"`
	Message     string       `json:"message,omitempty"`
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// Step is the current step: lookup, check, stop, volumes, database, start.
	Step string `json:"step,omitempty"`
	// Resolved is what the backup name pointed to in the object store.
	Resolved *ResolvedBackup `json:"resolved,omitempty"`
	// Replicas of the app's workloads before it was stopped.
	Replicas map[string]int32 `json:"replicas,omitempty"`
	// AppUID binds the restore to the app it started on.
	AppUID string `json:"appUID,omitempty"`
	// Lost and LostDatabase are what a restore for a machine declared gone
	// brings back: volume claims, and whether the database's volume.
	Lost         []LostClaim `json:"lost,omitempty"`
	LostDatabase bool        `json:"lostDatabase,omitempty"`
}

type ResolvedBackup struct {
	Backup          string          `json:"backup"`
	VolumesSnapshot string          `json:"volumesSnapshot,omitempty"`
	Database        *DatabaseBackup `json:"database,omitempty"`
	// Claims in the snapshot, complete if ClaimsRecorded.
	Claims         []string `json:"claims,omitempty"`
	ClaimsRecorded bool     `json:"claimsRecorded,omitempty"`
	// Bucket: the snapshot holds the objects of the app's bucket.
	Bucket bool `json:"bucket,omitempty"`
	// Dump: the engine of the database whose dump the snapshot holds.
	Dump string `json:"dump,omitempty"`
}

// +kubebuilder:object:root=true
type RestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Restore `json:"items"`
}

// ChangeRequest is a proposed or executed change to an app: who wants it,
// why, the diff, and what happened. All ChangeRequests together are the
// change log. An approved change runs as backup, change, health check and,
// on failure, rollback to the backup.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cr
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.app`
// +kubebuilder:printcolumn:name="Requester",type=string,JSONPath=`.spec.requester.name`
// Its backup and rollback are named <name>-pre and <name>-rollback.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 244",message="name must be at most 244 characters"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ChangeRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ChangeRequestSpec   `json:"spec"`
	Status ChangeRequestStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(oldSelf.patch) || self.patch == oldSelf.patch",message="patch is immutable"
// +kubebuilder:validation:XValidation:rule="self.action == oldSelf.action",message="action is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.replace) == has(oldSelf.replace) && (!has(self.replace) || self.replace == oldSelf.replace)",message="replace is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.backup) == has(oldSelf.backup) && (!has(self.backup) || self.backup == oldSelf.backup)",message="backup is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.deleteData) && self.deleteData) == (has(oldSelf.deleteData) && oldSelf.deleteData)",message="deleteData is immutable"
// +kubebuilder:validation:XValidation:rule="self.action in ['remove', 'restore', 'restart'] || has(self.patch)",message="install and update need a patch"
// +kubebuilder:validation:XValidation:rule="self.action != 'restart' || !has(self.patch)",message="restart takes no patch"
// +kubebuilder:validation:XValidation:rule="self.action == 'restore' || !has(self.backup)",message="backup is only for action restore"
// +kubebuilder:validation:XValidation:rule="self.action != 'restore' || (has(self.backup) && size(self.backup) > 0 && self.backup != 'latest')",message="restore needs the name of a backup"
// +kubebuilder:validation:XValidation:rule="self.action == 'remove' || !has(self.deleteData) || !self.deleteData",message="deleteData is only for action remove"
// +kubebuilder:validation:XValidation:rule="has(self.task) == has(oldSelf.task) && (!has(self.task) || self.task == oldSelf.task)",message="task is immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.approval.decision) || (has(self.checks) == has(oldSelf.checks) && (!has(self.checks) || self.checks == oldSelf.checks))",message="checks change only until the change is decided"
// +kubebuilder:validation:XValidation:rule="self.action in ['update', 'install', 'restart'] || !has(self.checks)",message="checks are only for update, install and restart"
type ChangeRequestSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="app is immutable"
	App string `json:"app"`
	// Action: update applies Patch as a JSON merge patch on the App spec;
	// install creates the app with Patch as its spec; remove deletes the
	// app; restore brings back the data of Backup; restart rolls out new
	// pods of the app's workloads, spec and data unchanged.
	// +kubebuilder:validation:Enum=update;install;remove;restore;restart
	// +kubebuilder:default=update
	Action string `json:"action,omitempty"`
	// Backup to restore (action restore), by name: approvers see what comes
	// back, and the change's own backup cannot be mistaken for "latest".
	Backup string `json:"backup,omitempty"`
	// DeleteData (action remove) also deletes the data the app leaves in
	// the cell: volumes, database and secrets. Its backups stay.
	DeleteData bool      `json:"deleteData,omitempty"`
	Requester  Requester `json:"requester"`
	// Task an agent proposed the change in (its steps lead up to it).
	Task   string `json:"task,omitempty"`
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:Enum=low;medium;high
	// +kubebuilder:default=medium
	Risk string `json:"risk,omitempty"`
	// Patch is a JSON merge patch on the App spec (install: the spec).
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Patch *apiextensionsv1.JSON `json:"patch,omitempty"`
	// Manifest is the whole app spec a deploy's update puts in place, which
	// later deploys of the app compare with (E-195); an install's is its
	// Patch.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Manifest *apiextensionsv1.JSON `json:"manifest,omitempty"`
	// Replace is the whole app spec a deploy's update writes instead of
	// applying Patch, when the update sets a null, which a merge patch
	// cannot write (E-195). The update pins the app's generation, so no
	// edit since is lost.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Replace *apiextensionsv1.JSON `json:"replace,omitempty"`
	// Approval is required before anything changes. Only the platform API
	// decides, in a call of its own or by a policy when it records the
	// change (E-95), and records who decided (admission policy
	// cell-change-approval).
	// +kubebuilder:default={"required":true}
	Approval Approval `json:"approval,omitempty"`
	// Checks the app must pass once it is healthy with the change (E-108).
	// +kubebuilder:validation:MaxItems=8
	Checks []Check `json:"checks,omitempty"`
}

// AppliesItself tells whether the change is one an agent may make without
// a person (E-95, E-205, E-237): a restart; an update to another version,
// with other resources or with other env and files, which the operator's
// snapshot and rollback bring back (NeedsPerson holds the configuration to
// what the app marks safe); or an install, which a remove undoes (the API
// holds it to the catalog). Anything else, and anything it cannot read,
// waits for a person.
func (s ChangeRequestSpec) AppliesItself() bool {
	if s.Replace != nil || s.Manifest != nil {
		return false
	}
	switch s.Action {
	case "restart":
		return s.Patch == nil
	case "install":
		return s.Patch != nil
	case "update":
		// A check that fails after the app was healthy rolls the data back
		// over what people wrote since: a person decides on that.
		return s.Patch != nil && len(s.Checks) == 0 && patchWithin(s.Patch.Raw, selfApplying)
	}
	return false
}

// AppliesItselfOn is AppliesItself for a change of app (nil while it is not
// installed). A copy is the agent's to try a change on (E-319): it holds no
// one's work, reaches no other app but through its sign-in (E-318) and
// keeps no backups, so its removal applies itself, and so does an update of the fields any
// update may patch on its own, with checks too. Its access and source stay
// a person's to change: it holds its original's data. Making a copy waits
// for a person.
func (s ChangeRequestSpec) AppliesItselfOn(app *App) bool {
	if app == nil || app.Spec.CopyOf == nil || s.Replace != nil || s.Manifest != nil {
		return s.AppliesItself()
	}
	switch s.Action {
	case "remove":
		return true
	case "update":
		return s.Patch != nil && patchWithin(s.Patch.Raw, selfApplying)
	}
	return s.AppliesItself()
}

// Postgres tells whether the app's database is CloudNativePG's.
func (a *App) Postgres() bool {
	return a.Spec.Needs.Database != nil && a.Spec.Needs.Database.Engine == "postgres"
}

// MySQL tells whether the app's database is a MariaDB or MySQL of its own.
func (a *App) MySQL() bool {
	return a.Spec.Needs.Database != nil && a.Spec.Needs.Database.Engine != "postgres"
}

// HasData tells whether the app keeps data of its own: a database,
// volumes, a bucket, or a chart (whose volumes show only once it runs).
func (a *App) HasData() bool {
	return a.Spec.Needs.Database != nil || len(a.Spec.Needs.Volumes) > 0 || a.Spec.Needs.Bucket || a.Spec.Source.Helm != nil
}

// Backed tells whether the platform backs the app up: an app with data
// that is neither personal (E-189) nor a copy (E-318). A copy reads its
// original's backups and writes none.
func (a *App) Backed() bool {
	return a.HasData() && a.Spec.Owner == "" && a.Spec.CopyOf == nil
}

// CopySpec is the spec of a copy of the app that a backup fills (E-318):
// the same app, its title and subdomain marked with suffix, without its
// ports, hosts, MCP endpoint, second copy and public bucket.
func (a *App) CopySpec(backup, suffix, title string) AppSpec {
	spec := a.Spec.DeepCopy()
	spec.CopyOf = &CopyOf{App: a.Name, Backup: backup}
	spec.Title = cmp.Or(spec.Title, a.Name) + " (" + title + ")"
	spec.Access.Subdomain = cmp.Or(spec.Access.Subdomain, a.Name) + suffix
	spec.Access.Ports, spec.Access.Hosts, spec.Access.Domain, spec.Access.Clients = nil, nil, "", nil
	spec.MCP, spec.SecondCopy, spec.Needs.BucketPublic = nil, false, false
	return *spec
}

// BackupApp is the app whose backups the app's restores read: its original
// for a copy, else itself.
func (a *App) BackupApp() string {
	if a.Spec.CopyOf != nil {
		return a.Spec.CopyOf.App
	}
	return a.Name
}

// NeedsPerson reports whether a person decides on a change that applies
// itself by its kind (E-205), as the app, as it is or after the change's
// merge patch (nil for none), may end up where no rollback brings it back
// or its configuration changes too. New pods can start a newer
// image than the one that ran: an image app on an unpinned `latest` tag,
// which Kubernetes pulls again on every start. A patch that does not
// apply, a tag with a placeholder other than the version, or an update of
// a chart, whose images show only once it runs, or of an image app whose
// repository holds a placeholder, which may name another image then,
// counts as one. So does a patch of more than the title or resources of an
// app with data: a new version may migrate the data on start, and the old
// one may not run on it again; and a new version of an app whose templates
// read the version or digest outside the image tags, which changes its
// configuration with it. Any change of a chart app waits: a restart may
// drop what one of its workloads keeps only in memory (a queue without
// persistence), which the platform cannot see. A copy holds no one's work
// (E-319): of all this only a configuration that is not safe counts.
func (a *App) NeedsPerson(patch *apiextensionsv1.JSON) bool {
	tries := a.Spec.CopyOf != nil
	if !tries && (a.Spec.Source.Helm != nil || pullsLatest(a.Spec)) {
		return true
	}
	if patch == nil {
		return false
	}
	if !tries && a.HasData() && !patchWithin(patch.Raw, keepsData) {
		return true
	}
	raw, err := json.Marshal(a.Spec)
	if err == nil {
		raw, err = jsonpatch.MergePatch(raw, patch.Raw)
	}
	var next AppSpec
	if err != nil || json.Unmarshal(raw, &next) != nil || !configSafe(a.Spec, next) {
		return true
	}
	if tries {
		return false
	}
	if pullsLatest(next) || next.Source.Helm != nil {
		return true
	}
	if (next.Version != a.Spec.Version || next.Digests[next.Version] != a.Spec.Digests[a.Spec.Version]) && rendersVersion(a.Spec) {
		return true
	}
	src := next.Source.Image
	return src != nil && (strings.Contains(src.Repository, "{{") ||
		slices.ContainsFunc(src.Containers, func(c Container) bool { return strings.Contains(c.Repository, "{{") }))
}

func pullsLatest(s AppSpec) bool {
	src := s.Source.Image
	if src == nil {
		return false
	}
	tag := src.Tag
	if tag == "" {
		tag = s.Version
	}
	return floats(tag, s.Version) && s.Digests[s.Version] == "" ||
		slices.ContainsFunc(src.Containers, func(c Container) bool { return c.Tag != "" && floats(c.Tag, s.Version) })
}

// RunsLatest reports whether one of the pod specs (of pods or of workload
// templates) has an image without a digest on the `latest` tag or none,
// which a new pod pulls again (E-205), or one pulled Always, which a
// workload keeps after an update drops the digest: it covers what a chart
// renders, which the app's spec does not show.
func RunsLatest(specs ...corev1.PodSpec) bool {
	for _, p := range specs {
		for _, c := range append(slices.Clone(p.InitContainers), p.Containers...) {
			name := c.Image[strings.LastIndex(c.Image, "/")+1:]
			tag, tagged := "", strings.Contains(name, ":")
			if tagged {
				tag = name[strings.LastIndex(name, ":")+1:]
			}
			if !strings.Contains(c.Image, "@") && (!tagged || tag == "latest") || c.ImagePullPolicy == corev1.PullAlways {
				return true
			}
		}
	}
	return false
}

// rendersVersion tells whether a template outside the image tags may read
// the app's version or digest: any but a plain field other than those.
func rendersVersion(s AppSpec) bool {
	if src := s.Source.Image; src != nil {
		img := *src
		img.Tag, img.Containers = "", slices.Clone(src.Containers)
		for i := range img.Containers {
			img.Containers[i].Tag = ""
		}
		s.Source.Image = &img
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return true
	}
	for _, m := range templateAction.FindAllSubmatch(raw, -1) {
		f := string(m[1])
		if !plainField.MatchString(f) || f == ".app" || f == ".app.version" || f == ".app.digest" {
			return true
		}
	}
	return false
}

var (
	templateAction = regexp.MustCompile(`\{\{-?\s*(.*?)\s*-?\}\}`)
	plainField     = regexp.MustCompile(`^(\.[A-Za-z_][A-Za-z0-9_]*)+$`)
)

// versionPlaceholder is the app's version in a template ({{ .app.version }}).
var versionPlaceholder = regexp.MustCompile(`\{\{-?\s*\.app\.version\s*-?\}\}`)

// floats tells whether an image tag, its version filled in, is `latest` or
// holds a placeholder the version does not fill.
func floats(tag, version string) bool {
	// The renderer may trim what is left around it ({{ .app.version -}}).
	tag = strings.TrimSpace(versionPlaceholder.ReplaceAllLiteralString(tag, version))
	return tag == "latest" || strings.Contains(tag, "{{")
}

// selfApplying is what an update may patch on its own: true for a field
// taken whole, a map for an object whose fields count one by one. Not the
// chart, its repository or the image (as unreviewed as a new manifest),
// needs and subdomain (they can cost money or reach outside), access
// (rights), the health check (it decides on the rollback), owner, tools
// for assistants, backups or architectures.
// keepsData is what an update of an app with data may patch on its own:
// neither changes the image the data was written by.
// Env and files count only as far as the app marks them safe (configSafe).
var keepsData = map[string]any{
	"title":  true,
	"source": map[string]any{"image": map[string]any{"resources": true, "env": true, "files": true}},
}

var selfApplying = map[string]any{
	"version": true, "digests": true, "title": true,
	"source": map[string]any{
		"helm":  map[string]any{"version": true},
		"image": map[string]any{"tag": true, "resources": true, "env": true, "files": true},
	},
}

// configSafe tells whether the env and files of next differ from those of
// s only in what s marks safe (E-237), each set to a plain value: one read
// from elsewhere or with a template may bring in a secret, and a file that
// runs is code.
func configSafe(s, next AppSpec) bool {
	var from, to ImageSource
	if s.Source.Image != nil {
		from = *s.Source.Image
	}
	if next.Source.Image != nil {
		to = *next.Source.Image
	}
	// No template of ours and no $(VAR) of Kubernetes: either would put
	// another value, a secret too, where the agent reads it back in logs.
	plain := func(v string) bool { return !strings.Contains(v, "{{") && !strings.Contains(v, "$(") }
	was := map[string]corev1.EnvVar{}
	for _, e := range from.Env {
		was[e.Name] = e
	}
	now := map[string]corev1.EnvVar{}
	for _, e := range to.Env {
		now[e.Name] = e
		if old, ok := was[e.Name]; (!ok || !reflect.DeepEqual(old, e)) && (!slices.Contains(s.SafeConfig.Env, e.Name) || e.ValueFrom != nil || !plain(e.Value)) {
			return false
		}
	}
	for name := range was {
		if _, ok := now[name]; !ok && !slices.Contains(s.SafeConfig.Env, name) {
			return false
		}
	}
	files := map[string]File{}
	for _, f := range from.Files {
		files[f.Path] = f
	}
	kept := map[string]bool{}
	for _, f := range to.Files {
		kept[f.Path] = true
		if old, ok := files[f.Path]; (!ok || old != f) && (!slices.Contains(s.SafeConfig.Files, f.Path) || f.Executable || !plain(f.Content)) {
			return false
		}
	}
	for p := range files {
		if !kept[p] && !slices.Contains(s.SafeConfig.Files, p) {
			return false
		}
	}
	return true
}

// patchWithin tells whether the merge patch raw is an object that sets
// only fields of allowed.
func patchWithin(raw json.RawMessage, allowed map[string]any) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false
	}
	for k, v := range obj {
		switch a := allowed[k].(type) {
		case bool:
		case map[string]any:
			if !patchWithin(v, a) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Check is what a change must show beyond the health check, for a span
// from when the app is healthy with it: its memory, processor or response
// time stays below a limit, or no container restarts. A check that fails while the
// change still holds the app fails the change (an update rolls back); one
// that fails later opens a diagnose task.
//
// +kubebuilder:validation:XValidation:rule="self.kind in ['noRestarts', 'logLineGone'] ? !has(self.max) : has(self.max)",message="memoryBelow, cpuBelow and responseTimeBelow take max, noRestarts and logLineGone take none"
// +kubebuilder:validation:XValidation:rule="(self.kind == 'logLineGone') == has(self.text)",message="logLineGone takes the text of the line, the other kinds take none"
// +kubebuilder:validation:XValidation:rule="self.kind != 'responseTimeBelow' || self.max < 10000",message="responseTimeBelow takes a max below 10000 ms: a probe gives up after 10 s"
type Check struct {
	// Kind: memoryBelow (bytes of all the app's containers together),
	// cpuBelow (millicores of all its containers together),
	// responseTimeBelow (milliseconds of the probes through the app's public
	// address, E-312), noRestarts, or logLineGone (no log line of the app
	// holds Text, E-317).
	// +kubebuilder:validation:Enum=memoryBelow;cpuBelow;responseTimeBelow;noRestarts;logLineGone
	Kind string `json:"kind"`
	// Text is the phrase a logLineGone check looks for in the app's log
	// lines, as written there.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Text string `json:"text,omitempty"`
	// Max is the limit the app stays below: bytes, millicores or
	// milliseconds.
	// +kubebuilder:validation:Minimum=1
	Max int64 `json:"max,omitempty"`
	// For is how long the check runs, in seconds of whole minutes: the
	// metrics store measures it by minute.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:validation:MultipleOf=60
	For int64 `json:"for"`
}

type CheckResult struct {
	// State is empty while the check runs. Passed and Failed are the
	// verdict; Inconclusive: the metrics store did not answer enough;
	// Ended: a later change of the app, or its removal, came first.
	// +kubebuilder:validation:Enum=Passed;Failed;Inconclusive;Ended
	State string `json:"state,omitempty"`
	// Observed is the highest value of the check's span: bytes,
	// millicores, milliseconds or restarts; for logLineGone the lines that
	// held the text.
	Observed *int64 `json:"observed,omitempty"`
	// Before is the highest value of as long a span before the change
	// (at most a day), for comparison.
	Before  *int64       `json:"before,omitempty"`
	Message string       `json:"message,omitempty"`
	At      *metav1.Time `json:"at,omitempty"`
}

type Requester struct {
	// +kubebuilder:validation:Enum=Human;Agent;Operator
	Kind string `json:"kind"`
	Name string `json:"name"`
	// ID is the account id of a Human requester, where it is recorded: a
	// later account of the same name is someone else (E-227).
	// +optional
	ID string `json:"id,omitempty"`
}

type Approval struct {
	// +kubebuilder:default=true
	Required bool `json:"required,omitempty"`
	// +kubebuilder:validation:Enum=Approved;Rejected
	Decision string `json:"decision,omitempty"`
	By       string `json:"by,omitempty"`
	// ByID is the decider's account id: a private task hears only its
	// requester's reason (E-236).
	ByID string       `json:"byID,omitempty"`
	At   *metav1.Time `json:"at,omitempty"`
	// Reason is why the decider rejected the change, if they said: the
	// task that proposed it hears it as their reply (E-178).
	// +kubebuilder:validation:MaxLength=1000
	// +optional
	Reason string `json:"reason,omitempty"`
	// The groups a decider limited to some apps decides for: their
	// departments and those departments' teams. The change runs only while
	// its app, as it is and as the change makes it, is Within them.
	// +optional
	Scope []string `json:"scope,omitempty"`
	// The app such a decider decided on: one installed again under its
	// name since is another app.
	// +optional
	AppUID string `json:"appUID,omitempty"`
}

// Within tells whether an app open to groups is within scope: every group
// is in it, and there is one at least, as an app open to everyone is no
// department's.
func Within(scope, groups []string) bool {
	for _, g := range groups {
		if !slices.Contains(scope, g) {
			return false
		}
	}
	return len(groups) > 0
}

// ServiceName resolves the service an app's port reaches: the app's own
// name when tmpl is empty, else tmpl as a template over what no change
// moves, the app's name and namespace ({{ .app.name }}). A template that
// reads more, say the version, is an error (E-214).
func ServiceName(tmpl, app string) (string, error) {
	if tmpl == "" {
		return app, nil
	}
	t, err := template.New("service").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, map[string]any{"app": map[string]any{"name": app, "namespace": "app-" + app}}); err != nil {
		return "", err
	}
	return b.String(), nil
}

// Subdomains are the app's subdomain and those of its extra hosts.
func (a Access) Subdomains() []string {
	subs := []string{a.Subdomain}
	for _, h := range a.Hosts {
		subs = append(subs, h.Subdomain)
	}
	return subs
}

// OpensPorts tells whether app's access after holds a port or an extra
// host (E-228) that access before does not, as it reaches it: one opened or
// moved, also onto the pods of another service, skips the cell login and
// reaches past any department. Closing one, describing or naming it anew
// or spelling out a default opens nothing.
func OpensPorts(app string, before, after Access) bool {
	hosts := func(a Access) []Host {
		hs := make([]Host, 0, len(a.Hosts))
		for _, h := range a.Hosts {
			h.Name, h.Kind, h.Port = "", cmp.Or(h.Kind, "http"), cmp.Or(h.Port, a.Port)
			if svc, err := ServiceName(cmp.Or(h.Service, a.Service), app); err == nil {
				h.Service = svc
			}
			hs = append(hs, h)
		}
		return hs
	}
	had := hosts(before)
	for _, h := range hosts(after) {
		if !slices.Contains(had, h) {
			return true
		}
	}
	reach := func(a Access) []Port {
		ps := make([]Port, 0, len(a.Ports))
		for _, p := range a.Ports {
			p.Description, p.TargetPort = "", p.Target()
			if p.Protocol == "" {
				p.Protocol = corev1.ProtocolTCP
			}
			if p.Service == "" {
				p.Service = a.Service
			}
			// A name that does not resolve opens no port: its text stands.
			if svc, err := ServiceName(p.Service, app); err == nil {
				p.Service = svc
			}
			ps = append(ps, p)
		}
		return ps
	}
	was := reach(before)
	for _, p := range reach(after) {
		if !slices.Contains(was, p) {
			return true
		}
	}
	return false
}

type ChangeRequestStatus struct {
	Phase      RunPhase     `json:"phase,omitempty"`
	Message    string       `json:"message,omitempty"`
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// Backup taken before the change (rollback point).
	Backup string `json:"backup,omitempty"`
	// AppliedAt is when the change was written to the App.
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`
	// HealthFrom is when the health window started: once the operator and
	// Flux were done with the applied spec.
	HealthFrom *metav1.Time `json:"healthFrom,omitempty"`
	// Restore used for the rollback.
	Restore string `json:"restore,omitempty"`
	// PreviousSpec is the App spec before the change.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	PreviousSpec *apiextensionsv1.JSON `json:"previousSpec,omitempty"`
	// BaseGeneration is the App generation PreviousSpec was read at.
	BaseGeneration int64 `json:"baseGeneration,omitempty"`
	// AppliedGeneration is the App generation that carries the change.
	AppliedGeneration int64 `json:"appliedGeneration,omitempty"`
	// AppUID binds the change to the app it started on.
	AppUID string `json:"appUID,omitempty"`
	// RolledOutAt is, for a restart, when every workload ran its new pods.
	RolledOutAt *metav1.Time `json:"rolledOutAt,omitempty"`
	// CheckedFrom is when the checks started: the app was healthy with the
	// change and had a moment to settle.
	CheckedFrom *metav1.Time `json:"checkedFrom,omitempty"`
	// Checks holds the result of each of spec.checks, in its order.
	Checks []CheckResult `json:"checks,omitempty"`
	// FollowedBy is who hears how the change went (E-109): Task, the task
	// that proposed it, woken with each news; Diagnose, diagnose tasks, as
	// for a change no task proposed, because its task could not take the
	// news; Deploy, the person of the deploy that recorded it (E-197).
	// Empty for a change nobody follows.
	// +kubebuilder:validation:Enum=Task;Deploy;Diagnose
	FollowedBy string `json:"followedBy,omitempty"`
	// Told is the last news its task heard, as a hash: new news wakes the
	// task again.
	Told string `json:"told,omitempty"`
	// Answered is the last news its task answered with a receipt, as a hash
	// like told: the operator follows a news until then.
	Answered string `json:"answered,omitempty"`
}

// +kubebuilder:object:root=true
type ChangeRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ChangeRequest `json:"items"`
}

func init() {
	register(&Backup{}, &BackupList{}, &Restore{}, &RestoreList{}, &ChangeRequest{}, &ChangeRequestList{})
}
