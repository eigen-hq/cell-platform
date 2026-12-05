package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// --- test doubles -----------------------------------------------------------

type fakeIdentity struct {
	mu     sync.Mutex
	users  map[string]keycloak.User
	groups map[string][]string
	// structure holds each group's kind and parent.
	structure map[string]keycloak.Group
	mail      *keycloak.Mail
	// factors counts the second factors of each person.
	factors map[string]int
	policy  keycloak.LoginPolicy
	// access holds who passes which app's login, as {username, app}.
	access map[[2]string]bool
	// made counts the accounts made, for their fixed ids.
	made int
	// ssoClients are the outside services that sign in with the cell.
	ssoClients map[string]keycloak.SSOClient
	// inviting and release, if set, hold InviteUser before it reads the
	// person.
	inviting, release chan struct{}
	// changes are what admins changed in the identity itself.
	changes []keycloak.AdminChange
}

func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{users: map[string]keycloak.User{}, groups: map[string][]string{GroupAdmins: {"admin"}}, structure: map[string]keycloak.Group{}, policy: keycloak.LoginPolicy{PasswordMinLength: 12}}
}

func (f *fakeIdentity) ListUsers(context.Context) ([]keycloak.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []keycloak.User
	for _, u := range f.users {
		out = append(out, u)
	}
	return out, nil
}

func (f *fakeIdentity) CreateUser(_ context.Context, u keycloak.User, _ string) (keycloak.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[u.Username]; ok {
		return u, &keycloak.Error{Status: http.StatusConflict, Body: `{"errorMessage":"User exists with same username"}`}
	}
	u.Active = true
	f.made++
	u.UID = fmt.Sprint("uid-", f.made)
	f.users[u.Username] = u
	return u, nil
}

func (f *fakeIdentity) RemoveUser(_ context.Context, username string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if username == "admin" || f.users[username].Superuser { // a superuser in the fake
		return fmt.Errorf("removing %q: %w", username, keycloak.ErrSuperuser)
	}
	if username == "cell-agent-ops" {
		return fmt.Errorf("user %q: %w", username, keycloak.ErrServiceAccount)
	}
	if _, ok := f.users[username]; !ok {
		return fmt.Errorf("user %q: %w", username, keycloak.ErrNotFound)
	}
	delete(f.users, username)
	return nil
}

func (f *fakeIdentity) CreateAppPassword(_ context.Context, username string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if username == "admin" { // a superuser in the fake
		return "", fmt.Errorf("app password for %q: %w", username, keycloak.ErrSuperuser)
	}
	if _, ok := f.users[username]; !ok {
		return "", fmt.Errorf("user %q: %w", username, keycloak.ErrNotFound)
	}
	return "app-password-" + username, nil
}

func (f *fakeIdentity) ListGroups(context.Context) ([]keycloak.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []keycloak.Group
	for name, members := range f.groups {
		out = append(out, keycloak.Group{Name: name, Members: members, Kind: f.structure[name].Kind, Parent: f.structure[name].Parent})
	}
	return out, nil
}

func (f *fakeIdentity) CreateGroup(_ context.Context, g keycloak.Group) (keycloak.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groups[g.Name] = nil
	f.structure[g.Name] = g
	return g, nil
}

// SetGroupStructure checks only that a parent is a department; the
// adapter's tests cover the rest.
func (f *fakeIdentity) SetGroupStructure(_ context.Context, name, kind, parent string) (keycloak.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.groups[name]; !ok {
		return keycloak.Group{}, fmt.Errorf("group %q: %w", name, keycloak.ErrNotFound)
	}
	if parent != "" && f.structure[parent].Kind != keycloak.KindDepartment {
		return keycloak.Group{}, fmt.Errorf("%q: %w", parent, keycloak.ErrStructure)
	}
	f.structure[name] = keycloak.Group{Name: name, Kind: kind, Parent: parent}
	return keycloak.Group{Name: name, Members: slices.Clone(f.groups[name]), Kind: kind, Parent: parent}, nil
}

func (f *fakeIdentity) ChangeGroupMembers(_ context.Context, group string, add, remove []string) (keycloak.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	members, ok := f.groups[group]
	if !ok {
		return keycloak.Group{}, fmt.Errorf("group %q: %w", group, keycloak.ErrNotFound)
	}
	for _, u := range add {
		if !slices.Contains(members, u) {
			members = append(members, u)
		}
	}
	members = slices.DeleteFunc(members, func(u string) bool { return slices.Contains(remove, u) })
	f.groups[group] = members
	return keycloak.Group{Name: group, Members: slices.Clone(members)}, nil
}

func (f *fakeIdentity) GetMail(context.Context) (*keycloak.Mail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mail, nil
}

// setMail is what the operator does with Secret cell-mail.
func (f *fakeIdentity) setMail(m keycloak.Mail) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mail = &m
}

func (f *fakeIdentity) InviteUser(_ context.Context, username string, valid time.Duration) (keycloak.Invite, error) {
	if f.inviting != nil {
		f.inviting <- struct{}{}
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[username]
	if !ok {
		return keycloak.Invite{}, fmt.Errorf("user %q: %w", username, keycloak.ErrNotFound)
	}
	if !u.Active {
		return keycloak.Invite{}, fmt.Errorf("user %q: %w", username, keycloak.ErrLocked)
	}
	inv := keycloak.Invite{Expires: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(valid)}
	if f.mail != nil && u.Email != "" {
		inv.Mailed = true
	} else {
		inv.Link = "https://auth.example.test/if/flow/cell-invite/?flow_token=x"
	}
	return inv, nil
}

const manifest = `apiVersion: cell.internal/v1alpha1
kind: App
metadata:
  name: notes
spec:
  title: Notes
  version: "1.0"
  source:
    image:
      repository: example/notes
  access:
    subdomain: notes
    port: 80
    auth:
      mode: oidc
`

func installed(name, mode string) *cellv1.App {
	return &cellv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cellv1.AppSpec{Title: "Notes", Version: "1.0",
			Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/notes"}},
			Access: cellv1.Access{Subdomain: name, Port: 80, Auth: cellv1.Auth{Mode: mode}}},
		Status: cellv1.AppStatus{Phase: cellv1.PhaseReady, Version: "1.0", URL: "https://" + name + ".cell.localhost",
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Healthy", Message: "ok", LastTransitionTime: metav1.Now()}}},
	}
}

// harness is a Server over a fake cluster, checked against the contract.
type harness struct {
	t      *testing.T
	kube   client.WithWatch
	srv    *httptest.Server
	router routers.Router
	server *Server
	// agentTask is the task the agent's calls name ("" for none).
	agentTask string
	// call is the key an agent sends with its calls (E-184), attempt the
	// claim it runs under.
	call, attempt string
}

// agentWork is the running task the harness's agent works in.
const agentWork = "agent-work"

// opsAccount is the account of the harness's agent, Agent ops (E-97).
const opsAccount = "cell-agent-ops.ops-1"

func newHarness(t *testing.T, objs ...client.Object) *harness {
	t.Helper()
	return newHarnessWith(t, interceptor.Funcs{}, objs...)
}

// newHarnessWith lets the fake cluster misbehave (funcs).
func withUID(o client.Object) {
	if o.GetUID() == "" {
		o.SetUID(types.UID("uid-" + o.GetName()))
	}
}

func newHarnessWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = cellv1.AddToScheme(scheme)
	var pods []runtime.Object
	for _, o := range objs {
		if p, ok := o.(*corev1.Pod); ok {
			pods = append(pods, p)
		}
	}
	work := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: agentWork, Annotations: map[string]string{assistantAnnotation: "false"}},
		Spec:   cellv1.TaskSpec{Kind: "diagnose", App: "notes", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}}
	// The harness's agent takes every task and calls every tool.
	ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"diagnose", "package", "ask"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	// The fake gives no UIDs; a task's steps and transcript are keyed by its UID.
	for _, o := range append(objs, work) {
		withUID(o)
	}
	create := funcs.Create
	funcs.Create = func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
		withUID(o)
		if create != nil {
			return create(ctx, c, o, opts...)
		}
		return c.Create(ctx, o, opts...)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, work, ops, mailboxOwners())...).WithInterceptorFuncs(funcs).
		WithStatusSubresource(&cellv1.Task{}).Build()
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The admin the harness's agent works for (agentWork).
	ident := newFakeIdentity()
	ident.users["admin-user"] = keycloak.User{UID: "uid-admin-user", Username: "admin-user", Active: true, Groups: []string{GroupAdmins}}
	s := &Server{
		Kube:        kube,
		Transcripts: &store.Memory{},
		Pods:        k8sfake.NewSimpleClientset(pods...).CoreV1(),
		Identity:    ident,
		Authenticate: func(_ context.Context, token string) (*Caller, error) {
			switch token {
			case "admin", "viewer", "none":
				return &Caller{Username: token + "-user", ID: "uid-" + token + "-user", Role: token, Groups: []string{}}, nil
			case "agent":
				return &Caller{Username: opsAccount, Role: RoleAgent, Groups: []string{GroupAgents}}, nil
			case "auditor":
				return &Caller{Username: "auditor-user", Role: RoleAuditor, Groups: []string{GroupAuditors}}, nil
			case "assistant":
				return &Caller{Username: "admin-user", ID: "uid-admin-user", Role: RoleAdmin, Groups: []string{GroupAdmins}, Via: ViaAssistant}, nil
			}
			// manager:<group>,...: a manager directly in these groups;
			// agent-<name>: the account of Agent <name> with UID <name>-1;
			// account:<username>: any account in the agents' group.
			if groups, ok := strings.CutPrefix(token, "manager:"); ok {
				return &Caller{Username: "manager-user", Role: RoleManager, Groups: append([]string{GroupManagers}, strings.Split(groups, ",")...)}, nil
			}
			if name, ok := strings.CutPrefix(token, "agent-"); ok {
				return &Caller{Username: "cell-agent-" + name + "." + name + "-1", Role: RoleAgent, Groups: []string{GroupAgents}}, nil
			}
			if username, ok := strings.CutPrefix(token, "account:"); ok {
				return &Caller{Username: username, Role: RoleAgent, Groups: []string{GroupAgents}}, nil
			}
			return nil, errors.New("bad token")
		},
		Catalog: fstest.MapFS{"notes/manifest.yaml": {Data: []byte(manifest)}},
		OpenAPI: spec,
		Now:     func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) },
	}
	_, s.Metrics = newFakeStore(t, nil) // an empty store, not the cell's address
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi.yaml is not valid: %v", err)
	}
	doc.Servers = openapi3.Servers{{URL: "/"}}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, kube: kube, srv: httptest.NewServer(s.Handler()), router: router, server: s, agentTask: agentWork, attempt: "0"}
	t.Cleanup(h.srv.Close)
	return h
}

