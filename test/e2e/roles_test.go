//go:build e2e

package e2e

import (
	"net/http"
	"slices"
	"testing"
	"time"
)

// An auditor reads people, groups, security and the action record and
// changes nothing; a manager decides the changes of the apps open only to
// their department, and no others.
func TestRoles(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	const password = "e2e-Passw0rd-not-secret"
	auditor := admin.account(t, "e2e-auditor", password, "cell-auditors")
	manager := admin.account(t, "e2e-manager", password, "cell-managers")
	if code, body := admin.call(t, http.MethodPost, "/v0/groups", map[string]any{"name": "e2e-dept", "kind": "department"}); code != http.StatusCreated && code != http.StatusConflict {
		t.Fatalf("create department: %d %v", code, body)
	}
	admin.do(t, http.MethodPatch, "/v0/groups/e2e-dept/members", map[string]any{"add": []string{"e2e-manager"}}, http.StatusOK)

	for _, path := range []string{"/v0/users", "/v0/groups", "/v0/security", "/v0/login-policy", "/v0/actions"} {
		auditor.do(t, http.MethodGet, path, nil, http.StatusOK)
	}
	auditor.do(t, http.MethodPost, "/v0/groups", map[string]any{"name": "e2e-auditor-made"}, http.StatusForbidden)
	auditor.do(t, http.MethodPut, "/v0/login-policy", map[string]any{}, http.StatusForbidden)
	manager.do(t, http.MethodGet, "/v0/users", nil, http.StatusForbidden)
	recorded := func(actor, target string) bool {
		page := auditor.do(t, http.MethodGet, "/v0/actions?limit=1000", nil, http.StatusOK)
		for _, a := range field(page, "actions").([]any) {
			if field(a, "actor") == actor && slices.Contains(field(a, "targets").([]any), any(target)) {
				return true
			}
		}
		return false
	}
	if !recorded(admin.username, "group/e2e-dept") {
		t.Error("the auditor does not read the admin's change of e2e-dept")
	}

	admin.installed(t, "whoami", 5*time.Minute)
	admin.installed(t, "forgejo", 15*time.Minute)
	setAccess := func(groups []string) {
		change := admin.propose(t, admin, http.MethodPut, "/v0/apps/whoami/access", map[string]any{"groups": groups})
		admin.waitChange(t, change, 5*time.Minute, "Succeeded")
	}
	setAccess([]string{"e2e-dept"})
	t.Cleanup(func() { setAccess([]string{}) })

	mine := field(admin.do(t, http.MethodPost, "/v0/apps/whoami/restart", map[string]any{}, http.StatusAccepted), "name").(string)
	other := field(admin.do(t, http.MethodPost, "/v0/apps/forgejo/restart", map[string]any{}, http.StatusAccepted), "name").(string)
	if field(manager.do(t, http.MethodGet, "/v0/changes/"+mine, nil, http.StatusOK), "mayDecide") != true {
		t.Errorf("the manager may not decide %s", mine)
	}
	if field(manager.do(t, http.MethodGet, "/v0/changes/"+other, nil, http.StatusOK), "mayDecide") != false {
		t.Errorf("the manager may decide %s", other)
	}
	manager.do(t, http.MethodPost, "/v0/changes/"+other+"/approve", nil, http.StatusForbidden)
	auditor.do(t, http.MethodPost, "/v0/changes/"+mine+"/approve", nil, http.StatusForbidden)
	admin.do(t, http.MethodPost, "/v0/changes/"+other+"/reject", nil, http.StatusOK)

	cr := manager.do(t, http.MethodPost, "/v0/changes/"+mine+"/approve", nil, http.StatusOK)
	if by := field(cr, "approval", "by"); by != "e2e-manager" {
		t.Errorf("approved by %v", by)
	}
	manager.waitChange(t, mine, 5*time.Minute, "Succeeded")
	if !recorded("e2e-manager", "change/"+mine) {
		t.Errorf("the record does not name the manager's approval of %s", mine)
	}
}
