package keycloak

import (
	"slices"
	"testing"
)

// Admin events become changes to who may do what; everything else is
// left out (E-264).
func TestAdminChangeOf(t *testing.T) {
	names := map[string]string{"u1": "bob", "u2": "root"}
	paths := map[string]string{"g1": "/cell-admins", "g2": "/finance"}
	ev := func(id, res, op, path, rep string) kevent {
		e := kevent{ID: id, Time: 1764936000000, ResourceType: res, OperationType: op, ResourcePath: path, Representation: rep}
		e.AuthDetails.UserID = "u2"
		return e
	}
	for _, tc := range []struct {
		e          kevent
		kind, user string
		roles      []string
	}{
		{ev("1", "GROUP_MEMBERSHIP", "CREATE", "users/u1/groups/g1", ""), AdminJoined, "bob", nil},
		{ev("2", "GROUP_MEMBERSHIP", "DELETE", "users/u1/groups/g1", ""), AdminLeft, "bob", nil},
		{ev("3", "GROUP_MEMBERSHIP", "CREATE", "users/u1/groups/g2", ""), "", "", nil},
		{ev("4", "CLIENT_ROLE_MAPPING", "CREATE", "users/u1/role-mappings/clients/c1", `[{"name":"realm-admin"},{"name":"view-users"}]`), RightsGranted, "bob", []string{"realm-admin"}},
		{ev("5", "CLIENT_ROLE_MAPPING", "CREATE", "users/u1/role-mappings/clients/c1", `[{"name":"view-users"}]`), "", "", nil},
		{ev("6", "USER", "CREATE", "users/u3", `{"username":"eve","groups":["/cell-admins"]}`), AdminCreated, "eve", nil},
		{ev("7", "USER", "CREATE", "users/u4", `{"username":"dan","groups":["/finance"]}`), "", "", nil},
		{ev("8", "USER", "ACTION", "users/u1/remove-totp", ""), SecondFactorRemoved, "bob", nil},
		{ev("9", "USER", "ACTION", "users/u1/reset-password", ""), PasswordSet, "bob", nil},
		{ev("10", "USER", "ACTION", "users/u1/impersonation", ""), Impersonated, "bob", nil},
		{ev("11", "USER", "DELETE", "users/u1/credentials/x", ""), CredentialRemoved, "bob", nil},
		{ev("12", "USER", "UPDATE", "users/u1", `{"firstName":"B"}`), "", "", nil},
		{ev("13", "CLIENT", "CREATE", "clients/c2", ""), "", "", nil},
		{ev("14", "CLIENT_ROLE_MAPPING", "CREATE", "groups/g2/role-mappings/clients/c1", `[{"name":"manage-users"}]`), RightsGranted, "", []string{"manage-users"}},
		{ev("15", "GROUP_MEMBERSHIP", "CREATE", "groups/g2", ""), "", "", nil},
	} {
		ch, ok := adminChangeOf(tc.e, names, paths)
		if ok != (tc.kind != "") || ok && (ch.Kind != tc.kind || ch.User != tc.user || ch.By != "root" || ch.ID != tc.e.ID || !slices.Equal(ch.Roles, tc.roles)) ||
			tc.e.ID == "14" && ch.Group != "finance" {
			t.Errorf("%s: %v %+v", tc.e.ID, ok, ch)
		}
	}
	failed := ev("", "USER", "ACTION", "users/u1/remove-totp", "")
	failed.Error = "denied"
	if _, ok := adminChangeOf(failed, names, paths); ok {
		t.Error("a failed event counts")
	}
	failed.Error = ""
	if ch, _ := adminChangeOf(failed, names, paths); ch.ID == "" {
		t.Error("an event without an id gets none")
	}
}
