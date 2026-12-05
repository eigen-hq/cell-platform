package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Deploy is one way an app arrives, from what a person dropped in the box to
// a running app (E-186): the API writes its spec, the operator its status.
// It never writes an App: every install and update is a ChangeRequest.
// Its singular is appdeploy: as deploy, kubectl would read deploy/<name>
// as this resource, not as a Deployment.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,singular=appdeploy
// +kubebuilder:printcolumn:name="Input",type=string,JSONPath=`.spec.input.kind`
// +kubebuilder:printcolumn:name="Stage",type=string,JSONPath=`.status.stage`
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.status.app`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Deploy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DeploySpec   `json:"spec"`
	Status DeployStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.input == oldSelf.input && self.requester == oldSelf.requester",message="input and requester are immutable; start a new deploy"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.start) || (has(self.start) && self.start == oldSelf.start)",message="a deploy starts once"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.cancelled) || !oldSelf.cancelled || (has(self.cancelled) && self.cancelled)",message="a cancelled deploy stays cancelled"
// +kubebuilder:validation:XValidation:rule="!has(self.start) || self.start.mode != 'personal' || self.start.owner == self.start.by",message="a personal deploy belongs to the person who starts it"
type DeploySpec struct {
	Input DeployInput `json:"input"`
	// Requester is the person who dropped it in the box.
	Requester Requester `json:"requester"`
	// Start is set once, by the API, when a person with the right starts
	// it; for a personal deploy it is the decision (E-190).
	Start *DeployStart `json:"start,omitempty"`
	// Manifest is the App spec the packer (or a person) wrote for it,
	// checked by the API; it replaces what the rules found. Each new one
	// raises Revision.
	Manifest *apiextensionsv1.JSON `json:"manifest,omitempty"`
	// ManifestBy wrote Manifest: the packer's agent or a person.
	ManifestBy *Requester `json:"manifestBy,omitempty"`
	// +kubebuilder:validation:Maximum=5
	Revision  int32 `json:"revision,omitempty"`
	Cancelled bool  `json:"cancelled,omitempty"`
	// CancelledBy is the person who cancelled it; the operator stops the
	// packer's task in their name.
	CancelledBy string `json:"cancelledBy,omitempty"`
}

// MaxDeployRevisions is how many manifests a deploy takes (E-187). The
// spec.revision Maximum marker must match it: markers cannot name a
// constant.
const MaxDeployRevisions = 5

// DeployInput is what the person gave: a link, a file or a name.
// +kubebuilder:validation:XValidation:rule="self.kind in ['git', 'image'] ? has(self.url) : true",message="git and image need a url"
// +kubebuilder:validation:XValidation:rule="self.kind in ['compose', 'manifest'] ? has(self.text) : true",message="compose and manifest need the text"
// +kubebuilder:validation:XValidation:rule="self.kind != 'catalog' || has(self.catalog)",message="catalog needs the entry"
// +kubebuilder:validation:XValidation:rule="self.kind != 'app' || has(self.app)",message="app needs the personal app to share"
// +kubebuilder:validation:XValidation:rule="self.kind != 'upload' || has(self.source)",message="upload needs the uploaded source"
type DeployInput struct {
	// +kubebuilder:validation:Enum=git;image;compose;manifest;catalog;upload;app
	Kind string `json:"kind"`
	// URL is a Git repository (https) or an image reference.
	// +kubebuilder:validation:MaxLength=500
	URL string `json:"url,omitempty"`
	// Ref is a Git branch, tag or commit; empty: the default branch.
	// +kubebuilder:validation:MaxLength=200
	Ref string `json:"ref,omitempty"`
	// Path is the folder of the app inside the repository.
	// +kubebuilder:validation:MaxLength=200
	Path string `json:"path,omitempty"`
	// Text is a Compose file or a manifest.
	// +kubebuilder:validation:MaxLength=65536
	Text string `json:"text,omitempty"`
	// +kubebuilder:validation:MaxLength=63
	Catalog string `json:"catalog,omitempty"`
	// App is the personal app to share with the company (E-193).
	// +kubebuilder:validation:MaxLength=40
	App string `json:"app,omitempty"`
	// AppUID is App's uid when it was shared: an app that took its name
	// since is not shared by a run again.
	// +kubebuilder:validation:MaxLength=36
	AppUID string `json:"appUID,omitempty"`
	// Source is the uploaded source artifact (sources/<deploy>@digest).
	// +kubebuilder:validation:MaxLength=100
	Source string `json:"source,omitempty"`
	// From is the deploy whose upload this one reads again: a start
	// adjusted after the person looked at what it prepared (E-355).
	// +kubebuilder:validation:MaxLength=63
	// +optional
	From string `json:"from,omitempty"`
	// File is the name of the uploaded archive.
	// +kubebuilder:validation:MaxLength=200
	File string `json:"file,omitempty"`
}

// DeployStart is what the person decided when starting it.
type DeployStart struct {
	By string `json:"by"`
	// ByID is the account id of the person who started it: the task it
	// opens works for that account (E-234).
	// +optional
	ByID string      `json:"byID,omitempty"`
	At   metav1.Time `json:"at"`
	// Name is the app's name, which is also its subdomain.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=personal;company
	Mode string `json:"mode"`
	// Owner of a personal app; the person who started it.
	Owner string `json:"owner,omitempty"`
	// Port overrides the port the rules found.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`
	// Follows is the deploy this one runs again (E-195): it updates the
	// app that deploy made, or installs it again when it is gone.
	// +kubebuilder:validation:MaxLength=63
	Follows string `json:"follows,omitempty"`
	// AppUID is the app a deploy run again updates, as the API found it at
	// the start; empty: the app was gone, and the deploy installs it.
	// +kubebuilder:validation:MaxLength=36
	AppUID string `json:"appUID,omitempty"`
	// Setup is what the person chose for the app (E-255).
	// +optional
	Setup *DeploySetup `json:"setup,omitempty"`
}