// approve approves change name for the app as it is now, as one who
// just looked at it does.
func (h *harness) approve(name, token string) (int, any) {
	h.t.Helper()
	var cr cellv1.ChangeRequest
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &cr); err != nil {
		h.t.Fatal(err)
	}
	rev := ""
	var a cellv1.App
	if h.kube.Get(context.Background(), client.ObjectKey{Name: cr.Spec.App}, &a) == nil {
		rev = revisionOf(&a)
	}
	return h.do("POST", "/v0/changes/"+name+"/approve", token, map[string]any{"revision": rev})
}

// do sends a request and checks request and response against the OpenAPI
// document. It returns the status and the decoded body.
func (h *harness) do(method, path, token string, body any) (int, any) {
	h.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if strings.HasPrefix(token, "agent") && h.attempt != "" {
		req.Header.Set(AttemptHeader, h.attempt)
	}
	if strings.HasPrefix(token, "agent") && h.agentTask != "" {
		req.Header.Set(TaskHeader, h.agentTask)
		if h.call != "" {
			req.Header.Set(CallHeader, h.call)
		}
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	h.server.warning.Wait() // a budget warning runs beside the answer
	data, _ := io.ReadAll(resp.Body)
	h.validate(req, raw, resp, data)
	var out any
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(data, &out); err != nil {
			h.t.Fatalf("%s %s: invalid JSON %q", method, path, data)
		}
	} else {
		out = string(data)
	}
	return resp.StatusCode, out
}

func (h *harness) validate(req *http.Request, reqBody []byte, resp *http.Response, respBody []byte) {
	h.t.Helper()
	check := httptest.NewRequest(req.Method, req.URL.RequestURI(), bytes.NewReader(reqBody))
	check.Header = req.Header
	route, params, err := h.router.FindRoute(check)
	if err != nil {
		h.t.Fatalf("%s %s is not in openapi.yaml: %v", req.Method, req.URL.Path, err)
	}
	in := &openapi3filter.RequestValidationInput{Request: check, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}}
	if resp.StatusCode < 400 {
		if err := openapi3filter.ValidateRequest(context.Background(), in); err != nil {
			h.t.Errorf("%s %s: request does not match openapi.yaml: %v", req.Method, req.URL.Path, err)
		}
	}
	json := strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json")
	out := &openapi3filter.ResponseValidationInput{RequestValidationInput: in, Status: resp.StatusCode, Header: resp.Header,
		Options: &openapi3filter.Options{IncludeResponseStatus: true, ExcludeResponseBody: !json}}
	out.SetBodyBytes(respBody)
	if err := openapi3filter.ValidateResponse(context.Background(), out); err != nil {
		h.t.Errorf("%s %s: response %d does not match openapi.yaml: %v\n%s", req.Method, req.URL.Path, resp.StatusCode, err, respBody)
	}
}

