package api

import (
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// What auditors and managers get past what viewers read. A route stays
// closed to them unless it is added here and to granted on purpose.
var grantedRoutes = map[string][]string{
	RoleAuditor: {"GET /v0/users", "GET /v0/security", "GET /v0/actions", "GET /v0/login-policy", "GET /v0/groups", "GET /v0/sso-clients"},
	RoleManager: {"POST /v0/changes/{name}/approve", "POST /v0/changes/{name}/reject"},
}

func TestGrantedRoutes(t *testing.T) {
	routes := map[string]bool{}
	for _, rt := range (&Server{}).routes() {
		routes[rt.method+" "+rt.path] = true
	}
	for role, want := range grantedRoutes {
		if len(granted[role]) != len(want) {
			t.Errorf("%s: granted %v, want %v", role, granted[role], want)
		}
		for _, r := range want {
			if !granted[role][r] || !routes[r] {
				t.Errorf("%s: %s is not granted or not a route", role, r)
			}
		}
	}
}

// An auditor reads who may do what and what was done, and changes nothing.
func TestAuditor(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	for _, path := range []string{"/v0/users", "/v0/groups", "/v0/security", "/v0/login-policy"} {
		if code, body := h.do("GET", path, "auditor", nil); code != 200 {
			t.Errorf("auditor reads %s: %d %v", path, code, body)
		}
	}
	for _, path := range []string{"/v0/tasks", "/v0/notes", "/v0/mail", "/v0/mail/revoking", "/v0/models", "/v0/models/usage", "/v0/apps/notes/logs", "/v0/apps/notes/pods"} {
		if code, _ := h.do("GET", path, "auditor", nil); code != 403 {
			t.Errorf("auditor reads %s: %d", path, code)
		}
	}
	for _, rt := range h.server.routes() {
		// Their own account (/v0/me) is theirs to change, and what they
		// share like every person (E-147).
		if rt.method == "GET" || rt.role == "" || strings.HasPrefix(rt.path, "/v0/me/") || strings.HasPrefix(rt.path, "/v0/context") {
			continue
		}
		path := strings.NewReplacer("{name}", "notes", "{id}", "1").Replace(rt.path)
		if code, _ := h.do(rt.method, path, "auditor", nil); code != 403 {
			t.Errorf("auditor %s %s: %d", rt.method, path, code)
		}
	}
}

// A manager decides on updates, restarts and restores of the apps open only
// to their departments and those departments' teams, and on nothing else.
func TestManagerDecides(t *testing.T) {
	app := func(name string, groups ...string) *cellv1.App {
		a := installed(name, "oidc")
		a.Spec.Access.Groups, a.UID = groups, types.UID(name+"-uid")
		return a
	}
	waiting := func(name, app, action, patch string) *cellv1.ChangeRequest {
		cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: app, Action: action, Risk: "high", Reason: "planned",
				Requester: cellv1.Requester{Kind: "Agent", Name: "ops"}, Approval: cellv1.Approval{Required: true}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunWaitingForApproval}}
		if patch != "" {
			cr.Spec.Patch = &apiextensionsv1.JSON{Raw: []byte(patch)}
		}
		return cr
	}
	// A deploy's update brings new software: it waits for an admin.
	fromDeploy := waiting("crm-deploy", "crm", "update", `{"version":"3"}`)
	fromDeploy.Labels = map[string]string{cellv1.LabelDeploy: "dep-crm"}
	// A scope set by whoever proposed the change does not stay.
	planted := waiting("wiki-update", "wiki", "update", `{"version":"2"}`)
	planted.Spec.Approval.Scope, planted.Spec.Approval.AppUID = []string{"wiki"}, "wiki-uid"
	// Options of one answer exclude each other (E-247): choosing one decides
	// the others too, so only one who may decide each chooses.
	port, remove := waiting("crm-port", "crm", "update", `{"access":{"port":8080}}`), waiting("crm-remove", "crm", "remove", "")
	port.Spec.Task, remove.Spec.Task = "crm-fix", "crm-fix"
	fix := pendingTask("crm-fix")
	fix.Status = cellv1.TaskStatus{Phase: cellv1.RunSucceeded, Answer: &cellv1.TaskAnswer{Summary: "x",
		Options: []cellv1.TaskOption{{Title: "Move the port", Change: "crm-port"}, {Title: "Remove it", Change: "crm-remove"}}}}
	// One of their app that is done they see as a viewer does.
	done := waiting("crm-done", "crm", "update", `{"version":"1"}`)
	done.Status.Phase = cellv1.RunSucceeded
	h := newHarness(t, app("crm", "sales"), app("board", "sales-east"), app("wiki"), app("ledger", "sales", "finance"),
		waiting("crm-update", "crm", "update", `{"version":"2"}`),
		waiting("board-restart", "board", "restart", ""),
		waiting("crm-restore", "crm", "restore", ""),
		planted, done,
		waiting("ledger-update", "ledger", "update", `{"version":"2"}`),
		waiting("crm-open", "crm", "update", `{"access":{"groups":[]}}`),
		waiting("crm-unset", "crm", "update", `{"access":null}`),
		waiting("crm-widen", "crm", "update", `{"access":{"groups":["sales","finance"]}}`),
		waiting("crm-team", "crm", "update", `{"access":{"groups":["sales-east"]}}`),
		// Read as the operator reads it: a key in other case still opens
		// the app, a patch of access without groups keeps them.
		waiting("crm-case", "crm", "update", `{"Access":{"groups":[]}}`),
		port, fix,
		// A port it opens reaches past the department; closing all opens none.
		waiting("crm-open-port", "crm", "update", `{"access":{"ports":[{"name":"rtc","port":17882,"protocol":"UDP"}]}}`),
		waiting("crm-close-ports", "crm", "update", `{"access":{"ports":[]}}`),
		remove,
		waiting("shop-install", "shop", "install", `{"title":"Shop"}`),
		fromDeploy,
	)
	id := h.server.Identity.(*fakeIdentity)
	for name, g := range map[string]keycloak.Group{
		"sales":      {Kind: keycloak.KindDepartment},
		"sales-east": {Kind: keycloak.KindTeam, Parent: "sales"},
		"finance":    {Kind: keycloak.KindDepartment},
	} {
		id.groups[name], id.structure[name] = nil, g
	}

	// What waits for them: they see it whole and may decide it; the rest
	// stays redacted for them, as for a viewer.
	_, body := h.do("GET", "/v0/changes", "manager:sales", nil)
	may := map[string]bool{}
	for _, c := range body.([]any) {
		name := field(c, "name").(string)
		may[name] = field(c, "mayDecide").(bool)
		if may[name] && field(c, "action") == "update" && field(c, "patch") == nil || !may[name] && (field(c, "patch") != nil || field(c, "reason") != "") {
			t.Errorf("manager sees %s: %v", name, c)
		}
	}
	for name, want := range map[string]bool{"crm-update": true, "board-restart": true, "crm-restore": true, "crm-team": true, "crm-port": true, "crm-close-ports": true, "crm-open-port": false, "crm-case": false,
		"wiki-update": false, "ledger-update": false, "crm-open": false, "crm-unset": false, "crm-widen": false, "crm-remove": false, "shop-install": false, "crm-done": false, "crm-deploy": false} {
		if may[name] != want {
			t.Errorf("manager may decide %s: %v, want %v", name, may[name], want)
		}
	}
	if _, body = h.do("GET", "/v0/changes/wiki-update", "admin", nil); field(body, "mayDecide") != true {
		t.Errorf("admin may not decide %v", body)
	}
	if _, body = h.do("GET", "/v0/changes/crm-update", "viewer", nil); field(body, "mayDecide") != false {
		t.Errorf("viewer may decide %v", body)
	}

	// Only through a team, a manager manages no department.
	if code, _ := h.do("POST", "/v0/changes/crm-update/approve", "manager:sales-east", nil); code != 403 {
		t.Errorf("team manager approves: %d", code)
	}
	for _, name := range []string{"wiki-update", "ledger-update", "crm-open-port", "crm-case", "crm-open", "crm-unset", "crm-widen", "crm-remove", "shop-install"} {
		if code, _ := h.do("POST", "/v0/changes/"+name+"/approve", "manager:sales", nil); code != 403 {
			t.Errorf("manager approves %s: %d", name, code)
		}
	}
	if code, body := h.approve("crm-update", "manager:sales"); code != 200 || field(body, "approval", "by") != "manager-user" {
		t.Errorf("manager approves crm-update: %d %v", code, body)
	}
	// The operator checks the app against the manager's scope again when
	// the change starts; an admin's approval has none.
	approval := func(name string) cellv1.Approval {
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(t.Context(), client.ObjectKey{Name: name}, &cr); err != nil {
			t.Fatal(err)
		}
		return cr.Spec.Approval
	}
	if code, body := h.approve("crm-port", "manager:sales"); code != 403 || approval("crm-remove").Decision != "" || approval("crm-port").Decision != "" {
		t.Errorf("manager chooses an option against one only an admin decides: %d %v", code, body)
	}
	if code, body := h.approve("crm-port", "admin"); code != 200 || approval("crm-remove").By != cellv1.PolicyExclusive {
		t.Errorf("admin chooses an option: %d %v, other %+v", code, body, approval("crm-remove"))
	}
	if got := approval("crm-update"); !slices.Equal(got.Scope, []string{"sales", "sales-east"}) || got.AppUID != "crm-uid" {
		t.Errorf("approval of crm-update: %+v", got)
	}
	if code, _ := h.approve("wiki-update", "admin"); code != 200 || approval("wiki-update").Scope != nil || approval("wiki-update").AppUID != "" {
		t.Errorf("admin approves wiki-update: %d, %+v", code, approval("wiki-update"))
	}
	if code, body := h.do("POST", "/v0/changes/board-restart/reject", "manager:sales", nil); code != 200 || field(body, "approval", "decision") != "Rejected" {
		t.Errorf("manager rejects board-restart: %d %v", code, body)
	}

	// The app as it is now counts: once the app opens to everyone, its
	// change waits for an admin.
	var crm cellv1.App
	if err := h.kube.Get(t.Context(), client.ObjectKey{Name: "crm"}, &crm); err != nil {
		t.Fatal(err)
	}
	crm.Spec.Access.Groups = nil
	if err := h.kube.Update(t.Context(), &crm); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("POST", "/v0/changes/crm-restore/approve", "manager:sales", nil); code != 403 {
		t.Errorf("manager approves for an app open to everyone: %d", code)
	}

	// Nothing else is theirs to change.
	for _, call := range [][2]string{{"PUT", "/v0/apps/crm/access"}, {"POST", "/v0/tasks"}, {"POST", "/v0/apps/crm/restart"}, {"POST", "/v0/users"}} {
		if code, _ := h.do(call[0], call[1], "manager:sales", nil); code != 403 {
			t.Errorf("manager %s %s: %d", call[0], call[1], code)
		}
	}
	if code, _ := h.do("GET", "/v0/users", "manager:sales", nil); code != 403 {
		t.Errorf("manager reads people: %d", code)
	}
}