// Deciders by rule (E-190, E-192, E-205): a change recorded already
// decided by one of them names it as Approval.By. Only the API and the
// operator may record one (policy cell-change-approval), and the operator
// checks the change again before it runs.
const (
	// PolicyPersonal decides a person's own change to their personal app.
	PolicyPersonal = "policy:personal"
	// PolicyExpiry removes a personal app nobody used for 14 days.
	PolicyExpiry = "policy:expiry"
	// PolicyAutonomy decides an agent's change the operator can undo
	// (ChangeRequestSpec.AppliesItself).
	PolicyAutonomy = "policy:autonomy"
	// PolicyExclusive rejects the other options of an answer when a person
	// approves one (E-247): the task hears of the approved one alone.
	PolicyExclusive = "policy:exclusive"
)

// Stages of a deploy.
const (
	DeployQueued             = "Queued"
	DeployReading            = "Reading"
	DeployUnderstood         = "Understood"
	DeployWaitingForYou      = "WaitingForYou"
	DeployBuild              = "Build"
	DeployStartStage         = "Start"
	DeployCheck              = "Check"
	DeployReady              = "Ready"
	DeployWaitingForApproval = "WaitingForApproval"
	DeployFailed             = "Failed"
	DeployCancelled          = "Cancelled"
)

type DeployStatus struct {
	// +kubebuilder:validation:Enum=Queued;Reading;Understood;WaitingForYou;Build;Start;Check;Ready;WaitingForApproval;Failed;Cancelled
	Stage string `json:"stage,omitempty"`
	// Summary says in one sentence what was found or what happens.
	Summary string `json:"summary,omitempty"`
	// Question is what only the person can answer.
	Question string `json:"question,omitempty"`
	// Credentials are what the manifest asks the person to enter (E-199),
	// each with whether it is set; never a value.
	Credentials []DeployCredential `json:"credentials,omitempty"`
	// Name is the app name the platform proposes.
	Name     string          `json:"name,omitempty"`
	Source   *DeploySource   `json:"source,omitempty"`
	Detected *DeployDetected `json:"detected,omitempty"`
	// Manifest is the App spec that will be installed, image pinned.
	Manifest *apiextensionsv1.JSON `json:"manifest,omitempty"`
	// Image is the built or resolved image, repository:tag@digest.
	Image string `json:"image,omitempty"`
	// Task is the packer's task, when the rules could not finish it.
	Task string `json:"task,omitempty"`
	// Change is the latest change the deploy recorded.
	Change string `json:"change,omitempty"`
	// Revision is the manifest revision Change installs.
	Revision int32 `json:"revision,omitempty"`
	// From names what holds the manifest a deploy run again compares with
	// while no change of its own is in place, taken once from the deploy it
	// follows; one that ends with nothing to change names itself (E-195).
	From *DeployBase `json:"from,omitempty"`
	App  string      `json:"app,omitempty"`
	// AppUID is the app the deploy put in place, so a later app of the
	// name does not take it as its source.
	AppUID string `json:"appUID,omitempty"`
	URL    string `json:"url,omitempty"`
	// Job is the fetch or build Job that runs now.
	Job     string        `json:"job,omitempty"`
	History []DeployEvent `json:"history,omitempty"`
}