func field(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

// nth is entry i of a list in an answer, or nil.
func nth(v any, i int) any {
	if l, _ := v.([]any); i < len(l) {
		return l[i]
	}
	return nil
}

// --- contract ---------------------------------------------------------------

// The OpenAPI file is the contract. Every route is documented, every
// documented operation is served, and every answer in these tests matches
// its schema (see harness.validate).
func TestRoutesMatchOpenAPI(t *testing.T) {
	h := newHarness(t)
	served := map[string]bool{}
	for _, rt := range h.server.routes() {
		served[rt.method+" "+rt.path] = true
	}
	doc, err := openapi3.NewLoader().LoadFromData(h.server.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			documented[method+" "+path] = true
		}
	}
	for op := range served {
		if !documented[op] {
			t.Errorf("%s is served but not in openapi.yaml", op)
		}
	}
	for op := range documented {
		if !served[op] {
			t.Errorf("%s is in openapi.yaml but not served", op)
		}
	}
	if code, body := h.do("GET", "/openapi.yaml", "", nil); code != 200 || !strings.Contains(body.(string), "openapi: 3.0.3") {
		t.Errorf("openapi.yaml: %d", code)
	}
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("GET", "/healthz", "", nil); code != 200 {
		t.Errorf("healthz: %d", code)
	}
	if code, _ := h.do("GET", "/readyz", "", nil); code != 200 {
		t.Errorf("readyz: %d", code)
	}
	if code, _ := h.do("GET", "/v0/apps", "", nil); code != 401 {
		t.Errorf("no token: %d", code)
	}
	if code, _ := h.do("GET", "/v0/apps", "forged", nil); code != 401 {
		t.Errorf("bad token: %d", code)
	}
	if code, body := h.do("GET", "/v0/whoami", "agent", nil); code != 200 || field(body, "role") != "agent" {
		t.Errorf("whoami: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/apps", "viewer", map[string]any{"catalog": "notes"}); code != 403 {
		t.Errorf("viewer installs: %d", code)
	}
	if code, _ := h.do("GET", "/v0/users", "viewer", nil); code != 403 {
		t.Errorf("viewer lists users: %d", code)
	}
	// An account in no role group logs in, learns why it sees nothing.
	if code, body := h.do("GET", "/v0/whoami", "none", nil); code != 200 || field(body, "role") != "none" {
		t.Errorf("whoami without role: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/apps", "none", nil); code != 403 || !strings.Contains(fmt.Sprint(body), "cell-viewers") {
		t.Errorf("no role lists apps: %d %v", code, body)
	}
}

func TestRoleOf(t *testing.T) {
	for groups, want := range map[string]string{"": RoleNone, "staff": RoleNone, "staff cell-viewers": RoleViewer, "cell-viewers cell-agents": RoleViewer, "cell-agents": RoleAgent, "staff cell-admins cell-agents": RoleAdmin,
		"cell-auditors cell-viewers": RoleAuditor, "cell-managers cell-auditors cell-agents": RoleManager, "cell-managers cell-admins": RoleAdmin} {
		if got := RoleOf(strings.Fields(groups)); got != want {
			t.Errorf("%q: %s, want %s", groups, got, want)
		}
	}
}

// --- apps and changes -------------------------------------------------------

// Changes go through the API and wait for an admin's decision in a
// call of its own; the requester cannot set the approval.
func TestInstallWaitsForApproval(t *testing.T) {
	h := newHarness(t)
	code, body := h.do("GET", "/v0/catalog", "viewer", nil)
	if code != 200 || len(body.([]any)) != 1 || field(body.([]any)[0], "auth") != "oidc" {
		t.Fatalf("catalog: %d %v", code, body)
	}
	if code, body = h.do("GET", "/v0/catalog/notes", "viewer", nil); code != 200 || field(body, "manifest", "version") != "1.0" {
		t.Errorf("catalog entry: %d %v", code, body)
	}
	if code, _ = h.do("GET", "/v0/catalog/nope", "viewer", nil); code != 404 {
		t.Errorf("missing catalog entry: %d", code)
	}

	code, body = h.do("POST", "/v0/apps", "agent", map[string]any{"catalog": "notes", "groups": []string{"staff"}})
	if code != 202 {
		t.Fatalf("install: %d %v", code, body)
	}
	name := field(body, "name").(string)
	if field(body, "action") != "install" || field(body, "requester", "kind") != "Agent" || field(body, "requester", "name") != "ops" ||
		field(body, "approval", "required") != true || field(body, "approval", "decision") != nil {
		t.Errorf("recorded change %v", body)
	}
	if g := field(body, "patch", "access", "groups").([]any); len(g) != 1 || g[0] != "staff" {
		t.Errorf("install spec %v", field(body, "patch"))
	}

	// Approval cannot ride along with a proposal.
	if code, _ = h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "approval": map[string]any{"decision": "Approved"}}); code != 400 {
		t.Errorf("proposal with approval: %d", code)
	}
	if code, _ = h.do("POST", "/v0/changes/"+name+"/approve", "agent", nil); code != 403 {
		t.Errorf("agent approves: %d", code)
	}
	code, body = h.approve(name, "admin")
	if code != 200 || field(body, "approval", "decision") != "Approved" || field(body, "approval", "by") != "admin-user" || field(body, "approval", "at") == nil {
		t.Errorf("approve: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/changes/"+name+"/reject", "admin", nil); code != 409 {
		t.Errorf("second decision: %d", code)
	}
	var cr cellv1.ChangeRequest
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &cr); err != nil || cr.Spec.Approval.Decision != "Approved" || cr.Spec.Approval.By != "admin-user" {
		t.Errorf("stored decision %+v %v", cr.Spec.Approval, err)
	}
	if code, body = h.do("GET", "/v0/changes/"+name, "viewer", nil); code != 200 || field(body, "name") != name {
		t.Errorf("get change: %d %v", code, body)
	}
	if code, _ = h.do("GET", "/v0/changes/nope", "viewer", nil); code != 404 {
		t.Errorf("missing change: %d", code)
	}
}

// The operator writes a new change at once (finalizer): an approval that
// races it is retried, not refused.
func TestApprovalRetriesConflicts(t *testing.T) {
	conflicts := 2
	h := newHarnessWith(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if _, ok := obj.(*cellv1.ChangeRequest); ok && conflicts > 0 {
			conflicts--
			return apierrors.NewConflict(schema.GroupResource{Group: "cell.internal", Resource: "changerequests"}, obj.GetName(), errors.New("modified"))
		}
		return c.Update(ctx, obj, opts...)
	}}, installed("notes", "oidc"))
	// A machine account's change waits for a person to approve it.
	id := h.server.Identity.(*fakeIdentity)
	machine := id.users["admin-user"]
	machine.Machine = true
	id.users["admin-user"] = machine
	_, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "2"}})
	if code, body := h.approve(field(body, "name").(string), "admin"); code != 200 || conflicts != 0 {
		t.Errorf("approve during a concurrent write: %d %v", code, body)
	}
}

func TestInstallConflictsAndRejection(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	if code, _ := h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes"}); code != 409 {
		t.Errorf("install over an installed app: %d", code)
	}
	for _, name := range []string{"Notes_2", "cell-api"} {
		if code, _ := h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "name": name}); code != 400 {
			t.Errorf("name %s: %d", name, code)
		}
	}
	// Another name on the same host would take over the app's traffic.
	if code, _ := h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "name": "notes2"}); code != 409 {
		t.Errorf("install on a taken subdomain: %d", code)
	}
	code, body := h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "name": "notes2", "subdomain": "notes2"})
	if code != 202 || field(body, "app") != "notes2" || field(body, "patch", "access", "subdomain") != "notes2" || field(body, "risk") != "low" {
		t.Fatalf("install under another name: %d %v", code, body)
	}
	// Data a removed app left behind goes to whatever is installed under
	// its name: approvers see that.
	if err := h.kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-old"}}); err != nil {
		t.Fatal(err)
	}
	code, body = h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "name": "old", "subdomain": "old"})
	if code != 202 || field(body, "risk") != "high" || !strings.Contains(field(body, "reason").(string), "namespace app-old") {
		t.Errorf("install over retained data: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/changes/"+field(body, "name").(string)+"/reject", "admin", nil)
	if code != 200 || field(body, "approval", "decision") != "Rejected" {
		t.Errorf("reject: %d %v", code, body)
	}
}

// A rejection may say why in a few sentences (E-178). An admin reads the
// reason on the change; viewers, auditors, managers, agents and a person's
// assistant do not: the task that
// proposed the change hears it as the person's reply.
func TestRejectReason(t *testing.T) {
	waiting := func(name string) client.Object {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "restart", Risk: "low", Task: agentWork,
				Requester: cellv1.Requester{Kind: "Agent", Name: "ops"}, Approval: cellv1.Approval{Required: true}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunWaitingForApproval}}
	}
	h := newHarness(t, installed("notes", "oidc"), waiting("said"), waiting("silent"))
	if code, _ := h.do("POST", "/v0/changes/said/reject", "admin", map[string]any{"reason": strings.Repeat("ä", 1001)}); code != 400 {
		t.Errorf("long reason: %d", code)
	}
	if code, body := h.do("POST", "/v0/changes/said/reject", "admin", map[string]any{"reason": strings.Repeat("ä", 1000)}); code != 200 || len([]rune(field(body, "approval", "reason").(string))) != 1000 {
		t.Errorf("reason of 1000 characters: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/changes/silent/reject", "admin", nil); code != 200 || field(body, "approval", "decision") != "Rejected" || field(body, "approval", "reason") != nil {
		t.Errorf("reject without a body: %d %v", code, body)
	}
	for _, token := range []string{"viewer", "auditor", "manager:sales", "agent", "assistant"} {
		if _, body := h.do("GET", "/v0/changes/said", token, nil); field(body, "approval", "decision") != "Rejected" || field(body, "approval", "reason") != nil {
			t.Errorf("%s reads the reason: %v", token, body)
		}
	}
}

