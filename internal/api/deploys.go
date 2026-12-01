package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/oci"
)

// Deploys (E-120): one entry for every way an app arrives. The API writes a
// deploy's spec, the operator its status and every change it leads to.

// maxRevisions is how many manifests a deploy takes (E-121).
const maxRevisions = 5

type deployView struct {
	Name      string                 `json:"name"`
	Input     deployInputView        `json:"input"`
	Requester requesterView          `json:"requester"`
	Start     *cellv1.DeployStart    `json:"start,omitempty"`
	Cancelled bool                   `json:"cancelled"`
	Revision  int32                  `json:"revision"`
	Stage     string                 `json:"stage"`
	Summary   string                 `json:"summary"`
	Question  string                 `json:"question,omitempty"`
	Proposed  string                 `json:"proposedName,omitempty"`
	Detected  *cellv1.DeployDetected `json:"detected,omitempty"`
	Commit    string                 `json:"commit,omitempty"`
	Source    string                 `json:"source,omitempty"`
	Job       string                 `json:"job,omitempty"`
	Image     string                 `json:"image,omitempty"`
	Manifest  json.RawMessage        `json:"manifest"`
	Task      string                 `json:"task,omitempty"`
	Change    string                 `json:"change,omitempty"`
	App       string                 `json:"app,omitempty"`
	URL       string                 `json:"url,omitempty"`
	History   []cellv1.DeployEvent   `json:"history"`
	CreatedAt time.Time              `json:"createdAt"`
}

