package stalwart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The server's answers become the adapter's errors: a taken name, an
// unknown object, a certificate whose files are not there yet.
func TestErrors(t *testing.T) {
	answers := map[string]string{
		"x:Domain/get":      `{"list":[{"id":"b","name":"example.org"}]}`,
		"x:Account/get":     `{"list":[{"id":"a1","@type":"User","name":"jane","domainId":"b","credentials":{"0":{"credentialId":"c1","@type":"AppPassword"}}}]}`,
		"x:Account/set":     `{"notCreated":{"n":{"type":"primaryKeyViolation"}}}`,
		"x:Certificate/get": `{"list":[]}`,
		"x:Certificate/set": `{"notCreated":{"n":{"type":"invalidProperties","description":"Failed to read secret from file '/etc/stalwart-tls/tls.crt': No such file or directory (os error 2)"}}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "admin" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct{ MethodCalls [][3]json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var method string
		_ = json.Unmarshal(req.MethodCalls[0][0], &method)
		answer, ok := answers[method]
		if !ok {
			method, answer = "error", `{"type":"unknownMethod"}`
		}
		_, _ = w.Write([]byte(`{"methodResponses":[["` + method + `",` + answer + `,"0"]]}`))
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client()}
	ctx := context.Background()

	if _, err := c.Create(ctx, "jane", "Jane"); !errors.Is(err, ErrExists) {
		t.Errorf("create taken: %v", err)
	}
	if l, err := c.List(ctx); err != nil || len(l) != 1 || l[0].Name != "jane" {
		t.Errorf("list: %v %v", l, err)
	}
	if err := c.RemovePassword(ctx, "jane", "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown password: %v", err)
	}
	if err := c.RevokePasswords(ctx, "nobody")["nobody"]; err != nil {
		t.Errorf("revoke without mailbox: %v", err)
	}
	if err := c.RevokePasswords(ctx, "jane")["jane"]; err == nil {
		t.Error("unknown method: no error")
	}
	if _, err := c.certificate(ctx); !errors.Is(err, ErrNoCertificate) {
		t.Errorf("certificate files missing: %v", err)
	}
	c.Password = "wrong"
	if _, err := c.List(ctx); err == nil {
		t.Error("wrong password: no error")
	}
}

// settled are the server's objects once setup for example.org is done.
func settled(t *testing.T) map[string][]map[string]any {
	objects := map[string][]map[string]any{
		"Domain":              {{"id": "b", "name": "example.org"}},
		"DkimSignature":       {{"domainId": "b", "selector": selector}},
		"NetworkListener":     {{"name": Internal}, {"name": Apps}},
		"MtaRoute":            {{"id": "m", "name": "mx", "@type": "Mx"}},
		"MtaOutboundStrategy": {{"route": strategy(false)}},
		"SieveSystemScript":   {{"id": "s", "name": appFromScript, "contents": appFromSieve, "isActive": true}},
		"Certificate":         {{"id": "c", "certificate": map[string]any{"filePath": tlsCert}}},
		"SystemSettings":      {{"defaultHostname": "mail.example.org", "defaultDomainId": "b", "defaultCertificateId": "c"}},
	}
	for _, r := range rules {
		var v any
		if err := json.Unmarshal([]byte(r.value), &v); err != nil {
			t.Fatal(err)
		}
		if objects[r.typ] == nil {
			objects[r.typ] = []map[string]any{{}}
		}
		objects[r.typ][0][r.prop] = v
	}
	return objects
}

// fakeServer answers get and update on objects (by id, or the first for a
// singleton); reload says whether a settings reload works.
func fakeServer(objects map[string][]map[string]any, reload func() bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ MethodCalls [][3]json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var method string
		var args struct {
			Create, Update map[string]map[string]any
			Destroy        []string
		}
		_ = json.Unmarshal(req.MethodCalls[0][0], &method)
		_ = json.Unmarshal(req.MethodCalls[0][1], &args)
		typ, op, _ := strings.Cut(strings.TrimPrefix(method, "x:"), "/")
		answer := map[string]any{}
		switch {
		case op == "get":
			answer["list"] = objects[typ]
		case typ == "Action" && args.Create["a"]["@type"] == "ReloadSettings":
			if !reload() {
				answer["notCreated"] = map[string]any{"a": map[string]any{"type": "serverFail"}}
			}
		case args.Create != nil:
			created := map[string]any{}
			for k, o := range args.Create {
				o["id"] = fmt.Sprintf("%s%d", typ, len(objects[typ]))
				objects[typ] = append(objects[typ], o)
				created[k] = map[string]any{"id": o["id"]}
			}
			answer["created"] = created
		case args.Destroy != nil:
			objects[typ] = slices.DeleteFunc(objects[typ], func(o map[string]any) bool { id, _ := o["id"].(string); return slices.Contains(args.Destroy, id) })
		case args.Update != nil:
			for id, patch := range args.Update {
				for _, o := range objects[typ] {
					if id == "singleton" || o["id"] == id {
						maps.Copy(o, patch)
						break
					}
				}
			}
		}
		out, _ := json.Marshal(map[string]any{"methodResponses": []any{[]any{method, answer, "0"}}})
		_, _ = w.Write(out)
	}))
}

// A cell that moved to another domain renames its one mail domain, so the
// mailboxes on it follow instead of staying behind on a second domain.
func TestSetupRenamesMovedDomain(t *testing.T) {
	objects := settled(t)
	objects["Domain"][0]["name"] = "old.example.org"
	srv := fakeServer(objects, func() bool { return true })
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client()}
	if err := c.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := objects["Domain"]; len(d) != 1 || d[0]["id"] != "b" || d[0]["name"] != "example.org" {
		t.Errorf("domains %v, want b renamed to example.org", d)
	}
}

// A mail domain of the company's own takes over the one mail domain, and
// the server keeps its name on the cell domain (E-340).
func TestSetupTakesOwnMailDomain(t *testing.T) {
	objects := settled(t)
	srv := fakeServer(objects, func() bool { return true })
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", Host: "mail.example.org", HTTP: srv.Client()}
	c.SetDomain("example.com")
	if err := c.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := objects["Domain"]; len(d) != 1 || d[0]["id"] != "b" || d[0]["name"] != "example.com" {
		t.Errorf("domains %v, want b renamed to example.com", d)
	}
	if h := objects["SystemSettings"][0]["defaultHostname"]; h != "mail.example.org" {
		t.Errorf("host name %v, want it on the cell domain", h)
	}
}

// Apps' mail goes to the admin's relay while there is one, a new password
// changes the route although the server shows it masked, and once the
// relay is gone the receivers get it again (E-341).
func TestSetupRelay(t *testing.T) {
	objects := settled(t)
	reloads := 0
	srv := fakeServer(objects, func() bool { reloads++; return true })
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client(), settled: true}
	ctx := context.Background()
	route := func() map[string]any {
		for _, r := range objects["MtaRoute"] {
			if r["name"] == relayRoute {
				return r
			}
		}
		return nil
	}
	c.SetRelay(&Relay{Host: "smtp.example.net", Port: 465, Username: "cell", Password: "a", TLS: true})
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	r := route()
	if r == nil || r["host"] != "smtp.example.net" || !sameJSON(r["auth"], map[string]any{"@type": "Basic", "username": "cell", "secret": map[string]any{"@type": "Value", "secret": "a"}}) ||
		!sameJSON(objects["MtaOutboundStrategy"][0]["route"], strategy(true)) || reloads != 1 {
		t.Fatalf("relay: %v %v, %d reloads", r, objects["MtaOutboundStrategy"], reloads)
	}
	if err := c.Setup(ctx); err != nil || reloads != 1 {
		t.Errorf("unchanged: %v, %d reloads", err, reloads)
	}
	desc := route()["description"]
	c.SetRelay(&Relay{Host: "smtp.example.net", Port: 465, Username: "cell", Password: "b", TLS: true})
	if err := c.Setup(ctx); err != nil || reloads != 2 || route()["description"] == desc {
		t.Errorf("new password: %v, %d reloads, %v", err, reloads, route())
	}
	c.SetRelay(nil)
	if err := c.Setup(ctx); err != nil || route() != nil || !sameJSON(objects["MtaOutboundStrategy"][0]["route"], strategy(false)) || len(objects["MtaRoute"]) != 1 {
		t.Errorf("no relay: %v %v %v", err, objects["MtaRoute"], objects["MtaOutboundStrategy"])
	}
}

// A settings reload that failed stays owed: the next pass makes it although
// the stored settings match by then, and a pass after it makes none.
func TestSetupReloadsUntilDone(t *testing.T) {
	objects := settled(t)
	objects["MtaStageAuth"][0]["require"] = "false" // until the first pass
	reloads := 0
	srv := fakeServer(objects, func() bool { reloads++; return reloads != 1 })
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client()}
	ctx := context.Background()

	if err := c.Setup(ctx); err == nil {
		t.Fatal("failed reload: no error")
	}
	for range 2 {
		if err := c.Setup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if reloads != 2 {
		t.Errorf("%d settings reloads, want the failed one and its retry", reloads)
	}
}

// A mailbox the lookup after its creation cannot find goes again, so no
// mailbox stays that the API never noted.
func TestCreateUndoesUnseenMailbox(t *testing.T) {
	var destroyed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ MethodCalls [][3]json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var method string
		var args struct {
			Destroy []string
		}
		_ = json.Unmarshal(req.MethodCalls[0][0], &method)
		_ = json.Unmarshal(req.MethodCalls[0][1], &args)
		answer := map[string]any{}
		switch method {
		case "x:Domain/get":
			answer["list"] = []any{map[string]any{"id": "b", "name": "example.org"}}
		case "x:Account/get":
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		case "x:Account/set":
			destroyed = append(destroyed, args.Destroy...)
			answer["created"] = map[string]any{"n": map[string]any{"id": "a9"}}
		}
		out, _ := json.Marshal(map[string]any{"methodResponses": []any{[]any{method, answer, "0"}}})
		_, _ = w.Write(out)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client()}
	if _, err := c.Create(context.Background(), "jane", "Jane"); err == nil {
		t.Fatal("create without a lookup: no error")
	}
	if !slices.Equal(destroyed, []string{"a9"}) {
		t.Errorf("destroyed %v, want the new a9", destroyed)
	}
}

// RevokePasswords reads the accounts once for all names and revokes at
// most revokeAtOnce mailboxes at a time; one that does not answer holds up
// neither the others nor the call past its time, and as many that do not
// answer as it has slots keep no other mailbox waiting call after call.
func TestRevokeMany(t *testing.T) {
	names := []string{"bob", "carol", "dave", "erin", "frank", "gina"}
	var list []string
	for i, n := range names {
		list = append(list, fmt.Sprintf(`{"id":"a%d","@type":"User","name":%q,"domainId":"b","credentials":{"0":{"credentialId":"c%d","@type":"AppPassword"}}}`, i, n, i))
	}
	var gets, now, most atomic.Int32
	var mu sync.Mutex
	revoked := map[string]bool{}
	// bob's mailbox does not answer.
	silent := map[string]bool{"a0": true}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ MethodCalls [][3]json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var method string
		_ = json.Unmarshal(req.MethodCalls[0][0], &method)
		answer := `{}`
		switch method {
		case "x:Domain/get":
			answer = `{"list":[{"id":"b","name":"example.org"}]}`
		case "x:Account/get":
			gets.Add(1)
			answer = `{"list":[` + strings.Join(list, ",") + `]}`
		case "x:AppPassword/set":
			var args struct {
				AccountID string `json:"accountId"`
			}
			_ = json.Unmarshal(req.MethodCalls[0][1], &args)
			n := now.Add(1)
			defer now.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			mu.Lock()
			quiet := silent[args.AccountID]
			mu.Unlock()
			if quiet {
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			revoked[args.AccountID] = true
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"methodResponses":[["` + method + `",` + answer + `,"0"]]}`))
	}))
	defer srv.Close()
	defer close(release)
	c := &Client{URL: srv.URL, Password: "pw", Domain: "example.org", HTTP: srv.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	failed := c.RevokePasswords(ctx, append(names, "nobody")...)
	if len(failed) != 1 || failed["bob"] == nil {
		t.Errorf("not revoked: %v", failed)
	}
	mu.Lock()
	if len(revoked) != len(names)-1 {
		t.Errorf("revoked %d of the %d that answer", len(revoked), len(names)-1)
	}
	mu.Unlock()
	if n := gets.Load(); n != 1 {
		t.Errorf("the accounts read %d times", n)
	}
	if n := most.Load(); n > revokeAtOnce {
		t.Errorf("%d revocations at once", n)
	}

	// The first revokeAtOnce mailboxes do not answer: frank and gina still
	// get revoked within a few calls.
	mu.Lock()
	clear(revoked)
	for i := range revokeAtOnce {
		silent[fmt.Sprintf("a%d", i)] = true
	}
	mu.Unlock()
	for range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		c.RevokePasswords(ctx, names...)
		cancel()
		mu.Lock()
		done := revoked["a4"] && revoked["a5"]
		mu.Unlock()
		if done {
			return
		}
	}
	mu.Lock()
	defer mu.Unlock()
	t.Errorf("behind %d mailboxes that do not answer, revoked only %v", revokeAtOnce, revoked)
}