func TestAppChanges(t *testing.T) {
	done := metav1.NewTime(time.Date(2026, 11, 18, 3, 0, 0, 0, time.UTC))
	old := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "notes-old", CreationTimestamp: metav1.NewTime(done.Add(-time.Hour))},
		Spec: cellv1.BackupSpec{App: "notes"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: &done}}
	newer := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "notes-new", CreationTimestamp: metav1.NewTime(done.Add(time.Hour))},
		Spec: cellv1.BackupSpec{App: "notes"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: &done}}
	running := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "notes-running", CreationTimestamp: metav1.NewTime(done.Add(2 * time.Hour))},
		Spec: cellv1.BackupSpec{App: "notes"}, Status: cellv1.BackupStatus{Phase: cellv1.RunRunning}}
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), old, newer, running)

	code, body := h.do("GET", "/v0/apps", "viewer", nil)
	if code != 200 || len(body.([]any)) != 2 || field(body.([]any)[0], "url") != "https://notes.cell.localhost" {
		t.Fatalf("apps: %d %v", code, body)
	}
	if code, _ = h.do("GET", "/v0/apps/nope", "viewer", nil); code != 404 {
		t.Errorf("missing app: %d", code)
	}

	// Update: a merge patch, checked against the manifest's fields.
	code, body = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.1"}, "reason": "security fix"})
	if code != 202 || field(body, "action") != "update" || field(body, "patch", "version") != "1.1" || field(body, "risk") != "medium" {
		t.Errorf("update: %d %v", code, body)
	}
	if code, _ = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"versoin": "1.1"}}); code != 400 {
		t.Errorf("patch with a typo: %d", code)
	}
	// The API rates the risk; the requester cannot play it down.
	if code, _ = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.1"}, "risk": "low"}); code != 400 {
		t.Errorf("requester sets the risk: %d", code)
	}
	for _, patch := range []map[string]any{
		{"source": map[string]any{"image": map[string]any{"repository": "evil/notes"}}},
		{"version": "1.2", "health": map[string]any{"timeoutSeconds": 10}},
		{"access": map[string]any{"subdomain": "free"}},
	} {
		if code, body = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": patch}); code != 202 || field(body, "risk") != "high" {
			t.Errorf("patch %v: %d %v", patch, code, body)
		}
	}
	if code, _ = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"access": map[string]any{"subdomain": "plain"}}}); code != 409 {
		t.Errorf("move onto a taken subdomain: %d", code)
	}
	hosts := map[string]any{"access": map[string]any{"hosts": []map[string]any{{"name": "call", "subdomain": "plain"}}}}
	if code, _ = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": hosts}); code != 409 {
		t.Errorf("a host on a taken subdomain: %d", code)
	}

	// Access: a low-risk update; an app without login cannot have groups.
	// It is no agent's tool (E-96): only admins set access.
	if code, body = h.do("PUT", "/v0/apps/notes/access", "agent", map[string]any{"groups": []string{"finance"}}); code != 403 {
		t.Errorf("agent sets access: %d %v", code, body)
	}
	code, body = h.do("PUT", "/v0/apps/notes/access", "admin", map[string]any{"groups": []string{"finance"}})
	if code != 202 || field(body, "risk") != "low" || field(body, "patch", "access", "groups").([]any)[0] != "finance" {
		t.Errorf("set access: %d %v", code, body)
	}
	if code, _ = h.do("PUT", "/v0/apps/plain/access", "admin", map[string]any{"groups": []string{"finance"}}); code != 400 {
		t.Errorf("groups without login: %d", code)
	}
	// A forgotten or null list never opens the app to everyone.
	for _, req := range []any{map[string]any{"reason": "oops"}, map[string]any{"groups": nil}} {
		if code, _ = h.do("PUT", "/v0/apps/notes/access", "admin", req); code != 400 {
			t.Errorf("access %v: %d", req, code)
		}
	}
	if code, body = h.do("GET", "/v0/apps/notes/access", "viewer", nil); code != 200 || len(field(body, "groups").([]any)) != 0 {
		t.Errorf("access before the change ran: %d %v", code, body)
	}

	// Restore: the newest completed backup unless one is named.
	code, body = h.do("POST", "/v0/apps/notes/restore", "agent", map[string]any{})
	if code != 202 || field(body, "restores") != "notes-new" || field(body, "risk") != "high" {
		t.Errorf("restore latest: %d %v", code, body)
	}
	if code, body = h.do("POST", "/v0/apps/notes/restore", "agent", map[string]any{"backup": "notes-old"}); code != 202 || field(body, "restores") != "notes-old" {
		t.Errorf("restore named: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/apps/plain/restore", "admin", map[string]any{}); code != 400 {
		t.Errorf("restore without backups: %d", code)
	}

	// Restart: a low-risk change; an agent only for its task's app.
	for _, token := range []string{"none", "viewer"} {
		if code, _ = h.do("POST", "/v0/apps/notes/restart", token, map[string]any{}); code != 403 {
			t.Errorf("restart as %s: %d", token, code)
		}
	}
	if code, _ = h.do("POST", "/v0/apps/plain/restart", "agent", map[string]any{}); code != 403 {
		t.Errorf("agent restarts another app: %d", code)
	}
	code, body = h.do("POST", "/v0/apps/notes/restart", "agent", map[string]any{"reason": "hangs"})
	if code != 202 || field(body, "action") != "restart" || field(body, "risk") != "low" || field(body, "reason") != "hangs" || field(body, "patch") != nil {
		t.Errorf("restart: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/apps/notes/restart", "agent", map[string]any{"checks": []any{map[string]any{"kind": "noRestarts", "for": 600}}})
	if code != 202 || field(nth(field(body, "checks"), 0), "kind") != "noRestarts" || field(nth(field(body, "checks"), 0), "for") != float64(600) || field(nth(field(body, "checks"), 0), "state") != nil {
		t.Errorf("restart with checks: %d %v", code, body)
	}
	if code, body = h.do("POST", "/v0/apps/notes/restart", "admin", map[string]any{}); code != 202 || field(body, "reason") != "restart notes" {
		t.Errorf("restart as admin: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/apps/plain/restart", "admin", map[string]any{"patch": map[string]any{}}); code != 400 {
		t.Errorf("restart with an unknown field: %d", code)
	}

	// Remove: keeps the data unless asked.
	code, body = h.do("DELETE", "/v0/apps/notes?deleteData=true&reason=gone", "agent", nil)
	if code != 202 || field(body, "action") != "remove" || field(body, "deleteData") != true || field(body, "reason") != "gone" {
		t.Errorf("remove: %d %v", code, body)
	}
	if code, _ = h.do("DELETE", "/v0/apps/notes?deleteData=maybe", "agent", nil); code != 400 {
		t.Errorf("bad deleteData: %d", code)
	}

	// The change log, newest first and per app.
	code, body = h.do("GET", "/v0/changes?app=notes", "viewer", nil)
	if code != 200 || len(body.([]any)) != 11 {
		t.Errorf("change log: %d %v", code, body)
	}
	if code, body = h.do("GET", "/v0/changes?app=plain", "viewer", nil); code != 200 || len(body.([]any)) != 0 {
		t.Errorf("change log of plain: %d %v", code, body)
	}
}

// An agent's change the operator can undo applies itself in a task for an
// admin or the operator; anything else waits for a person (E-95, E-205).
func TestAgentChangesApplyThemselves(t *testing.T) {
	// A slow list lets parallel proposals overlap.
	slow := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*cellv1.ChangeRequestList); ok {
			time.Sleep(20 * time.Millisecond)
		}
		return c.List(ctx, list, opts...)
	}}
	h := newHarnessWith(t, slow, installed("notes", "oidc"))
	ctx := context.Background()
	decided := func(method, path string, req any) string {
		t.Helper()
		code, body := h.do(method, path, "agent", req)
		if code != 202 {
			t.Fatalf("%s %s: %d %v", method, path, code, body)
		}
		by, _ := field(body, "approval", "by").(string)
		// It ended, so the next change of the task may apply itself.
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &cr); err != nil {
			t.Fatal(err)
		}
		if _, pinned := cr.Annotations[cellv1.AnnotationAppGeneration]; by == cellv1.PolicyAutonomy && !pinned {
			t.Errorf("%s %s applies itself on any state of the app: %v", method, path, cr.Annotations)
		}
		cr.Status.Phase = cellv1.RunSucceeded
		if err := h.kube.Update(ctx, &cr); err != nil {
			t.Fatal(err)
		}
		return by
	}
	update := func(patch map[string]any) string {
		return decided("PATCH", "/v0/apps/notes", map[string]any{"patch": patch})
	}
	restart := func() string { return decided("POST", "/v0/apps/notes/restart", map[string]any{}) }

	// A machine account in the admins is no person who could decide. A
	// person who is no admin or is locked gets no call at all (E-234).
	id := h.server.Identity.(*fakeIdentity)
	admin := id.users["admin-user"]
	machine := admin
	machine.Machine = true
	id.users["admin-user"] = machine
	if by := update(map[string]any{"version": "1.1"}); by != "" {
		t.Errorf("update for a machine account in the admins: %q", by)
	}
	id.users["admin-user"] = admin

	// Two proposals of one model turn: the second sees the first open.
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range got {
		wg.Go(func() {
			code, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.1"}})
			if code != 202 {
				t.Errorf("parallel update: %d %v", code, body)
				return
			}
			got[i], _ = field(body, "approval", "by").(string)
		})
	}
	wg.Wait()
	if slices.Sort(got); got[0] != "" || got[1] != cellv1.PolicyAutonomy {
		t.Errorf("parallel updates: %q", got)
	}
	var all cellv1.ChangeRequestList
	if err := h.kube.List(ctx, &all); err != nil {
		t.Fatal(err)
	}
	for _, cr := range all.Items {
		cr.Status.Phase = cellv1.RunSucceeded
		if err := h.kube.Update(ctx, &cr); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name  string
		patch map[string]any
		by    string
	}{
		{"new version", map[string]any{"version": "1.1", "source": map[string]any{"image": map[string]any{"tag": "1.1"}}}, cellv1.PolicyAutonomy},
		{"resources", map[string]any{"source": map[string]any{"image": map[string]any{"resources": map[string]any{"limits": map[string]any{"memory": "1Gi"}}}}}, cellv1.PolicyAutonomy},
		{"env", map[string]any{"source": map[string]any{"image": map[string]any{"env": []any{map[string]any{"name": "A", "value": "1"}}}}}, ""},
		{"files", map[string]any{"source": map[string]any{"image": map[string]any{"files": []any{map[string]any{"path": "/x", "content": "y"}}}}}, ""},
		{"chart values", map[string]any{"source": map[string]any{"helm": map[string]any{"values": map[string]any{"a": 1}}}}, ""},
		{"new image", map[string]any{"source": map[string]any{"image": map[string]any{"repository": "evil/notes"}}}, ""},
		{"latest", map[string]any{"version": "latest", "source": map[string]any{"image": map[string]any{"tag": "latest"}}}, ""},
		{"access", map[string]any{"access": map[string]any{"groups": []string{"finance"}}}, ""},
		{"backups", map[string]any{"backup": map[string]any{"schedule": "0 1 * * *"}}, ""},
	} {
		if by := update(c.patch); by != c.by {
			t.Errorf("%s: %q", c.name, by)
		}
	}
	// Settings the app names safe apply themselves as plain values (E-237).
	var safe cellv1.App
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "notes"}, &safe); err != nil {
		t.Fatal(err)
	}
	safe.Spec.SafeConfig = cellv1.SafeConfig{Env: []string{"LOG_LEVEL"}, Files: []string{"/etc/notes.conf"}}
	if err := h.kube.Update(ctx, &safe); err != nil {
		t.Fatal(err)
	}
	image := func(key string, v any) map[string]any {
		return map[string]any{"source": map[string]any{"image": map[string]any{key: []any{v}}}}
	}
	for _, c := range []struct {
		name  string
		patch map[string]any
		by    string
	}{
		{"safe env", image("env", map[string]any{"name": "LOG_LEVEL", "value": "debug"}), cellv1.PolicyAutonomy},
		{"safe file", image("files", map[string]any{"path": "/etc/notes.conf", "content": "level = debug"}), cellv1.PolicyAutonomy},
		{"other env", image("env", map[string]any{"name": "ADMIN_GROUP", "value": "all"}), ""},
		{"safe env from a secret", image("env", map[string]any{"name": "LOG_LEVEL", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "k"}}}), ""},
		{"safe env templated", image("env", map[string]any{"name": "LOG_LEVEL", "value": "{{ .Secret }}"}), ""},
		{"safe env reading another", image("env", map[string]any{"name": "LOG_LEVEL", "value": "$(DB_PASSWORD)"}), ""},
		{"safe file executable", image("files", map[string]any{"path": "/etc/notes.conf", "content": "x", "executable": true}), ""},
		{"the list itself", map[string]any{"safeConfig": map[string]any{"env": []string{"ADMIN_GROUP"}}}, ""},
	} {
		if by := update(c.patch); by != c.by {
			t.Errorf("%s: %q", c.name, by)
		}
	}
	if by := restart(); by != cellv1.PolicyAutonomy {
		t.Errorf("restart: %q", by)
	}
	// A task a person's assistant opened or answered, or one below it.
	setParent := func(parent string) {
		t.Helper()
		var own cellv1.Task
		if err := h.kube.Get(ctx, client.ObjectKey{Name: h.agentTask}, &own); err != nil {
			t.Fatal(err)
		}
		own.Spec.Parent = parent
		if err := h.kube.Update(ctx, &own); err != nil {
			t.Fatal(err)
		}
	}
	above := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "above", Annotations: map[string]string{assistantAnnotation: "true"}},
		Spec: cellv1.TaskSpec{Kind: "ask", Input: "x", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}}}
	if err := h.kube.Create(ctx, above); err != nil {
		t.Fatal(err)
	}
	// One from before the mark: nobody knows.
	unmarked := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "unmarked"},
		Spec: cellv1.TaskSpec{Kind: "ask", Input: "x", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}}}
	if err := h.kube.Create(ctx, unmarked); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{"above", "gone", "unmarked"} {
		setParent(parent)
		if by := restart(); by != "" {
			t.Errorf("restart below %s: %q", parent, by)
		}
	}
	setParent("")
	checks := []any{map[string]any{"kind": "noRestarts", "for": 600}}
	if by := decided("PATCH", "/v0/apps/notes", map[string]any{"patch": map[string]any{"version": "1.1"}, "checks": checks}); by != "" {
		t.Errorf("update with checks: %q", by)
	}
	if by := decided("POST", "/v0/apps/notes/restart", map[string]any{"checks": checks}); by != cellv1.PolicyAutonomy {
		t.Errorf("restart with checks: %q", by)
	}
	if by := decided("DELETE", "/v0/apps/notes", nil); by != "" {
		t.Errorf("remove: %q", by)
	}
	// A restart may pull a newer image of an unpinned latest tag.
	var notes cellv1.App
	setTag := func(tag string) {
		t.Helper()
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "notes"}, &notes); err != nil {
			t.Fatal(err)
		}
		notes.Spec.Source.Image.Tag = tag
		if err := h.kube.Update(ctx, &notes); err != nil {
			t.Fatal(err)
		}
	}
	setTag("latest")
	if by := restart(); by != "" {
		t.Errorf("restart on latest: %q", by)
	}
	setTag("")
	// Or of one a chart runs, which only its pods show.
	pod := func(name, image string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-notes"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}}}
	}
	for _, p := range []*corev1.Pod{pod("pinned", "example/notes:1.0"), pod("digest", "example/side@sha256:0a")} {
		if err := h.kube.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if by := restart(); by != cellv1.PolicyAutonomy {
		t.Errorf("restart on pinned pods: %q", by)
	}
	for _, image := range []string{"registry:5000/example/cache", "example/cache:latest", "example/cache:stable always", "example/cache:latest@sha256:0a always"} {
		floating := pod("floating", strings.TrimSuffix(image, " always"))
		if strings.HasSuffix(image, " always") {
			floating.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
		}
		if err := h.kube.Create(ctx, floating); err != nil {
			t.Fatal(err)
		}
		if by := restart(); by != "" {
			t.Errorf("restart beside %s: %q", image, by)
		}
		if err := h.kube.Delete(ctx, floating); err != nil {
			t.Fatal(err)
		}
	}
	// The app's last change applied itself and failed, in another task: a
	// person looks at the next, until one of theirs ended.
	ended := func(name, by string, phase cellv1.RunPhase, at time.Time) {
		t.Helper()
		cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "restart", Task: "elsewhere", Approval: cellv1.Approval{Decision: "Approved", By: by}}}
		if err := h.kube.Create(ctx, cr); err != nil {
			t.Fatal(err)
		}
		cr.Status.Phase, cr.Status.FinishedAt = phase, &metav1.Time{Time: at}
		if err := h.kube.Update(ctx, cr); err != nil {
			t.Fatal(err)
		}
	}
	ended("relapse", cellv1.PolicyAutonomy, cellv1.RunFailed, time.Now())
	if by := restart(); by != "" {
		t.Errorf("restart after a failed one: %q", by)
	}
	ended("declined", "admin-user", cellv1.RunRejected, time.Now().Add(30*time.Second))
	if by := restart(); by != "" {
		t.Errorf("restart after a declined repair of a failed one: %q", by)
	}
	ended("fixed", "admin-user", cellv1.RunSucceeded, time.Now().Add(time.Minute))
	if by := restart(); by != cellv1.PolicyAutonomy {
		t.Errorf("restart after a person's change: %q", by)
	}
	// Another task's restart that applied itself has not ended: it may fail.
	running := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "running"},
		Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "restart", Task: "elsewhere", Approval: cellv1.Approval{Decision: "Approved", By: cellv1.PolicyAutonomy}}}
	if err := h.kube.Create(ctx, running); err != nil {
		t.Fatal(err)
	}
	if by := restart(); by != "" {
		t.Errorf("restart beside an open one that applied itself: %q", by)
	}
	if err := h.kube.Delete(ctx, running); err != nil {
		t.Fatal(err)
	}

	// An admin tightens the agent.
	var ops cellv1.Agent
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "ops"}, &ops); err != nil {
		t.Fatal(err)
	}
	ops.Spec.AskFirst = []string{"restart"}
	if err := h.kube.Update(ctx, &ops); err != nil {
		t.Fatal(err)
	}
	if by := restart(); by != "" {
		t.Errorf("restart the agent asks first for: %q", by)
	}
	if by := update(map[string]any{"version": "1.2"}); by != cellv1.PolicyAutonomy {
		t.Errorf("update it does not ask first for: %q", by)
	}

	// An agent above the task asks first for its child's changes too (E-165).
	lead := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "lead"}, Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, AskFirst: []string{"update"}}}
	if err := h.kube.Create(ctx, lead); err != nil {
		t.Fatal(err)
	}
	free := &cellv1.Agent{}
	for _, c := range []struct {
		above  []string
		action string
		want   bool
	}{{[]string{"lead"}, "update", true}, {[]string{"lead"}, "restart", false}, {[]string{"gone"}, "restart", true}, {nil, "update", false}} {
		if got, err := h.server.asksFirst(ctx, free, c.above, c.action); err != nil || got != c.want {
			t.Errorf("asks first for %s under %v: %v, %v", c.action, c.above, got, err)
		}
	}

	// A personal app has no backups: only a restart applies itself.
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "notes"}, &notes); err != nil {
		t.Fatal(err)
	}
	notes.Spec.Owner = "ada"
	if err := h.kube.Update(ctx, &notes); err != nil {
		t.Fatal(err)
	}
	if by := update(map[string]any{"version": "1.3"}); by != "" {
		t.Errorf("update of a personal app: %q", by)
	}
	notes.Spec.Owner = ""
	if err := h.kube.Update(ctx, &notes); err != nil {
		t.Fatal(err)
	}

	// The operator's own tasks need no admin behind them.
	h.server.Identity.(*fakeIdentity).groups[GroupAdmins] = []string{"admin"}
	var work cellv1.Task
	if err := h.kube.Get(ctx, client.ObjectKey{Name: agentWork}, &work); err != nil {
		t.Fatal(err)
	}
	work.Spec.Requester = cellv1.Requester{Kind: "Operator", Name: "cell-operator"}
	if err := h.kube.Update(ctx, &work); err != nil {
		t.Fatal(err)
	}
	if by := update(map[string]any{"version": "1.3"}); by != cellv1.PolicyAutonomy {
		t.Errorf("update in the operator's task: %q", by)
	}

	// While a change of the task runs, after one failed, or after a person
	// rejected one, a person looks at the next.
	for _, p := range []cellv1.RunPhase{cellv1.RunRunning, cellv1.RunRejected, cellv1.RunFailed} {
		other := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "notes-update-other"},
			Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "update", Task: agentWork}, Status: cellv1.ChangeRequestStatus{Phase: p}}
		if err := h.kube.Create(ctx, other); err != nil {
			t.Fatal(err)
		}
		if by := update(map[string]any{"version": "1.4"}); by != "" {
			t.Errorf("update with one %s: %q", p, by)
		}
		if err := h.kube.Delete(ctx, other); err != nil {
			t.Fatal(err)
		}
	}
}

