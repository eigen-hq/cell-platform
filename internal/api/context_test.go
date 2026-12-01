package api

import (
	"context"
	"strings"
	"testing"

	"github.com/eigen-hq/cell-platform/internal/authentik"
	"github.com/eigen-hq/cell-platform/internal/store"
)

// People share entries with everyone or groups; agents read what every
// admin may read and an admin wrote, about what the task is about (E-147).
// Only the owner's account changes an entry.
func TestContext(t *testing.T) {
	h := newHarness(t)
	// Accounts are keyed by id; later:<token> is a later account of the
	// same name.
	auth := h.server.Authenticate
	h.server.Authenticate = func(ctx context.Context, token string) (*Caller, error) {
		inner, later := strings.CutPrefix(token, "later:")
		c, err := auth(ctx, inner)
		if err == nil {
			c.ID = "uid-" + c.Username
			if later {
				c.ID += "-2"
			}
		}
		return c, err
	}
	id := h.server.Identity.(*fakeIdentity)
	id.users["admin-user"] = authentik.User{UID: "uid-admin-user", Username: "admin-user", Active: true, Groups: []string{"sales-team", GroupAdmins}}
	id.groups["sales"], id.groups["sales-team"] = []string{}, []string{"admin-user"}
	id.structure["sales"] = authentik.Group{Name: "sales", Kind: "department"}
	id.structure["sales-team"] = authentik.Group{Name: "sales-team", Kind: "team", Parent: "sales"}
	titles := func(token, query string) string {
		t.Helper()
		code, body := h.do("GET", "/v0/context"+query, token, nil)
		if code != 200 {
			t.Fatalf("search %s %s: %d %v", token, query, code, body)
		}
		out := []string{}
		for _, e := range body.([]any) {
			if field(e, "body") != nil {
				t.Errorf("a search result carries its body: %v", e)
			}
			out = append(out, field(e, "title").(string))
		}
		return strings.Join(out, ",")
	}
	share := func(token, title, app string, readers ...string) string {
		t.Helper()
		code, body := h.do("POST", "/v0/context", token, map[string]any{"title": title, "body": title + " text.", "app": app, "readers": append([]string{}, readers...)})
		if code != 201 || field(body, "owner") != token+"-user" {
			t.Fatalf("share %s: %d %v", title, code, body)
		}
		return field(body, "id").(string)
	}

	if code, _ := h.do("GET", "/v0/context", "none", nil); code != 503 {
		t.Errorf("without a database: %d", code)
	}
	h.server.ContextIndex, h.server.Actions = &store.Memory{}, &store.Memory{}
	vpn := share("viewer", "VPN", "", "group:sales")
	share("admin", "Wiki theme", "wiki", "*")
	private := share("admin", "Private", "")

	// A team's member reads what is shared with its department.
	if got := titles("none", ""); got != "Wiki theme" {
		t.Errorf("a person in no group: %q", got)
	}
	if got := titles("manager:sales-team", "?q=vp"); got != "VPN" {
		t.Errorf("a team member: %q", got)
	}
	if code, _ := h.do("GET", "/v0/context/"+vpn, "none", nil); code != 404 {
		t.Errorf("read by a stranger: %d", code)
	}
	if code, body := h.do("GET", "/v0/context/"+vpn, "manager:sales-team", nil); code != 200 || field(body, "body") != "VPN text." {
		t.Errorf("read by a team member: %d %v", code, body)
	}

	// Only the owner changes or deletes an entry.
	change := map[string]any{"title": "VPN", "body": "Hijacked.", "readers": []string{"*"}}
	if code, _ := h.do("PUT", "/v0/context/"+vpn, "manager:sales-team", change); code != 404 {
		t.Errorf("update by a reader: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/context/"+vpn, "manager:sales-team", nil); code != 404 {
		t.Errorf("delete by a reader: %d", code)
	}
	for _, bad := range []map[string]any{
		{"title": " ", "body": "x", "readers": []string{}},
		{"title": "a\nb", "body": "x", "readers": []string{}},
		{"title": "x", "readers": []string{}},
		{"title": "x", "ref": "ftp://host/file", "readers": []string{}},
		{"title": "x", "body": strings.Repeat("a", maxEntryBody+1), "readers": []string{}},
		{"title": "x", "body": "x", "app": "Not An App", "readers": []string{}},
		{"title": "x", "body": "x", "readers": []string{"team:sales"}},
		{"title": "x", "body": "x", "readers": []string{"user:viewer-user"}},
	} {
		if code, body := h.do("POST", "/v0/context", "admin", bad); code != 400 {
			t.Errorf("%v: %d %v", bad, code, body)
		}
	}

	// What an agent reads, every admin reads in its task's transcript and
	// may continue: so it reads only what every admin may, about the cell
	// and its task's app; neither the private entry of the person who
	// opened the task nor what that person's team shares. And only what an
	// admin wrote: another person's text would steer it past their rights.
	share("admin", "Runbook", "notes", "group:"+GroupAdmins)
	if got := titles("agent", ""); got != "Runbook" {
		t.Errorf("an agent in a task admin-user opened about notes: %q", got)
	}
	if code, _ := h.do("GET", "/v0/context/"+vpn, "agent", nil); code != 404 {
		t.Errorf("an agent reads an entry of the requester's team: %d", code)
	}
	if code, _ := h.do("POST", "/v0/context", "agent", change); code != 403 {
		t.Errorf("an agent shares: %d", code)
	}

	// A person's assistant reads but does not share.
	if got := titles("assistant", "?app=wiki"); got != "Wiki theme" {
		t.Errorf("an assistant: %q", got)
	}
	if code, _ := h.do("POST", "/v0/context", "assistant", change); code != 403 {
		t.Errorf("an assistant shares: %d", code)
	}

	if code, body := h.do("PUT", "/v0/context/"+vpn, "viewer", change); code != 200 || field(body, "body") != "Hijacked." {
		t.Errorf("update by the owner: %d %v", code, body)
	}
	if got := titles("none", "?q=hijack"); got != "VPN" {
		t.Errorf("after sharing with everyone: %q", got)
	}
	if got := titles("agent", ""); got != "Runbook" {
		t.Errorf("an agent reads what a viewer shared with everyone: %q", got)
	}
	if code, _ := h.do("DELETE", "/v0/context/"+vpn, "viewer", nil); code != 204 {
		t.Errorf("delete by the owner: %d", code)
	}
	if code, _ := h.do("GET", "/v0/context/"+vpn, "viewer", nil); code != 404 {
		t.Errorf("after the deletion: %d", code)
	}

	// A later account of a name neither reads nor changes what the earlier
	// one owns.
	if got := titles("later:admin", ""); got != "Wiki theme" {
		t.Errorf("a later admin-user reads: %q", got)
	}
	if code, _ := h.do("PUT", "/v0/context/"+private, "later:admin", change); code != 404 {
		t.Errorf("update by a later admin-user: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/context/"+private, "later:admin", nil); code != 404 {
		t.Errorf("delete by a later admin-user: %d", code)
	}
}
