package authentik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI keeps objects per list endpoint and serves list (filtered by one
// query field), create, detail update and delete like authentik does.
type fakeAPI struct {
	mu      sync.Mutex
	objects map[string][]map[string]any // endpoint -> objects
	nextPK  int
	calls   []string
}

func newFakeAPI() *fakeAPI {
	f := &fakeAPI{objects: map[string][]map[string]any{}, nextPK: 100}
	f.objects["flows/instances/"] = []map[string]any{
		{"pk": "flow-authz", "slug": "default-provider-authorization-implicit-consent"},
		{"pk": "flow-consent", "slug": "default-provider-authorization-explicit-consent"},
		{"pk": "flow-inval", "slug": "default-provider-invalidation-flow"},
	}
	f.objects["crypto/certificatekeypairs/"] = []map[string]any{{"pk": "key-1", "name": "authentik Self-signed Certificate"}}
	for _, s := range []string{"openid", "email", "profile", "offline_access"} {
		f.objects["propertymappings/provider/scope/"] = append(f.objects["propertymappings/provider/scope/"],
			map[string]any{"pk": "map-" + s, "managed": "goauthentik.io/providers/oauth2/scope-" + s})
	}
	for _, e := range []string{"core/applications/", "providers/oauth2/", "providers/proxy/", "policies/expression/"} {
		f.objects[e] = []map[string]any{}
	}
	f.objects["outposts/instances/"] = []map[string]any{{"pk": "outpost-1", "managed": "goauthentik.io/outposts/embedded", "providers": []any{}, "config": map[string]any{"log_level": "info"}}}
	return f
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v3/")
	f.calls = append(f.calls, r.Method+" "+path)
	for endpoint := range f.objects {
		if path == endpoint {
			switch r.Method {
			case http.MethodGet:
				var out []map[string]any
				for _, o := range f.objects[endpoint] {
					match := true
					for k, v := range r.URL.Query() {
						if k == "page" || k == "page_size" || strings.HasSuffix(k, "__iexact") ||
							endpoint == "core/applications/" && k == "slug" ||
							endpoint == "providers/proxy/" && k == "name" {
							continue // like authentik: these filters are ignored here
						}
						if fmt.Sprint(o[k]) != v[0] {
							match = false
						}
					}
					if match {
						out = append(out, o)
					}
				}
				// Pages of two, like a long list on a real server.
				page := 1
				_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
				start, next := (page-1)*2, 0
				if start > len(out) {
					start = len(out)
				}
				end := start + 2
				if end < len(out) {
					next = page + 1
				} else {
					end = len(out)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"results": out[start:end], "pagination": map[string]any{"next": next}})
			case http.MethodPost:
				var o map[string]any
				_ = json.NewDecoder(r.Body).Decode(&o)
				f.nextPK++
				o["pk"] = f.nextPK
				f.objects[endpoint] = append(f.objects[endpoint], o)
				_ = json.NewEncoder(w).Encode(o)
			}
			return
		}
		if strings.HasPrefix(path, endpoint) {
			id := strings.Trim(strings.TrimPrefix(path, endpoint), "/")
			for i, o := range f.objects[endpoint] {
				// applications are addressed by slug, everything else by pk
				if fmt.Sprint(o["pk"]) == id && endpoint != "core/applications/" || endpoint == "core/applications/" && o["slug"] == id {
					switch r.Method {
					case http.MethodGet:
						_ = json.NewEncoder(w).Encode(o)
					case http.MethodPatch:
						var patch map[string]any
						_ = json.NewDecoder(r.Body).Decode(&patch)
						for k, v := range patch {
							o[k] = v
						}
						_ = json.NewEncoder(w).Encode(o)
					case http.MethodDelete:
						f.objects[endpoint] = append(f.objects[endpoint][:i], f.objects[endpoint][i+1:]...)
						w.WriteHeader(http.StatusNoContent)
					}
					return
				}
			}
			http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
			return
		}
	}
	http.Error(w, `{"detail":"unknown endpoint"}`, http.StatusNotFound)
}