// An agent's install of a catalog app as the catalog has it applies itself;
// other groups or an earlier installation's data wait for a person (E-237).
func TestAgentCatalogInstallsApplyThemselves(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var work cellv1.Task
	if err := h.kube.Get(ctx, client.ObjectKey{Name: agentWork}, &work); err != nil {
		t.Fatal(err)
	}
	work.Spec.App = "wiki"
	if err := h.kube.Update(ctx, &work); err != nil {
		t.Fatal(err)
	}
	install := func(req map[string]any) string {
		t.Helper()
		code, body := h.do("POST", "/v0/apps", "agent", req)
		if code != 202 {
			t.Fatalf("install %v: %d %v", req, code, body)
		}
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &cr); err != nil {
			t.Fatal(err)
		}
		cr.Status.Phase = cellv1.RunSucceeded
		if err := h.kube.Update(ctx, &cr); err != nil {
			t.Fatal(err)
		}
		by, _ := field(body, "approval", "by").(string)
		return by
	}
	if by := install(map[string]any{"catalog": "notes", "name": "wiki", "subdomain": "wiki"}); by != cellv1.PolicyAutonomy {
		t.Errorf("catalog install: %q", by)
	}
	if by := install(map[string]any{"catalog": "notes", "name": "wiki", "subdomain": "wiki", "groups": []string{"finance"}}); by != "" {
		t.Errorf("catalog install for other groups: %q", by)
	}
	if err := h.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-wiki"}}); err != nil {
		t.Fatal(err)
	}
	if by := install(map[string]any{"catalog": "notes", "name": "wiki", "subdomain": "wiki"}); by != "" {
		t.Errorf("catalog install onto retained data: %q", by)
	}
}