type deployInputView struct {
	Kind    string `json:"kind"`
	URL     string `json:"url,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Path    string `json:"path,omitempty"`
	Text    string `json:"text,omitempty"`
	Catalog string `json:"catalog,omitempty"`
	App     string `json:"app,omitempty"`
	File    string `json:"file,omitempty"`
}

func viewDeploy(d *cellv1.Deploy) deployView {
	in := d.Spec.Input
	v := deployView{
		Name: d.Name, Requester: requesterView{Kind: d.Spec.Requester.Kind, Name: d.Spec.Requester.Name},
		Input: deployInputView{Kind: in.Kind, URL: in.URL, Ref: in.Ref, Path: in.Path, Text: in.Text, Catalog: in.Catalog, App: in.App, File: in.File},
		Start: d.Spec.Start, Cancelled: d.Spec.Cancelled, Revision: d.Spec.Revision,
		Stage: d.Status.Stage, Summary: d.Status.Summary, Question: d.Status.Question, Proposed: d.Status.Name,
		Detected: d.Status.Detected, Image: d.Status.Image, Manifest: json.RawMessage("null"),
		Task: d.Status.Task, Job: d.Status.Job, Change: d.Status.Change, App: d.Status.App, URL: d.Status.URL,
		History: d.Status.History, CreatedAt: d.CreationTimestamp.Time,
	}
	if v.Stage == "" {
		v.Stage = cellv1.DeployQueued
	}
	if v.History == nil {
		v.History = []cellv1.DeployEvent{}
	}
	if d.Status.Source != nil {
		v.Commit, v.Source = d.Status.Source.Commit, d.Status.Source.Artifact
	}
	if d.Status.Manifest != nil {
		v.Manifest = d.Status.Manifest.Raw
	}
	return v
}

type deployRequest struct {
	Kind    string `json:"kind"`
	URL     string `json:"url"`
	Ref     string `json:"ref"`
	Path    string `json:"path"`
	Text    string `json:"text"`
	Catalog string `json:"catalog"`
	App     string `json:"app"`
}

// createDeploy records what a person dropped in the box. Nothing runs yet:
// the operator reads it (resolves an image, fetches a repository, reads a
// file) and says what it found; building or installing waits for a start.
func (s *Server) createDeploy(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req deployRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	in := cellv1.DeployInput{Kind: req.Kind}
	switch req.Kind {
	case "git":
		u, err := url.Parse(strings.TrimSpace(req.URL))
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errorf(http.StatusBadRequest, "url: an https link to a Git repository, without user, query or fragment")
		}
		in.URL = u.String()
		if in.Ref = strings.TrimSpace(req.Ref); in.Ref != "" && (!gitRef.MatchString(in.Ref) || strings.HasPrefix(in.Ref, "-")) {
			return errorf(http.StatusBadRequest, "ref: a branch, tag or commit")
		}
		if in.Path, err = folder(req.Path); err != nil {
			return err
		}
	case "image":
		ref := strings.TrimSpace(req.URL)
		if ref == "" || strings.ContainsAny(ref, " \t\n") || strings.Contains(ref, "://") {
			return errorf(http.StatusBadRequest, "url: an image reference such as ghcr.io/owner/app:1.2")
		}
		in.URL = ref
	case "compose", "manifest":
		if strings.TrimSpace(req.Text) == "" {
			return errorf(http.StatusBadRequest, "text: the %s file", req.Kind)
		}
		if _, err := oneYAMLDocument(req.Text); err != nil && req.Kind == "manifest" {
			return errorf(http.StatusBadRequest, "text: %v", err)
		}
		in.Text = req.Text
	case "catalog":
		entry, err := s.catalogEntry(req.Catalog)
		if err != nil {
			return err
		}
		// The operator has no catalog: the deploy carries the entry.
		raw, err := yaml.Marshal(map[string]any{"apiVersion": cellv1.GroupVersion.String(), "kind": "App",
			"metadata": map[string]string{"name": entry.Name}, "spec": entry.Spec})
		if err != nil {
			return err
		}
		in.Catalog, in.Text = entry.Name, string(raw)
	case "app":
		a, err := s.app(r.Context(), req.App)
		if err != nil {
			return err
		}
		if a.Spec.Owner == "" {
			return errorf(http.StatusBadRequest, "app %s is a company app already", a.Name)
		}
		in.App = a.Name
	case "upload":
		return errorf(http.StatusBadRequest, "upload: send the archive to POST /v0/deploys/upload")
	default:
		return errorf(http.StatusBadRequest, "kind: git, image, compose, manifest, catalog or app")
	}
	return s.newDeploy(w, r, c, metav1.ObjectMeta{GenerateName: "deploy-"}, in)
}

var (
	gitRef     = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	folderName = regexp.MustCompile(`^[A-Za-z0-9._/-]*$`)
)

// folder checks the folder of an app inside a repository or an upload.
func folder(p string) (string, error) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if !folderName.MatchString(p) || slices.Contains(strings.Split(p, "/"), "..") {
		return "", errorf(http.StatusBadRequest, "path: a folder inside the repository, such as apps/web")
	}
	return p, nil
}

func (s *Server) newDeploy(w http.ResponseWriter, r *http.Request, c *Caller, meta metav1.ObjectMeta, in cellv1.DeployInput) error {
	d := &cellv1.Deploy{ObjectMeta: meta, Spec: cellv1.DeploySpec{Input: in, Requester: cellv1.Requester{Kind: "Human", Name: c.Username}}}
	if err := s.Kube.Create(r.Context(), d); err != nil {
		if apierrors.IsInvalid(err) {
			return errorf(http.StatusBadRequest, "%v", err)
		}
		return err
	}
	affects(r.Context(), "deploy/"+d.Name)
	actionDetail(r.Context(), in.Kind)
	writeJSON(w, http.StatusCreated, viewDeploy(d))
	return nil
}

// maxUpload is the largest archive of an app's files the API takes.
const maxUpload = 100 << 20

// uploadDeploy takes an app's files as a .tar.gz or .zip body
// (?file=<name>&path=<folder>) into the cell's registry and records a
// deploy of them; the operator unpacks and reads them as a repository.
func (s *Server) uploadDeploy(w http.ResponseWriter, r *http.Request, c *Caller) error {
	if s.Registry == nil {
		return errorf(http.StatusServiceUnavailable, "this cell has no builder")
	}
	q := r.URL.Query()
	in := cellv1.DeployInput{Kind: "upload"}
	var err error
	if in.Path, err = folder(q.Get("path")); err != nil {
		return err
	}
	if f := strings.TrimSpace(q.Get("file")); f != "" {
		if in.File = path.Base(f); len(in.File) > 200 {
			return errorf(http.StatusBadRequest, "file: a name of at most 200 characters")
		}
	}
	body := bufio.NewReader(http.MaxBytesReader(w, r.Body, maxUpload))
	magic, _ := body.Peek(4)
	media := ""
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		media = oci.MediaTarGz
	case bytes.HasPrefix(magic, []byte("PK\x03\x04")):
		media = oci.MediaZip
	default:
		return errorf(http.StatusBadRequest, "body: a .tar.gz or .zip archive of the app's files")
	}
	// The name first: the upload is stored under it, and only this
	// deploy's fetch takes it (E-122).
	name := "deploy-" + randomToken(5)
	// ponytail: an upload whose deploy is never created stays in the
	// registry; collect sources without a deploy once that weighs.
	if in.Source, err = s.Registry.PushSource(r.Context(), "sources/"+name, name+"-upload", oci.UploadType, media, body, maxUpload); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) || errors.Is(err, oci.ErrPermanent) {
			return errorf(http.StatusRequestEntityTooLarge, "body: at most %d MiB", maxUpload>>20)
		}
		return errorf(http.StatusBadGateway, "the cell's registry does not take the upload: %v", err)
	}
	return s.newDeploy(w, r, c, metav1.ObjectMeta{Name: name}, in)
}

func (s *Server) deploy(ctx context.Context, name string) (*cellv1.Deploy, error) {
	var d cellv1.Deploy
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &d); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errorf(http.StatusNotFound, "no deploy %q", name)
		}
		return nil, err
	}
	return &d, nil
}

func (s *Server) listDeploys(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var list cellv1.DeployList
	if err := s.Kube.List(r.Context(), &list); err != nil {
		return err
	}
	out := make([]deployView, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, viewDeploy(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getDeploy(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	d, err := s.deploy(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewDeploy(d))
	return nil
}

type startRequest struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
	Port int32  `json:"port"`
}

// startDeploy is the person's go: the name, and "Just me" (personal, E-123)
// or "The company". For a personal deploy it is the decision on every change
// the deploy leads to (E-124): the operator records them decided by policy.
func (s *Server) startDeploy(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req startRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Mode != "personal" && req.Mode != "company" {
		return errorf(http.StatusBadRequest, "mode: personal (just me) or company")
	}
	if !appName.MatchString(req.Name) || strings.HasPrefix(req.Name, "cell-") {
		return errorf(http.StatusBadRequest, "name %q: lowercase letters, digits and dashes, at most 40, starting with a letter, not with cell- (the platform's)", req.Name)
	}
	if req.Port < 0 || req.Port > 65535 {
		return errorf(http.StatusBadRequest, "port: 1 to 65535")
	}
	if err := s.mayStartPersonal(c, req.Mode); err != nil {
		return err
	}
	var d *cellv1.Deploy
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if d, err = s.deploy(r.Context(), r.PathValue("name")); err != nil {
			return err
		}
		switch {
		case d.Spec.Start != nil:
			return errorf(http.StatusConflict, "deploy %s was started by %s", d.Name, d.Spec.Start.By)
		case d.Spec.Cancelled:
			return errorf(http.StatusConflict, "deploy %s was cancelled", d.Name)
		case d.Status.Stage == cellv1.DeployFailed:
			return errorf(http.StatusConflict, "deploy %s failed: %s", d.Name, d.Status.Summary)
		case d.Status.Stage != cellv1.DeployUnderstood:
			return errorf(http.StatusConflict, "deploy %s is still being read: start it once it says what it found", d.Name)
		}
		if d.Spec.Input.Kind == "app" && req.Mode != "company" {
			return errorf(http.StatusBadRequest, "sharing app %s makes a company app: mode company", d.Spec.Input.App)
		}
		if d.Status.Detected != nil && d.Status.Detected.Port == 0 && req.Port == 0 && d.Status.Detected.Kind != "compose" {
			return errorf(http.StatusBadRequest, "port: the platform found no port the app listens on; give it")
		}
		if _, err := s.app(r.Context(), req.Name); err == nil {
			return errorf(http.StatusConflict, "app %q is already installed", req.Name)
		}
		// ponytail: two starts at once may both pass; the second install's
		// change then fails on the first one's app.
		other, err := s.deployHolding(r.Context(), req.Name, d.Name)
		if err != nil {
			return err
		}
		if other != "" {
			return errorf(http.StatusConflict, "deploy %s installs app %q already", other, req.Name)
		}
		if err := s.subdomainFree(r.Context(), req.Name, req.Name); err != nil {
			return err
		}
		d.Spec.Start = &cellv1.DeployStart{By: c.Username, At: metav1.NewTime(s.now()), Name: req.Name, Mode: req.Mode, Port: req.Port}
		if req.Mode == "personal" {
			d.Spec.Start.Owner = c.Username
		}
		return s.Kube.Update(r.Context(), d)
	})
	if err != nil {
		if apierrors.IsInvalid(err) {
			return errorf(http.StatusBadRequest, "%v", err)
		}
		return err
	}
	affects(r.Context(), "app/"+req.Name)
	actionDetail(r.Context(), req.Mode)
	writeJSON(w, http.StatusAccepted, viewDeploy(d))
	return nil
}

// deployHolding is a deploy other than self that is installing app name.
// One that is ready no longer holds it: the app does, while it exists.
func (s *Server) deployHolding(ctx context.Context, name, self string) (string, error) {
	var list cellv1.DeployList
	if err := s.Kube.List(ctx, &list); err != nil {
		return "", err
	}
	for _, d := range list.Items {
		st := d.Status.Stage
		if d.Name != self && d.Spec.Start != nil && d.Spec.Start.Name == name && !d.Spec.Cancelled &&
			st != cellv1.DeployReady && st != cellv1.DeployFailed && st != cellv1.DeployCancelled {
			return d.Name, nil
		}
	}
	return "", nil
}

// mayStartPersonal is gate 1 of E-125: personal apps are for admins until
// the cell opens them to everyone.
func (s *Server) mayStartPersonal(c *Caller, mode string) error {
	if c.Role == RoleAdmin {
		return nil
	}
	if mode == "company" {
		return errorf(http.StatusForbidden, "a company app needs an admin")
	}
	return errorf(http.StatusForbidden, "personal apps are for admins in this cell: ask an admin")
}

// cancelDeploy stops a deploy: the operator takes back its changes that did
// not start and stops its packer, then marks it cancelled. Cancelling it
// again answers the same.
func (s *Server) cancelDeploy(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var d *cellv1.Deploy
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if d, err = s.deploy(r.Context(), r.PathValue("name")); err != nil {
			return err
		}
		if d.Spec.Cancelled {
			return nil
		}
		switch d.Status.Stage {
		case cellv1.DeployReady, cellv1.DeployFailed:
			return errorf(http.StatusConflict, "deploy %s ended: %s", d.Name, d.Status.Stage)
		}
		d.Spec.Cancelled, d.Spec.CancelledBy = true, c.Username
		return s.Kube.Update(r.Context(), d)
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, viewDeploy(d))
	return nil
}

type deployManifestRequest struct {
	// Manifest is the App spec as JSON; ManifestYAML an App file.
	Manifest     json.RawMessage `json:"manifest"`
	ManifestYAML string          `json:"manifestYaml"`
	Reason       string          `json:"reason"`
}

// setDeployManifest takes the packer's manifest for a deploy (E-121): the
// cluster checks it as the app it becomes, owner included, and the operator
// records the change. Each one is a revision; a deploy takes five.
func (s *Server) setDeployManifest(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req deployManifestRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	raw := []byte(req.Manifest)
	if req.ManifestYAML != "" {
		if len(raw) > 0 {
			return errorf(http.StatusBadRequest, "give manifest or manifestYaml, not both")
		}
		js, err := oneYAMLDocument(req.ManifestYAML)
		if err != nil {
			return errorf(http.StatusBadRequest, "manifest: %v", err)
		}
		var doc struct {
			Spec json.RawMessage `json:"spec"`
		}
		if json.Unmarshal(js, &doc) == nil && len(doc.Spec) > 0 {
			js = doc.Spec
		}
		raw = js
	}
	var spec cellv1.AppSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return errorf(http.StatusBadRequest, "manifest: an App spec: %v", err)
	}
	var d *cellv1.Deploy
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if d, err = s.deploy(r.Context(), r.PathValue("name")); err != nil {
			return err
		}
		switch {
		case d.Spec.Start == nil:
			return errorf(http.StatusConflict, "deploy %s is not started", d.Name)
		case d.Spec.Cancelled:
			return errorf(http.StatusConflict, "deploy %s was cancelled", d.Name)
		case d.Status.Stage == cellv1.DeployReady || d.Status.Stage == cellv1.DeployFailed || d.Status.Stage == cellv1.DeployCancelled:
			return errorf(http.StatusConflict, "deploy %s ended: %s", d.Name, d.Status.Stage)
		case d.Spec.Revision >= maxRevisions:
			return errorf(http.StatusConflict, "deploy %s took %d manifests: no more, answer with what they showed", d.Name, maxRevisions)
		case d.Spec.Revision > d.Status.Revision:
			return errorf(http.StatusConflict, "deploy %s has not recorded manifest %d yet: wait for its change", d.Name, d.Spec.Revision)
		}
		d.Spec.Start.Settle(&spec)
		if err := s.Kube.Create(r.Context(), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: d.Spec.Start.Name}, Spec: spec}, client.DryRunAll); err != nil {
			switch {
			case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
				return errorf(http.StatusBadRequest, "manifest: %v", err)
			case !apierrors.IsAlreadyExists(err):
				return err
			}
		}
		js, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		by := cellv1.Requester{Kind: "Human", Name: c.Username}
		if c.Role == RoleAgent {
			by = cellv1.Requester{Kind: "Agent", Name: agentOf(r.Context()).Name}
		}
		d.Spec.Manifest, d.Spec.Revision, d.Spec.ManifestBy = &apiextensionsv1.JSON{Raw: js}, d.Spec.Revision+1, &by
		return s.Kube.Update(r.Context(), d)
	})
	if err != nil {
		return err
	}
	affects(r.Context(), "app/"+d.Spec.Start.Name)
	actionDetail(r.Context(), "manifest")
	writeJSON(w, http.StatusAccepted, viewDeploy(d))
	return nil
}

// deployOfTask refuses an agent a deploy its task is not about: the
// operator names the packer's task in the deploy's status.
func (s *Server) deployOfTask(ctx context.Context, name string) error {
	task := taskOf(ctx)
	d, err := s.deploy(ctx, name)
	if err != nil {
		return err
	}
	if d.Status.Task == "" || d.Status.Task != task.Name {
		return errorf(http.StatusForbidden, "task %s is not about deploy %s", task.Name, name)
	}
	return nil
}