func TestEnsureOIDCIsIdempotent(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	o := OIDC{Slug: "forgejo", Title: "Forgejo", ClientID: "forgejo", ClientSecret: "s", RedirectURIs: []string{"https://git.x/cb"}}
	for i := 0; i < 2; i++ {
		if err := c.EnsureOIDC(context.Background(), o); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if n := len(api.objects["providers/oauth2/"]); n != 1 {
		t.Errorf("%d providers, want 1", n)
	}
	api.calls = nil
	if err := c.EnsureOIDC(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("unchanged client was written: %s", call)
		}
	}
	apps := api.objects["core/applications/"]
	if len(apps) != 1 || fmt.Sprint(apps[0]["provider"]) != fmt.Sprint(api.objects["providers/oauth2/"][0]["pk"]) {
		t.Errorf("applications %v", apps)
	}
	p := api.objects["providers/oauth2/"][0]
	if p["signing_key"] != "key-1" || len(p["property_mappings"].([]any)) != 3 {
		t.Errorf("provider %v", p)
	}
}

func TestProxyLifecycle(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	p := Proxy{Slug: "whoami", ExternalHost: "https://whoami.x", AuthentikURL: "https://auth.x"}
	for i := 0; i < 2; i++ {
		if err := c.EnsureProxy(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	api.calls = nil
	if err := c.EnsureProxy(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("unchanged proxy was written: %s", call)
		}
	}
	outpost := api.objects["outposts/instances/"][0]
	if providers := outpost["providers"].([]any); len(providers) != 1 {
		t.Errorf("outpost providers %v", providers)
	}
	if cfg := outpost["config"].(map[string]any); cfg["authentik_host"] != "https://auth.x" || cfg["log_level"] != "info" {
		t.Errorf("outpost config %v", cfg)
	}
	if err := c.Delete(ctx, "whoami"); err != nil {
		t.Fatal(err)
	}
	if len(api.objects["core/applications/"])+len(api.objects["providers/proxy/"]) != 0 {
		t.Error("objects left after delete")
	}
	if cfg := outpost["config"].(map[string]any); cfg["authentik_host"] != "https://auth.x" || len(outpost["providers"].([]any)) != 0 {
		t.Errorf("outpost after delete %v", outpost)
	}
}

// Regression: authentik ignores ?slug= on the application list. Ensuring a
// second app must not overwrite the first one.
func TestEnsureDoesNotOverwriteOtherApps(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	if err := c.EnsureProxy(ctx, Proxy{Slug: "whoami", ExternalHost: "https://whoami.x", AuthentikURL: "https://auth.x"}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsureOIDC(ctx, OIDC{Slug: "forgejo", ClientID: "forgejo", ClientSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	slugs := map[string]bool{}
	for _, a := range api.objects["core/applications/"] {
		slugs[fmt.Sprint(a["slug"])] = true
	}
	if !slugs["whoami"] || !slugs["forgejo"] || len(slugs) != 2 {
		t.Errorf("applications %v", api.objects["core/applications/"])
	}
}

func TestContainsIgnoresOrderAndExtraFields(t *testing.T) {
	have := map[string]any{"pk": 1, "name": "x", "property_mappings": []any{"b", "a"}, "extra": true}
	if !contains(have, map[string]any{"name": "x", "property_mappings": []any{"a", "b"}}) {
		t.Error("reordered list counted as change")
	}
	if contains(have, map[string]any{"name": "y"}) {
		t.Error("changed field not detected")
	}
	if contains(have, map[string]any{"missing": "z"}) {
		t.Error("missing field not detected")
	}
}

// Regression: the proxy provider list ignores the name filter and pages.
// A provider on a later page must be found, not created twice.
func TestFindPagesThroughUnfilteredLists(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	for _, slug := range []string{"a", "b", "c", "d"} {
		if err := c.EnsureProxy(ctx, Proxy{Slug: slug, ExternalHost: "https://" + slug + ".x", AuthentikURL: "https://auth.x"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.EnsureProxy(ctx, Proxy{Slug: "d", ExternalHost: "https://d.x", AuthentikURL: "https://auth.x"}); err != nil {
		t.Fatal(err)
	}
	if n := len(api.objects["providers/proxy/"]); n != 4 {
		t.Errorf("%d proxy providers, want 4", n)
	}
}

func TestDuplicate(t *testing.T) {
	for body, want := range map[string]bool{
		`{"username":["This field must be unique."]}`:                   true,
		`{"name":["group with this name already exists."]}`:             true,
		`{"username":["Ensure this field has no more than 150 chars"]}`: false,
	} {
		if got := (&Error{Status: 400, Body: body}).Duplicate(); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
	if (&Error{Status: 500, Body: "already exists"}).Duplicate() {
		t.Error("a server error is no duplicate")
	}
}

// Replacing the groups of an application adds the new restriction before
// the old one goes: a failure halfway never opens the application.
func TestEnsureAccessNeverOpensOnFailure(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/groups/"] = []map[string]any{{"pk": "g-staff", "name": "staff"}, {"pk": "g-finance", "name": "finance"}}
	api.objects["core/applications/"] = []map[string]any{{"pk": "app-1", "slug": "notes"}}
	api.objects["policies/bindings/"] = []map[string]any{{"pk": "b-1", "target": "app-1", "group": "g-staff"}}
	failCreate := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failCreate && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "policies/bindings/") {
			http.Error(w, `{"detail":"boom"}`, http.StatusInternalServerError)
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	bound := func() string { return bindingsOf(api) }

	if err := c.EnsureAccess(context.Background(), "notes", []string{"finance"}, ""); err == nil {
		t.Fatal("failed binding not reported")
	}
	if got := bound(); got != "group=g-staff" {
		t.Errorf("after a failed change the app is restricted to %s, want the old group", got)
	}
	failCreate = false
	if err := c.EnsureAccess(context.Background(), "notes", []string{"finance"}, ""); err != nil {
		t.Fatal(err)
	}
	// The deny binding keeps the app closed when authentik deletes the
	// group binding along with the group.
	if got := bound(); got != "deny;group=g-finance" {
		t.Errorf("bindings %s, want finance and the deny policy", got)
	}
	if err := c.EnsureAccess(context.Background(), "notes", nil, ""); err != nil || bound() != "" {
		t.Errorf("opening the app: %v, bindings %s", err, bound())
	}
}

// bindingsOf lists the bindings of the fake identity, sorted, the deny
// policy as "deny".
func bindingsOf(api *fakeAPI) string {
	var out []string
	for _, b := range api.objects["policies/bindings/"] {
		switch {
		case b["group"] != nil:
			out = append(out, fmt.Sprintf("group=%v", b["group"]))
		case b["user"] != nil:
			out = append(out, fmt.Sprintf("user=%v", b["user"]))
		case b["policy"] != nil:
			name := ""
			for _, p := range api.objects["policies/expression/"] {
				if fmt.Sprint(p["pk"]) == fmt.Sprint(b["policy"]) && p["expression"] == "return False" {
					name = "deny"
				}
			}
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ";")
}

// A personal app opens to its owner alone; an owner the identity does not
// know leaves the bindings as they were, never open (E-189).
func TestEnsureAccessOwner(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 7, "username": "ada"}}
	api.objects["core/groups/"] = []map[string]any{{"pk": "g-staff", "name": "staff"}}
	api.objects["core/applications/"] = []map[string]any{{"pk": "app-1", "slug": "notes"}}
	api.objects["policies/bindings/"] = []map[string]any{{"pk": "b-1", "target": "app-1", "group": "g-staff"}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	bindings := func() string { return bindingsOf(api) }
	if err := c.EnsureAccess(context.Background(), "notes", nil, "eve"); err == nil || bindings() != "group=g-staff" {
		t.Fatalf("unknown owner: %v, bindings %s", err, bindings())
	}
	if err := c.EnsureAccess(context.Background(), "notes", []string{"staff"}, "ada"); err != nil {
		t.Fatal(err)
	}
	if got := bindings(); got != "deny;user=7" {
		t.Errorf("bindings %s, want the owner alone", got)
	}
	if err := c.EnsureAccess(context.Background(), "notes", nil, "ada"); err != nil || bindings() != "deny;user=7" {
		t.Errorf("again: %v, bindings %s", err, bindings())
	}
	// A policy an admin bound stays.
	api.objects["policies/bindings/"] = append(api.objects["policies/bindings/"], map[string]any{"pk": "b-9", "target": "app-1", "policy": "p-office-hours"})
	if err := c.EnsureAccess(context.Background(), "notes", nil, ""); err != nil || len(api.objects["policies/bindings/"]) != 1 {
		t.Errorf("opened: %v, bindings %v", err, api.objects["policies/bindings/"])
	}
}

// A public client (the console) has no secret and only the code grant.
func TestEnsureOIDCPublic(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	if err := c.EnsureOIDC(context.Background(), OIDC{Slug: "cell-console", ClientID: "cell-console", RedirectURIs: []string{"https://console.x/"}, Public: true}); err != nil {
		t.Fatal(err)
	}
	p := api.objects["providers/oauth2/"][0]
	if _, ok := p["client_secret"]; ok || p["client_type"] != "public" || fmt.Sprint(p["grant_types"]) != "[authorization_code]" {
		t.Errorf("provider %v", p)
	}
}

// Membership changes go user by user, so nobody else in the group is
// touched by a save.
func TestChangeGroupMembers(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 1, "username": "alice"}, {"pk": 2, "username": "bob"}, {"pk": 3, "username": "carol"}}
	group := map[string]any{"pk": "g-1", "name": "finance", "users_obj": []any{map[string]any{"username": "alice"}, map[string]any{"username": "bob"}}}
	api.objects["core/groups/"] = []map[string]any{group}
	var ops []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if op, ok := strings.CutPrefix(r.URL.Path, "/api/v3/core/groups/g-1/"); ok && r.Method == http.MethodPost {
			var body struct{ PK int }
			_ = json.NewDecoder(r.Body).Decode(&body)
			ops = append(ops, fmt.Sprint(op, body.PK))
			name := map[int]string{1: "alice", 2: "bob", 3: "carol"}[body.PK]
			users := group["users_obj"].([]any)
			kept := []any{}
			for _, u := range users {
				if u.(map[string]any)["username"] != name {
					kept = append(kept, u)
				}
			}
			if op == "add_user/" {
				kept = append(kept, map[string]any{"username": name})
			}
			group["users_obj"] = kept
			w.WriteHeader(http.StatusNoContent)
			return
		}
		q := r.URL.Query()
		q.Del("include_users")
		r.URL.RawQuery = q.Encode()
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	g, err := c.ChangeGroupMembers(context.Background(), "finance", []string{"carol"}, []string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(g.Members) != "[bob carol]" {
		t.Errorf("members %v", g.Members)
	}
	if len(ops) != 2 {
		t.Errorf("calls %v, want one per changed user", ops)
	}
	if _, err := c.ChangeGroupMembers(context.Background(), "nope", []string{"carol"}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing group: %v", err)
	}
}

// The gateway's client gets short-lived tokens and inherited groups; a
// provider made before that (a live cell after an installer rerun) is
// changed to match, and the API's client keeps authentik's defaults.
func TestEnsureAPIClientTokenValidity(t *testing.T) {
	api := newFakeAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	if err := c.EnsureAPIClient(ctx, "cell-api", "Platform API", "", false); err != nil {
		t.Fatal(err)
	}
	api.objects["providers/oauth2/"] = append(api.objects["providers/oauth2/"], map[string]any{
		"pk": 1, "name": "cell-mcp", "access_token_validity": "hours=1"})
	if err := c.EnsureAPIClient(ctx, "cell-mcp", "MCP gateway", "minutes=5", true); err != nil {
		t.Fatal(err)
	}
	got, mappings := map[string]any{}, map[string]string{}
	for _, p := range api.objects["providers/oauth2/"] {
		got[fmt.Sprint(p["name"])] = p["access_token_validity"]
		mappings[fmt.Sprint(p["name"])] = fmt.Sprint(p["property_mappings"])
	}
	if got["cell-mcp"] != "minutes=5" || got["cell-api"] != nil || len(got) != 2 {
		t.Errorf("token validity per provider: %v", got)
	}
	var all map[string]any
	for _, m := range api.objects["propertymappings/provider/scope/"] {
		if m["name"] == allGroupsMapping {
			all = m
		}
	}
	if all == nil || all["scope_name"] != "profile" || !strings.Contains(fmt.Sprint(all["expression"]), "all_groups()") ||
		mappings["cell-api"] != "[map-openid map-email map-profile]" || mappings["cell-mcp"] != fmt.Sprintf("[map-openid map-email %v map-offline_access]", all["pk"]) {
		t.Errorf("groups per provider: %v, mapping %v", mappings, all)
	}
	// Assistants sign in to the gateway's client only.
	for _, p := range api.objects["providers/oauth2/"] {
		grants, flow, uris := fmt.Sprint(p["grant_types"]), p["authorization_flow"], fmt.Sprint(p["redirect_uris"])
		if p["name"] == "cell-mcp" && (grants != "[client_credentials authorization_code refresh_token]" || flow != "flow-consent" ||
			p["refresh_token_validity"] != "days=30" || !strings.Contains(uris, "https://claude.ai/api/mcp/auth_callback")) ||
			p["name"] == "cell-api" && (grants != "[client_credentials]" || uris != "[]") {
			t.Errorf("provider %v: grants %s flow %v redirects %s", p["name"], grants, flow, uris)
		}
	}
}

// The loopback redirect lets in the person's own device on any port and
// nothing that only starts like it.
func TestLoopbackRedirect(t *testing.T) {
	re := regexp.MustCompile(loopbackRedirect)
	for uri, want := range map[string]bool{
		"http://localhost:33418/callback":       true,
		"http://127.0.0.1:6274/oauth/callback":  true,
		"http://[::1]:8080/cb?x=1":              true,
		"http://localhost/":                     true,
		"http://localhost":                      true,
		"http://localhost.evil.example/":        false,
		"http://localhost:1@evil.example/":      false,
		"http://127.0.0.1.evil.example/":        false,
		"http://localhost@evil.example/":        false,
		"https://evil.example/http://localhost": false,
		"http://evil.example/?http://localhost": false,
		"http://localhost:80/cb#frag":           false,
		"http://localhost:123456/":              false,
	} {
		if got := re.MatchString(uri); got != want {
			t.Errorf("%s: allowed %v, want %v", uri, got, want)
		}
	}
}

var slug = regexp.MustCompile(`^[-a-zA-Z0-9_]+$`)

// authentik makes a token that a caller without superuser rights creates
// its own, whatever user the request names. Such a token is deleted and
// never handed out; one of the named user is. Its identifier is a slug, as
// authentik wants, also for an agent's account with a dot.
func TestCreateAppPasswordChecksOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner any // nil: the user the request names
	}{{"named user", nil}, {"caller instead", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI()
			api.objects["core/users/"] = []map[string]any{{"pk": 7, "username": "platform"}, {"pk": 9, "username": "cell-agent-ops.u-1"}}
			tokens := map[string]map[string]any{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rest, ok := strings.CutPrefix(r.URL.Path, "/api/v3/core/tokens/")
				if !ok {
					api.ServeHTTP(w, r)
					return
				}
				id, view := strings.CutSuffix(strings.Trim(rest, "/"), "/view_key")
				switch {
				case r.Method == http.MethodPost && id == "":
					var tok map[string]any
					_ = json.NewDecoder(r.Body).Decode(&tok)
					if !slug.MatchString(fmt.Sprint(tok["identifier"])) {
						http.Error(w, `{"identifier":["Enter a valid slug"]}`, http.StatusBadRequest)
						return
					}
					if tc.owner != nil {
						tok["user"] = tc.owner
					}
					tokens[fmt.Sprint(tok["identifier"])] = tok
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(tok)
				case tokens[id] == nil:
					http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
				case r.Method == http.MethodGet && view:
					_ = json.NewEncoder(w).Encode(map[string]string{"key": "secret-" + id})
				case r.Method == http.MethodGet:
					_ = json.NewEncoder(w).Encode(tokens[id])
				case r.Method == http.MethodDelete:
					delete(tokens, id)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
			key, err := c.CreateAppPassword(context.Background(), "cell-agent-ops.u-1")
			if tc.owner == nil {
				if err != nil || !strings.HasPrefix(key, "secret-cell-api-cell-agent-ops-u-1-") || len(tokens) != 1 {
					t.Fatalf("key %q, err %v, tokens %v", key, err, tokens)
				}
				return
			}
			if err == nil || key != "" || !strings.Contains(err.Error(), "belongs to user 7") {
				t.Fatalf("key %q, err %v: want an error and no key", key, err)
			}
			if len(tokens) != 0 {
				t.Errorf("tokens left %v, want the wrong one deleted", tokens)
			}
		})
	}
}

// Revoking deletes the user's app passwords only, even from a server that
// ignores the filters.
func TestRevokeAppPasswords(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 9, "username": "alice"}, {"pk": 10, "username": "bob"}}
	tokens := map[string]map[string]any{
		"a1": {"identifier": "a1", "user": 9, "intent": "app_password"},
		"a2": {"identifier": "a2", "user": 9, "intent": "app_password"},
		"a3": {"identifier": "a3", "user": 9, "intent": "recovery"},
		"b1": {"identifier": "b1", "user": 10, "intent": "app_password"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/api/v3/core/tokens/")
		switch {
		case !ok:
			api.ServeHTTP(w, r)
		case id == "" && r.Method == http.MethodGet:
			var all []map[string]any
			for _, k := range slices.Sorted(maps.Keys(tokens)) {
				all = append(all, tokens[k])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": all, "pagination": map[string]any{"next": 0}})
		case r.Method == http.MethodDelete:
			delete(tokens, strings.TrimSuffix(id, "/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, `{"detail":"unexpected"}`, http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	if err := c.RevokeAppPasswords(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
	if left := slices.Sorted(maps.Keys(tokens)); !slices.Equal(left, []string{"a3", "b1"}) {
		t.Errorf("tokens left %v, want a3 and b1", left)
	}
}

// The platform's own account is hidden: not listed, no app password, no
// group change through the API.
func TestPlatformAccountHidden(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 7, "username": PlatformAccount}, {"pk": 9, "uid": "u9", "username": "alice", "type": "service_account", "groups_obj": []any{map[string]any{"name": "finance"}, map[string]any{"name": "authentik Admins"}}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		q.Del("include_users")
		r.URL.RawQuery = q.Encode()
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	users, err := c.ListUsers(ctx)
	if err != nil || len(users) != 1 || users[0].Username != "alice" || users[0].UID != "u9" || !users[0].Machine || len(users[0].Groups) != 1 || users[0].Groups[0] != "finance" {
		t.Errorf("users %v, err %v", users, err)
	}
	if _, err := c.CreateAppPassword(ctx, PlatformAccount); !errors.Is(err, ErrNotFound) {
		t.Errorf("app password for the platform account: %v", err)
	}
	api.objects["core/groups/"] = []map[string]any{{"pk": "g-1", "name": "finance"}, {"pk": "g-2", "name": PlatformAccount}, {"pk": "g-3", "name": "authentik Read-only"}}
	if _, err := c.ChangeGroupMembers(ctx, "finance", []string{PlatformAccount}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("adding the platform account to a group: %v", err)
	}
	// Its superuser group and authentik's built-in groups: not listed,
	// nobody joins them, no new group takes their names.
	if groups, err := c.ListGroups(ctx); err != nil || len(groups) != 1 || groups[0].Name != "finance" {
		t.Errorf("groups %v, err %v", groups, err)
	}
	if _, err := c.CreateGroup(ctx, Group{Name: " authentik custom "}); !errors.Is(err, ErrReserved) {
		t.Errorf("a reserved name behind spaces: %v", err)
	}
	if _, err := c.CreateGroup(ctx, Group{Name: "\u001cauthentik custom"}); !errors.Is(err, ErrInvalidName) {
		t.Errorf("a reserved name behind a control character: %v", err)
	}
	for _, g := range []string{PlatformAccount, "authentik Read-only"} {
		if _, err := c.ChangeGroupMembers(ctx, g, []string{"alice"}, nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("joining %s: %v", g, err)
		}
		if _, err := c.CreateGroup(ctx, Group{Name: g}); !errors.Is(err, ErrReserved) {
			t.Errorf("a new group %s: %v", g, err)
		}
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call, "POST core/tokens/") || strings.HasPrefix(call, "POST core/groups/g-") {
			t.Errorf("call reached authentik: %s", call)
		}
	}
}

// Superuser rights stay in authentik: no app password for a superuser, no
// member change in a group that makes its members superusers, itself or
// through a parent, and nothing of it reaches authentik.
func TestSuperuserRightsStayInAuthentik(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 1, "username": "root", "is_superuser": true}, {"pk": 9, "username": "alice"}}
	api.objects["core/groups/"] = []map[string]any{
		{"pk": "g-admins", "name": "admins", "is_superuser": true, "parents": []any{}},
		{"pk": "g-child", "name": "child", "parents": []any{"g-admins"}},
		{"pk": "g-grand", "name": "grand", "parents": []any{"g-other", "g-child"}},
		{"pk": "g-other", "name": "other", "parents": []any{}},
		{"pk": "g-orphan", "name": "orphan", "parents": []any{"g-gone"}},
	}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	if _, err := c.CreateAppPassword(ctx, "root"); !errors.Is(err, ErrSuperuser) {
		t.Errorf("app password for a superuser: %v", err)
	}
	for _, g := range []string{"admins", "child", "grand", "orphan"} {
		if _, err := c.ChangeGroupMembers(ctx, g, []string{"alice"}, nil); !errors.Is(err, ErrSuperuser) {
			t.Errorf("joining %s: %v", g, err)
		}
		if _, err := c.SetGroupMembers(ctx, g, []string{"alice"}); !errors.Is(err, ErrSuperuser) {
			t.Errorf("setting the members of %s: %v", g, err)
		}
		if _, err := c.CreateUser(ctx, User{Username: "mallory", Name: "M", Groups: []string{g}}, ""); !errors.Is(err, ErrSuperuser) {
			t.Errorf("a new user in %s: %v", g, err)
		}
	}
	if _, err := c.ChangeGroupMembers(ctx, "admins", nil, []string{"root"}); !errors.Is(err, ErrSuperuser) {
		t.Errorf("leaving admins: %v", err)
	}
	if su, err := c.grantsSuperuser(ctx, api.objects["core/groups/"][3]); su || err != nil {
		t.Errorf("a group without superuser parents: %v %v", su, err)
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("call reached authentik: %s", call)
		}
	}
}

// A new invite ends the last one: authentik reissues a recovery token with
// its old key, so the client deletes it first. A link on the wrong host is
// refused without the link in the error.
func TestInviteReplacesTheLastLink(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{{"pk": 1, "uid": "u1", "username": "alice", "type": "internal", "is_active": true}}
	api.objects["flows/instances/"] = append(api.objects["flows/instances/"], map[string]any{"pk": "flow-invite", "slug": InviteFlow})
	api.objects["core/brands/"] = []map[string]any{{"pk": "b-1", "brand_uuid": "b-1", "default": true}}
	api.objects["stages/email/"] = []map[string]any{}
	tokens := map[string]string{} // identifier -> key, like authentik's update_or_create
	n, host := 0, ""
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if id, ok := strings.CutPrefix(r.URL.Path, "/api/v3/core/tokens/"); ok && r.Method == http.MethodDelete {
			id = strings.TrimSuffix(id, "/")
			if _, ok := tokens[id]; !ok {
				http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
				return
			}
			delete(tokens, id)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond) // room for a second invite to interleave
			mu.Lock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/api/v3/core/users/1/recovery/" && r.Method == http.MethodPost {
			if _, ok := tokens["u1-password-reset"]; !ok {
				n++
				tokens["u1-password-reset"] = fmt.Sprint("key", n)
			}
			h := host
			if h == "" {
				h = r.Host
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"link": "https://" + h + "/if/flow/cell-invite/?flow_token=" + tokens["u1-password-reset"]})
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client(), PublicURL: "https://auth.example.test"}
	first, err := c.InviteUser(context.Background(), "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.InviteUser(context.Background(), "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if first.Link == second.Link || len(tokens) != 1 {
		t.Errorf("links %q and %q, tokens %v: the second invite must replace the first", first.Link, second.Link, tokens)
	}
	if api.objects["core/brands/"][0]["flow_recovery"] != "flow-invite" {
		t.Errorf("brand recovery flow %v", api.objects["core/brands/"][0]["flow_recovery"])
	}
	// Two API processes at once (two clients, delete, delete, issue,
	// issue): the earlier link is dead and both get the one live link.
	old := tokens["u1-password-reset"]
	other := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client(), PublicURL: c.PublicURL}
	var wg sync.WaitGroup
	links := make([]string, 2)
	for i, cl := range []*Client{c, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inv, err := cl.InviteUser(context.Background(), "alice", time.Hour)
			if err != nil {
				t.Error(err)
			}
			links[i] = inv.Link
		}()
	}
	wg.Wait()
	live := tokens["u1-password-reset"]
	if len(tokens) != 1 || live == old || !strings.HasSuffix(links[0], "="+live) || !strings.HasSuffix(links[1], "="+live) {
		t.Errorf("old key %s, tokens %v, links %v: want one new token in both links", old, tokens, links)
	}
	host = "elsewhere.example.test"
	_, err = c.InviteUser(context.Background(), "alice", time.Hour)
	if err == nil || strings.Contains(err.Error(), "flow_token") || strings.Contains(err.Error(), "key") {
		t.Errorf("wrong host: %v", err)
	}
}

// Only people are removed: no superuser, no service account, no hidden
// account reaches a DELETE.
// Deleting an Agent deletes its machine account (E-97), never a person's.
func TestRemoveServiceAccount(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{
		{"pk": 2, "username": "cell-agent-ops.u1", "type": "service_account"},
		{"pk": 7, "username": PlatformAccount, "type": "service_account"},
		{"pk": 9, "username": "alice", "type": "internal"},
	}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	for _, name := range []string{"alice", PlatformAccount} {
		if err := c.RemoveServiceAccount(ctx, name); err == nil {
			t.Errorf("removed %s", name)
		}
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call, "DELETE ") {
			t.Errorf("call reached authentik: %s", call)
		}
	}
	for range 2 { // the second time it is gone already
		if err := c.RemoveServiceAccount(ctx, "cell-agent-ops.u1"); err != nil {
			t.Fatal(err)
		}
	}
	if u, _ := c.find(ctx, "core/users/", url.Values{"username": {"cell-agent-ops.u1"}}); u != nil {
		t.Errorf("account is still there: %v", u)
	}
}

func TestRemoveUser(t *testing.T) {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{
		{"pk": 1, "username": "root", "is_superuser": true},
		{"pk": 2, "username": "cell-agent-ops", "type": "service_account"},
		{"pk": 7, "username": PlatformAccount, "is_superuser": true},
		{"pk": 9, "username": "alice", "type": "internal"},
	}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	for name, want := range map[string]error{"root": ErrSuperuser, "cell-agent-ops": ErrServiceAccount, PlatformAccount: ErrNotFound, "bob": ErrNotFound} {
		if err := c.RemoveUser(ctx, name); !errors.Is(err, want) {
			t.Errorf("removing %s: %v, want %v", name, err, want)
		}
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call, "DELETE ") {
			t.Errorf("call reached authentik: %s", call)
		}
	}
	if err := c.RemoveUser(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if u, _ := c.find(ctx, "core/users/", url.Values{"username": {"alice"}}); u != nil {
		t.Errorf("alice is still there: %v", u)
	}
}

// LastUse is the newest sign-in event of the user to the application; a
// list that ignored its filters is an error, never "not used".
func TestLastUse(t *testing.T) {
	at := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	var events []map[string]any
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/core/applications/notes/":
			_ = json.NewEncoder(w).Encode(map[string]any{"pk": "0b5e-41aa", "slug": "notes"})
		case "/api/v3/core/applications/gone/":
			http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
		case "/api/v3/events/events/":
			query = r.URL.Query()
			_ = json.NewEncoder(w).Encode(map[string]any{"results": events})
		default:
			http.Error(w, `{"detail":"unexpected"}`, http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()

	if got, err := c.LastUse(ctx, "notes", "ada"); err != nil || !got.IsZero() {
		t.Fatalf("no events: %v %v", got, err)
	}
	if query.Get("action") != "authorize_application" || query.Get("username") != "ada" || query.Get("context_authorized_app") != "0b5e41aa" || query.Get("ordering") != "-created" {
		t.Errorf("query %v", query)
	}
	events = []map[string]any{{"created": at.Format(time.RFC3339), "user": map[string]any{"username": "ada"},
		"context": map[string]any{"authorized_application": map[string]any{"pk": "0b5e41aa"}}}}
	if got, err := c.LastUse(ctx, "notes", "ada"); err != nil || !got.Equal(at) {
		t.Errorf("sign-in: %v %v", got, err)
	}
	events[0]["user"] = map[string]any{"username": "bob"}
	if _, err := c.LastUse(ctx, "notes", "ada"); err == nil {
		t.Error("an unfiltered list counts")
	}
	if got, err := c.LastUse(ctx, "gone", "ada"); err != nil || !got.IsZero() {
		t.Errorf("missing application: %v %v", got, err)
	}
}