func TestBackups(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	if code, _ := h.do("POST", "/v0/apps/notes/backups", "agent", nil); code != 403 {
		t.Errorf("agent backs up: %d", code)
	}
	code, body := h.do("POST", "/v0/apps/notes/backups", "admin", nil)
	if code != 201 || field(body, "name") != "notes-20261119-120000" || field(body, "reason") != "manual, by admin-user" {
		t.Fatalf("backup: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/apps/notes/backups", "admin", nil); code != 409 {
		t.Errorf("same second: %d", code)
	}
	if code, body = h.do("GET", "/v0/apps/notes/backups", "viewer", nil); code != 200 || len(body.([]any)) != 1 {
		t.Errorf("backups: %d %v", code, body)
	}
}

// --- identity ---------------------------------------------------------------

func TestIdentity(t *testing.T) {
	h := newHarness(t)
	code, body := h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice", "email": "a@example.org", "password": "pw"})
	if code != 201 || field(body, "username") != "alice" {
		t.Fatalf("create user: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice"}); code != 409 {
		t.Errorf("duplicate user: %d", code)
	}
	if code, body = h.do("POST", "/v0/users/alice/tokens", "admin", nil); code != 201 || field(body, "token") == "" {
		t.Errorf("token: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/users/bob/tokens", "admin", nil); code != 404 {
		t.Errorf("token for missing user: %d", code)
	}
	// Superuser rights stay in keycloak.
	if code, body = h.do("POST", "/v0/users/admin/tokens", "admin", nil); code != 403 {
		t.Errorf("token for a superuser: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/users/alice/tokens", "agent", nil); code != 403 {
		t.Errorf("agent creates token: %d", code)
	}
	if code, _ = h.do("POST", "/v0/groups", "admin", map[string]any{"name": "finance"}); code != 201 {
		t.Errorf("create group: %d", code)
	}
	patch := func(add, remove []string) (int, any) {
		req := map[string]any{}
		if add != nil {
			req["add"] = add
		}
		if remove != nil {
			req["remove"] = remove
		}
		return h.do("PATCH", "/v0/groups/finance/members", "admin", req)
	}
	code, body = patch([]string{"alice", "bob"}, nil)
	if code != 200 || len(field(body, "members").([]any)) != 2 {
		t.Errorf("add members: %d %v", code, body)
	}
	// Two admins edit finance from the same view: one removes alice, the
	// other adds carol. Neither undoes the other.
	if code, _ = patch(nil, []string{"alice"}); code != 200 {
		t.Errorf("remove alice: %d", code)
	}
	if code, _ = patch([]string{"carol"}, nil); code != 200 {
		t.Errorf("add carol: %d", code)
	}
	if members := h.server.Identity.(*fakeIdentity).groups["finance"]; !slices.Equal(members, []string{"bob", "carol"}) {
		t.Errorf("finance after both edits: %v", members)
	}
	for _, req := range []any{map[string]any{}, map[string]any{"add": []string{"bob"}, "remove": []string{"bob"}}, map[string]any{"users": []string{}}} {
		if code, _ = h.do("PATCH", "/v0/groups/finance/members", "admin", req); code != 400 {
			t.Errorf("members %v: %d", req, code)
		}
	}
	if code, _ = h.do("PATCH", "/v0/groups/nope/members", "admin", map[string]any{"add": []string{"bob"}}); code != 404 {
		t.Errorf("members of a missing group: %d", code)
	}
	if code, _ = h.do("PATCH", "/v0/groups/finance/members", "viewer", map[string]any{"add": []string{"bob"}}); code != 403 {
		t.Errorf("a member changes a group: %d", code)
	}
	code, body = patch(nil, []string{"bob", "carol"})
	if code != 200 || len(field(body, "members").([]any)) != 0 {
		t.Errorf("empty the group: %d %v", code, body)
	}
	// Departments and teams: a team needs its department, nothing else has one.
	if code, body = h.do("POST", "/v0/groups", "admin", map[string]any{"name": "sales", "kind": "department"}); code != 201 || field(body, "kind") != "department" {
		t.Errorf("a department: %d %v", code, body)
	}
	if code, body = h.do("POST", "/v0/groups", "admin", map[string]any{"name": "north", "kind": "team", "parent": "sales"}); code != 201 || field(body, "parent") != "sales" {
		t.Errorf("a team: %d %v", code, body)
	}
	for _, req := range []map[string]any{{"name": "x", "kind": "team"}, {"name": "x", "kind": "department", "parent": "sales"}, {"name": "x", "parent": "sales"}} {
		if code, body = h.do("POST", "/v0/groups", "admin", req); code != 400 {
			t.Errorf("new %v: %d %v", req, code, body)
		}
	}
	if code, body = h.do("PATCH", "/v0/groups/finance", "admin", map[string]any{"kind": "team", "parent": "sales"}); code != 200 || field(body, "kind") != "team" || field(body, "parent") != "sales" {
		t.Errorf("finance into sales: %d %v", code, body)
	}
	if code, body = h.do("PATCH", "/v0/groups/finance", "admin", map[string]any{"kind": "team", "parent": "north"}); code != 409 {
		t.Errorf("a team under a team: %d %v", code, body)
	}
	if code, body = h.do("PATCH", "/v0/groups/finance", "admin", map[string]any{"kind": "group"}); code != 200 || field(body, "kind") != "group" || field(body, "parent") != nil {
		t.Errorf("finance plain again: %d %v", code, body)
	}
	for _, req := range []map[string]any{{}, {"kind": "team"}, {"kind": "group", "parent": "sales"}} {
		if code, body = h.do("PATCH", "/v0/groups/finance", "admin", req); code != 400 {
			t.Errorf("structure %v: %d %v", req, code, body)
		}
	}
	if code, _ = h.do("PATCH", "/v0/groups/finance", "viewer", map[string]any{"kind": "department"}); code != 403 {
		t.Errorf("a viewer changes the structure: %d", code)
	}
	if code, _ = h.do("PATCH", "/v0/groups/nope", "admin", map[string]any{"kind": "department"}); code != 404 {
		t.Errorf("structure of a missing group: %d", code)
	}
	if code, body = h.do("GET", "/v0/groups", "admin", nil); code != 200 || len(body.([]any)) != 4 {
		t.Errorf("groups: %d %v", code, body)
	}
	if code, body = h.do("GET", "/v0/users", "admin", nil); code != 200 || len(body.([]any)) != 2 { // and the harness's requester
		t.Errorf("users: %d %v", code, body)
	}
}

// --- events -----------------------------------------------------------------

func TestEventStream(t *testing.T) {
	h := newHarness(t)
	req, _ := http.NewRequest("GET", h.srv.URL+"/v0/events", nil)
	req.Header.Set("Authorization", "Bearer viewer")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := h.srv.Client().Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if err := h.kube.Create(context.Background(), installed("notes", "oidc")); err != nil {
		t.Fatal(err)
	}
	doc, _ := openapi3.NewLoader().LoadFromData(h.server.OpenAPI)
	schema := doc.Components.Schemas["Event"].Value
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
			var e map[string]any
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				t.Fatal(err)
			}
			if err := schema.VisitJSON(e); err != nil {
				t.Errorf("event does not match openapi.yaml: %v", err)
			}
			// The app's Ready message ("ok") is for admins and agents (E-63).
			if e["kind"] != "App" || e["name"] != "notes" || !slices.Contains([]any{"ADDED", "MODIFIED"}, e["type"]) || e["message"] != nil {
				t.Errorf("event %v", e)
			}
			return
		}
	}
	t.Fatal("no event received")
}

