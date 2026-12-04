package api

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/authentik"
	"github.com/eigen-hq/eigen-platform/internal/store"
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
	id.users["viewer-user"] = authentik.User{UID: "uid-viewer-user", Username: "viewer-user", Active: true}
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
		if code != 201 || field(body, "owner") != token+"-user" || field(body, "mine") != true {
			t.Fatalf("share %s: %d %v", title, code, body)
		}
		return field(body, "id").(string)
	}

	if code, _ := h.do("GET", "/v0/context", "none", nil); code != 503 {
		t.Errorf("without a database: %d", code)
	}
	h.server.ContextIndex, h.server.Actions = &store.Memory{}, &store.Memory{}
	vpn := share("viewer", "VPN", "", "group:sales")
	wiki := share("admin", "Wiki theme", "wiki", "*")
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

	// Only the owner changes or deletes an entry, and only as last read.
	change := map[string]any{"title": "VPN", "body": "Hijacked.", "readers": []string{"*"}}
	_, read := h.do("GET", "/v0/context/"+vpn, "viewer", nil)
	asRead := map[string]any{"updatedAt": field(read, "updatedAt")}
	maps.Copy(asRead, change)
	if code, _ := h.do("PUT", "/v0/context/"+vpn, "manager:sales-team", asRead); code != 404 {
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
		{"title": "x", "body": "x", "readers": []string{"user:ghost"}},
		{"title": "x", "body": "x", "readers": []string{"user:"}},
		{"title": "x", "body": "x", "readers": []string{}, "updatedAt": "2026-01-01T00:00:00Z"},
		{"title": "x", "body": "x", "readers": []string{}, "updatedAt": nil},
		{"title": "x", "body": "x", "readers": []string{}, "updatedAt": "0001-01-01T00:00:00Z"},
	} {
		if code, body := h.do("POST", "/v0/context", "admin", bad); code != 400 {
			t.Errorf("%v: %d %v", bad, code, body)
		}
	}

	// An agent reads, about the cell and its task's app, what is shared with
	// everyone or the admins and what the person who opened its task reads:
	// their private entry and what their department shares (E-227). And
	// only what an admin or that person wrote: another person's text would
	// steer it past their rights.
	share("admin", "Runbook", "notes", "group:"+GroupAdmins)
	share("admin", "Sales leads", "", "group:sales")
	if got := titles("agent", ""); got != "Sales leads,Runbook,Private" {
		t.Errorf("an agent in a task admin-user opened about notes: %q", got)
	}
	if code, _ := h.do("GET", "/v0/context/"+private, "agent", nil); code != 200 {
		t.Errorf("an agent reads the requester's private entry: %d", code)
	}
	if code, _ := h.do("GET", "/v0/context/"+vpn, "agent", nil); code != 404 {
		t.Errorf("an agent reads what a viewer shared with the requester's team: %d", code)
	}
	// A later account of the requester's name is someone else: nothing
	// runs for the task's person any more (E-234).
	was := id.users["admin-user"]
	id.users["admin-user"] = authentik.User{UID: "uid-admin-user-2", Username: "admin-user", Active: true, Groups: was.Groups}
	if code, _ := h.do("GET", "/v0/context/"+private, "agent", nil); code != 403 {
		t.Errorf("an agent reads for a later account of the requester's name: %d", code)
	}
	id.users["admin-user"] = was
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

	// An entry shared with one person: that person's account reads it, and
	// an agent working for its owner; a later account of the name and a
	// stranger do not. Answers
	// name the account and its username.
	code, body := h.do("POST", "/v0/context", "admin", map[string]any{"title": "Handover", "body": "Keys.", "readers": []string{"user:viewer-user", "user:viewer-user"}})
	if code != 201 || fmt.Sprint(field(body, "readers"), field(body, "names")) != "[user:uid-viewer-user] map[user:uid-viewer-user:viewer-user]" {
		t.Fatalf("share with a person: %d %v", code, body)
	}
	handover := field(body, "id").(string)
	if got := titles("viewer", "?q=keys"); got != "Handover" {
		t.Errorf("the person shared with: %q", got)
	}
	_, seen := h.do("GET", "/v0/context/"+handover, "viewer", nil)
	if fmt.Sprint(field(seen, "readers"), field(seen, "names")) != "[user:uid-viewer-user] map[user:uid-viewer-user:viewer-user]" {
		t.Errorf("read by the person shared with: %v", seen)
	}
	reads := func(token string, want bool) {
		t.Helper()
		if code, _ := h.do("GET", "/v0/context/"+handover, token, nil); (code == 200) != want {
			t.Errorf("read by %s: %d", token, code)
		}
	}
	for _, token := range []string{"none", "later:viewer", "manager:sales-team"} {
		reads(token, false)
	}
	reads("agent", true)
	if got := titles("later:viewer", "?q=keys"); got != "" {
		t.Errorf("a later viewer-user finds: %q", got)
	}
	// The account is replaced while the owner changes the entry: what the
	// owner read stays with the earlier account; naming the person adds the
	// later one.
	id.users["viewer-user"] = authentik.User{UID: "uid-viewer-user-2", Username: "viewer-user", Active: true}
	again := map[string]any{"title": "Handover", "body": "Keys.", "readers": field(seen, "readers"), "updatedAt": field(seen, "updatedAt")}
	if code, body := h.do("PUT", "/v0/context/"+handover, "admin", again); code != 200 || fmt.Sprint(field(body, "readers")) != "[]" {
		t.Errorf("change as read after the account was replaced: %d %v", code, body)
	}
	reads("viewer", true)
	reads("later:viewer", false)
	_, seen = h.do("GET", "/v0/context/"+handover, "admin", nil)
	again = map[string]any{"title": "Handover", "body": "Keys.", "readers": []string{"user:viewer-user"}, "updatedAt": field(seen, "updatedAt")}
	if code, body := h.do("PUT", "/v0/context/"+handover, "admin", again); code != 200 || fmt.Sprint(field(body, "readers")) != "[user:uid-viewer-user-2]" {
		t.Errorf("share with the later account: %d %v", code, body)
	}
	reads("later:viewer", true)
	// The person removed in one tab, an older edit saved in another: a
	// stale change, not an unknown username.
	_, seen = h.do("GET", "/v0/context/"+handover, "admin", nil)
	stale := map[string]any{"title": "Handover", "body": "Keys.", "readers": field(seen, "readers"), "updatedAt": field(seen, "updatedAt")}
	if code, body := h.do("PUT", "/v0/context/"+handover, "admin", map[string]any{"title": "Handover", "body": "Keys.", "readers": []string{}, "updatedAt": field(seen, "updatedAt")}); code != 200 || fmt.Sprint(field(body, "readers")) != "[]" {
		t.Errorf("remove the person: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/context/"+handover, "admin", stale); code != 409 {
		t.Errorf("older edit after the person was removed: %d %v", code, body)
	}
	id.users["robot"] = authentik.User{UID: "uid-robot", Username: "robot", Active: true, Machine: true}
	if code, body := h.do("POST", "/v0/context", "admin", map[string]any{"title": "To a machine", "body": "Keys.", "readers": []string{"user:robot"}}); code != 400 {
		t.Errorf("shared with a machine account: %d %v", code, body)
	}
	delete(id.users, "robot")
	if out, err := toAccounts([]string{}, nil, nil); out == nil || err != nil {
		t.Errorf("no readers: %#v %v; pgx sends nil as NULL", out, err)
	}
	id.users["viewer-user"] = authentik.User{UID: "uid-viewer-user", Username: "viewer-user", Active: true}

	if code, _ := h.do("PUT", "/v0/context/"+vpn, "viewer", change); code != 400 {
		t.Errorf("update without the version read: %d", code)
	}
	at, err := time.Parse(time.RFC3339Nano, field(read, "updatedAt").(string))
	if err != nil {
		t.Fatal(err)
	}
	// The version read and a tenth of a nanosecond is another one.
	finer := maps.Clone(asRead)
	finer["updatedAt"] = strings.Replace(at.Format("2006-01-02T15:04:05.000000000Z07:00"), "Z", "1Z", 1)
	if code, _ := h.do("PUT", "/v0/context/"+vpn, "viewer", finer); code != 409 {
		t.Errorf("update as read and a tenth of a nanosecond: %d", code)
	}
	if _, now := h.do("GET", "/v0/context/"+vpn, "viewer", nil); field(now, "updatedAt") != field(read, "updatedAt") {
		t.Errorf("after a refused update: %v", now)
	}
	// The version read, written as no RFC 3339 time: Go's parser takes it.
	for _, v := range []string{
		at.In(time.FixedZone("", 24*3600)).Format(time.RFC3339Nano),
		strings.Replace(at.In(time.FixedZone("", 3600)).Format(time.RFC3339Nano), "+01:00", "+00:60", 1),
		strings.Replace(at.Format(time.RFC3339Nano), ".", ",", 1),
	} {
		bad := maps.Clone(asRead)
		bad["updatedAt"] = v
		if code, _ := h.do("PUT", "/v0/context/"+vpn, "viewer", bad); code != 400 {
			t.Errorf("update as read at %s: %d", v, code)
		}
	}
	if code, body := h.do("PUT", "/v0/context/"+vpn, "viewer", asRead); code != 200 || field(body, "body") != "Hijacked." {
		t.Errorf("update by the owner: %d %v", code, body)
	}
	// Another tab's change on what the entry said before is refused.
	if code, _ := h.do("PUT", "/v0/context/"+vpn, "viewer", asRead); code != 409 {
		t.Errorf("a stale update: %d", code)
	}
	if got := titles("none", "?q=hijack"); got != "VPN" {
		t.Errorf("after sharing with everyone: %q", got)
	}
	if got := titles("agent", ""); got != "Handover,Sales leads,Runbook,Private" {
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
	if code, _ := h.do("PUT", "/v0/context/"+private, "later:admin", asRead); code != 404 {
		t.Errorf("update by a later admin-user: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/context/"+private, "later:admin", nil); code != 404 {
		t.Errorf("delete by a later admin-user: %d", code)
	}
	for token, mine := range map[string]bool{"admin": true, "later:admin": false} {
		if code, body := h.do("GET", "/v0/context/"+wiki, token, nil); code != 200 || field(body, "mine") != mine {
			t.Errorf("%s reads its mine: %d %v", token, code, body)
		}
	}
}
