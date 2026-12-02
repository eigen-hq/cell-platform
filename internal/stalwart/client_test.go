package stalwart

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The server's answers become the adapter's errors: a taken name, an
// unknown object, a certificate whose files are not there yet.
func TestErrors(t *testing.T) {
	answers := map[string]string{
		"x:Domain/get":      `{"list":[{"id":"b","name":"example.org"}]}`,
		"x:Account/get":     `{"list":[{"id":"a1","@type":"User","name":"jane","domainId":"b","externalId":"u1","credentials":{"0":{"credentialId":"c1","@type":"AppPassword"}}}]}`,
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
	if l, err := c.List(ctx); err != nil || len(l) != 1 || l[0].Owner != "u1" {
		t.Errorf("owner: %v %v", l, err)
	}
	if err := c.RemovePassword(ctx, "jane", "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown password: %v", err)
	}
	if err := c.RevokePasswords(ctx, "nobody"); err != nil {
		t.Errorf("revoke without mailbox: %v", err)
	}
	if err := c.RevokePasswords(ctx, "jane"); err == nil {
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
		"Domain":          {{"id": "b", "name": "example.org"}},
		"DkimSignature":   {{"domainId": "b", "selector": selector}},
		"NetworkListener": {{"name": Internal}},
		"Certificate":     {{"id": "c", "certificate": map[string]any{"filePath": tlsCert}}},
		"SystemSettings":  {{"defaultHostname": "mail.example.org", "defaultDomainId": "b", "defaultCertificateId": "c"}},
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
		var args struct{ Create, Update map[string]map[string]any }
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