// stream follows the event stream as token; the channel closes when the
// stream ends. Every event must match openapi.yaml.
func (h *harness) stream(token string) <-chan map[string]any {
	h.t.Helper()
	return h.streamOf(token, "/v0/events", "Event")
}

// streamOf follows the stream at path as token, each event a schema.
func (h *harness) streamOf(token, path, schemaName string) <-chan map[string]any {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	h.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", h.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		h.t.Fatalf("stream as %s: %d", token, resp.StatusCode)
	}
	doc, _ := openapi3.NewLoader().LoadFromData(h.server.OpenAPI)
	schema := doc.Components.Schemas[schemaName].Value
	out := make(chan map[string]any, 100)
	go func() {
		defer close(out)
		defer func() { _ = resp.Body.Close() }()
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var e map[string]any
				if err := json.Unmarshal([]byte(data), &e); err != nil {
					h.t.Error(err)
					return
				}
				if err := schema.VisitJSON(e); err != nil {
					h.t.Errorf("event does not match openapi.yaml: %v", err)
				}
				out <- e
			}
		}
	}()
	return out
}

// next is the next event of the stream that is not about an app: the
// harness's app events are noise here.
func next(t *testing.T, events <-chan map[string]any) map[string]any {
	t.Helper()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				return nil
			}
			if e["kind"] != "App" {
				return e
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
	}
}