type DeployCredential struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Set         bool   `json:"set,omitempty"`
}

// DeployBase names what holds the manifest a deploy run again compares
// with, so a deploy holds no copy of it (E-195).
type DeployBase struct {
	// Change is a change, its manifest the one it put in place.
	Change string `json:"change,omitempty"`
	// Deploy is a deploy run again that changed nothing, its status.manifest
	// what its app has.
	Deploy string `json:"deploy,omitempty"`
}

type DeploySource struct {
	Commit string `json:"commit,omitempty"`
	// Artifact is the source in the cell's registry, by digest.
	Artifact string `json:"artifact,omitempty"`
}

type DeployDetected struct {
	// +kubebuilder:validation:Enum=manifest;compose;dockerfile;language;image;catalog;app;unknown
	Kind string `json:"kind"`
	// Path is the file the decision rests on (Dockerfile, compose.yaml).
	Path string `json:"path,omitempty"`
	Port int32  `json:"port,omitempty"`
	// Platforms the image runs on, as os/arch.
	Platforms []string `json:"platforms,omitempty"`
	// Services of a Compose file.
	Services []string `json:"services,omitempty"`
	// Scan is what rules read in the whole source folder (E-316): the
	// packer starts from it, the console shows it.
	Scan *DeployScan `json:"scan,omitempty"`
}

// DeployScan indexes a fetched source (E-316): the files that say how the
// app runs, the services and variables they name, and what the app needs.
// It holds names and classes, and a variable's example only when neither
// its name nor its value is a secret's.
type DeployScan struct {
	Files     []ScanFile     `json:"files,omitempty"`
	Services  []ScanService  `json:"services,omitempty"`
	Variables []ScanVariable `json:"variables,omitempty"`
	// Needs the source points at: postgres, mysql, mariadb, mongodb,
	// redis, s3, mail, oidc.
	Needs []string `json:"needs,omitempty"`
	// Partial: the scan stopped at a limit; listDeployFiles reads on.
	Partial bool `json:"partial,omitempty"`
}

type ScanFile struct {
	// Path in the source.
	Path string `json:"path"`
	// Kind: manifest, compose, dockerfile, env, appjson, blueprint,
	// procfile, chart, config, infra, kubernetes, build, proxy, script,
	// docs or language.
	Kind string `json:"kind"`
}

// ScanService is a service of a Compose file.
type ScanService struct {
	File  string `json:"file"`
	Name  string `json:"name"`
	Image string `json:"image,omitempty"`
	// Build is the folder it builds from, when it builds.
	Build     string   `json:"build,omitempty"`
	Ports     []string `json:"ports,omitempty"`
	Volumes   []string `json:"volumes,omitempty"`
	DependsOn []string `json:"dependsOn,omitempty"`
}

// ScanVariable is an environment variable the source names.
type ScanVariable struct {
	Name string `json:"name"`
	// Class is the rules' guess: secret (generate it), credential (a
	// person enters it), database, cache, bucket, mail, login, url, port
	// or setting.
	Class   string `json:"class"`
	Example string `json:"example,omitempty"`
	// Required: a Compose file demands it (${X:?}) or app.json does.
	Required bool `json:"required,omitempty"`
	// From are the files that name it, at most three.
	From []string `json:"from,omitempty"`
}

type DeployEvent struct {
	Stage string      `json:"stage"`
	At    metav1.Time `json:"at"`
	Note  string      `json:"note,omitempty"`
}

// +kubebuilder:object:root=true
type DeployList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Deploy `json:"items"`
}

// Settle makes spec the app the deploy installs: its name and owner,
// whatever the manifest says. A personal app stays behind the cell login,
// open to its owner only (E-190).
func (s *DeployStart) Settle(spec *AppSpec) {
	spec.Owner, spec.Access.Subdomain = s.Owner, s.Name
	if s.Owner != "" {
		// Only its owner reaches it, through the cell login: no ports, no
		// other names, no models of its own (E-189).
		spec.Access.Groups, spec.Access.Ports, spec.Access.Hosts, spec.Access.Domain, spec.Needs.Models = nil, nil, nil, "", ""
		spec.Access.Auth.Mode = "proxy"
	}
}

func init() {
	register(&Deploy{}, &DeployList{})
}