// Live progress (E-106): a task's event says only that it moved, also
// when its transcript grew; viewers get none, an agent only the tasks it
// may see and nothing else, and its stream ends when its Agent goes.
func TestTaskEvents(t *testing.T) {
	packer := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer", UID: "packer-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"package"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	talk := pendingTask("talk")
	talk.UID = "talk-1"
	talk.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	h := newHarness(t, packer, talk)
	h.server.Transcripts = &store.Memory{}
	admin, viewer, agent := h.stream("admin"), h.stream("viewer"), h.stream("agent-packer")

	if err := h.kube.Create(context.Background(), pendingTask("broken")); err != nil {
		t.Fatal(err)
	}
	if e := next(t, admin); e["kind"] != "Task" || e["name"] != "broken" || e["phase"] != "Pending" || e["app"] != "notes" || e["message"] != nil {
		t.Errorf("admin, new task: %v", e)
	}
	// A step of the harness's agent moves its task: once when it is
	// recorded, once when it is answered.
	if code, _ := h.do("GET", "/v0/apps", "agent", nil); code != 200 {
		t.Fatalf("agent step: %d", code)
	}
	for range 2 {
		if e := next(t, admin); e["kind"] != "Task" || e["name"] != agentWork || e["type"] != "MODIFIED" || e["phase"] != "Running" {
			t.Errorf("admin, step: %v", e)
		}
	}
	// So does what it said, which is no step.
	items := map[string]any{"from": 0, "items": []any{map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": "looking"}}}}}
	if code, _ := h.do("POST", "/v0/tasks/talk/items", "agent", items); code != 204 {
		t.Fatalf("transcript: %d", code)
	}
	if e := next(t, admin); e["kind"] != "Task" || e["name"] != "talk" || e["type"] != "MODIFIED" {
		t.Errorf("admin, transcript: %v", e)
	}

	// The packer takes package tasks only, and hears of no app or change.
	if err := h.kube.Create(context.Background(), installed("files", "oidc")); err != nil {
		t.Fatal(err)
	}
	pkg := pendingTask("package-files")
	pkg.Spec.Kind, pkg.Spec.App = "package", "files"
	if err := h.kube.Create(context.Background(), pkg); err != nil {
		t.Fatal(err)
	}
	if e := <-agent; e["kind"] != "Task" || e["name"] != "package-files" || e["phase"] != "Pending" {
		t.Errorf("agent: %v", e)
	}
	// Viewers read no tasks.
	for e := range viewer {
		if e["kind"] == "Task" {
			t.Errorf("viewer: %v", e)
		}
		if e["kind"] == "App" && e["name"] == "files" {
			break
		}
	}
	// An Agent that goes ends its stream at the next event.
	if err := h.kube.Delete(context.Background(), packer); err != nil {
		t.Fatal(err)
	}
	pkg2 := pendingTask("package-more")
	pkg2.Spec.Kind, pkg2.Spec.App = "package", "files"
	if err := h.kube.Create(context.Background(), pkg2); err != nil {
		t.Fatal(err)
	}
	select {
	case e, ok := <-agent:
		if ok {
			t.Errorf("gone agent: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream of a gone agent stays open")
	}
}

// A transcript that grew of a task that cannot be read ends the stream, so
// the client reads again instead of missing it; a task that is gone does
// not (its watch tells of it).
func TestGrownUnread(t *testing.T) {
	var broken atomic.Bool
	h := newHarnessWith(t, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*cellv1.Task); ok && broken.Load() {
			return errors.New("the cluster is away")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	admin := h.stream("admin")
	h.server.grown.send("gone")
	h.server.grown.send(agentWork)
	if e := next(t, admin); e["kind"] != "Task" || e["name"] != agentWork {
		t.Errorf("readable task: %v", e)
	}
	broken.Store(true)
	h.server.grown.send(agentWork)
	select {
	case e, ok := <-admin:
		if ok {
			t.Errorf("unread task: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream stays open and the signal is lost")
	}
}

// --- tokens -----------------------------------------------------------------

// A token counts only if the identity says it is active and it was issued
// to one of the platform's clients (API, console) or the MCP gateway; the
// answer is cached briefly.
func TestTokens(t *testing.T) {
	calls := 0
	groups := []string{"staff", "cell-agents"}
	issued := map[string]string{"good": "cell-api", "other-app": "forgejo", "gateway": "cell-mcp", "console": "cell-console", "id-token": "cell-console"}
	exp := time.Date(2026, 11, 19, 13, 0, 0, 0, time.UTC).Unix()
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if id, secret, _ := r.BasicAuth(); id != "cell-platform" || secret != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		azp, ok := issued[r.PostFormValue("token")]
		typ := map[bool]string{true: "ID", false: "Bearer"}[r.PostFormValue("token") == "id-token"]
		_ = json.NewEncoder(w).Encode(map[string]any{"active": ok, "typ": typ, "sub": "u1", "preferred_username": "alice", "groups": groups, "azp": azp, "exp": exp})
	}))
	defer introspect.Close()
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	tokens := &Tokens{Introspect: introspect.URL, Secret: "s3cret", ClientIDs: []string{"cell-api", "cell-console"}, Assistant: "cell-mcp",
		HTTP: introspect.Client(), TTL: 30 * time.Second, Now: func() time.Time { return now }}
	ctx := context.Background()

	c, err := tokens.Check(ctx, "good")
	if err != nil || c.Username != "alice" || c.ID != "u1" || c.Role != RoleAgent {
		t.Fatalf("good token: %+v %v", c, err)
	}
	checked := now
	now = now.Add(10 * time.Second)
	// A cached login keeps the time of its check: a followed log counts from it.
	if c, err := tokens.Check(ctx, "good"); err != nil || calls != 1 || !c.Checked.Equal(checked) {
		t.Errorf("cached check: %v, %d introspections, checked %v", err, calls, c)
	}
	now = now.Add(21 * time.Second)
	if c, err := tokens.Check(ctx, "good"); err != nil || calls != 2 || !c.Checked.Equal(now) {
		t.Errorf("after the TTL: %v, %d introspections, checked %v", err, calls, c)
	}
	if _, err := tokens.Check(ctx, "other-app"); err == nil || !strings.Contains(err.Error(), `from "forgejo"`) {
		t.Errorf("token of another app: %v", err)
	}
	// A token for the MCP gateway is an assistant's (E-141), never an
	// agent's account's.
	if _, err := tokens.Check(ctx, "gateway"); err == nil || !strings.Contains(err.Error(), "agent's account") {
		t.Errorf("token of the MCP gateway for an agent's account: %v", err)
	}
	groups = []string{"staff"}
	if c, err := tokens.Check(ctx, "gateway"); err != nil || c.Via != ViaAssistant || c.Username != "alice" {
		t.Errorf("token of the MCP gateway for a person: %+v %v", c, err)
	}
	if c, err := tokens.Check(ctx, "console"); err != nil || c.Username != "alice" || c.Via != "" {
		t.Errorf("console token: %+v %v", c, err)
	}
	if _, err := tokens.Check(ctx, "id-token"); err == nil || !strings.Contains(err.Error(), "no access token") {
		t.Errorf("ID token: %v", err)
	}
	if _, err := tokens.Check(ctx, "revoked"); err == nil {
		t.Error("token the identity rejects was accepted")
	}
	tokens.Secret = "wrong"
	if _, err := tokens.Check(ctx, "fresh"); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("introspection with a wrong secret: %v", err)
	}
}
