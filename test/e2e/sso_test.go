//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// testCell bundles what the e2e tests need to talk to the local cell.
type testCell struct {
	kube client.Client
	cfg  cell.Config
	ca   []byte
	hc   *http.Client
	// ident is the identity's admin API, as the platform reaches it.
	ident *keycloak.Client
}

func newTestCell(t *testing.T) *testCell {
	t.Helper()
	ctx := context.Background()
	c := kube(t)
	cfg, err := cell.LoadConfig(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := cell.LoadCA(ctx, c, cfg)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := cell.HTTPClient(cfg.Domain, ca)
	if err != nil {
		t.Fatal(err)
	}
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: "identity-platform"}, &s); err != nil {
		t.Fatal(err)
	}
	ident := &keycloak.Client{BaseURL: forward(t, "keycloak", 8080), ClientSecret: string(s.Data["token"]), HTTP: &http.Client{Timeout: 30 * time.Second}}
	return &testCell{kube: c, cfg: cfg, ca: ca, hc: hc, ident: ident}
}

// forward reaches a service of the system namespace through a port-forward
// until the test ends and returns its local URL: the cell does not publish
// the identity's admin API.
func forward(t *testing.T, service string, port int) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(repoRoot(), "bin", "kubectl"), "-n", cell.SystemNamespace, "port-forward", "svc/"+service, fmt.Sprintf(":%d", port))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	r := bufio.NewReader(out)
	line, err := r.ReadString('\n') // Forwarding from 127.0.0.1:41234 -> 8080
	var local string
	if _, scanErr := fmt.Sscanf(line, "Forwarding from %s ->", &local); err != nil || scanErr != nil {
		t.Fatalf("port-forward to %s: %q %v %v", service, line, err, scanErr)
	}
	go func() { _, _ = io.Copy(io.Discard, r) }()
	return "http://" + local
}

// passwordOnly lets people without a second factor sign in with their
// password until the test ends: a cell asks everyone for one by default,
// and the test people have none. The cleanup sets back what was there;
// subtests end before it, also parallel ones.
func (tc *testCell) passwordOnly(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	before, err := tc.ident.LoginPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := tc.ident.SetLoginPolicy(ctx, before); err != nil {
			t.Error(err)
		}
	})
	p := before
	p.SecondFactorRequired = false
	if _, err := tc.ident.SetLoginPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
}

// browser is an HTTP client with cookies that follows redirects, like a
// browser without JavaScript.
func (tc *testCell) browser(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc, err := cell.HTTPClient(tc.cfg.Domain, tc.ca)
	if err != nil {
		t.Fatal(err)
	}
	hc.Jar = jar
	hc.Timeout = 60 * time.Second
	return hc
}

// login opens start in the browser. When the app sends it to the identity's
// sign-in page, it fills in the form and follows the redirect back into the
// app. It returns the response the app finally serves.
func (tc *testCell) login(t *testing.T, b *http.Client, start, username, password string) *http.Response {
	t.Helper()
	resp, denied := tc.tryLogin(t, b, start, username, password)
	if denied != "" {
		t.Fatalf("the identity turned %s away: %s", username, denied)
	}
	return resp
}

// loginForm finds the sign-in form's target on the identity's page.
var loginForm = regexp.MustCompile(`<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"`)

// refusals are the identity's pages that end a sign-in, by their words
// (deploy/base/identity-theme/login.messages_en.properties).
var refusals = map[string]string{
	"no access to this app":            "the identity denied access",
	"Set up your second factor":        "a second factor to set up",
	"Code from your authenticator app": "a second factor to prove",
	"Wrong username or password":       "wrong username or password",
	"This account is locked":           "the account is locked",
}

// tryLogin is login that returns the identity's reason instead of the
// app's response when the identity turns the user away.
func (tc *testCell) tryLogin(t *testing.T, b *http.Client, start, username, password string) (*http.Response, string) {
	t.Helper()
	resp, err := b.Get(start)
	if err != nil {
		t.Fatal(err)
	}
	page := readBody(t, resp)
	u := resp.Request.URL
	m := loginForm.FindStringSubmatch(page)
	if u.Host != tc.cfg.Host("auth") || m == nil {
		t.Fatalf("%s did not lead to the sign-in page but to %s (HTTP %d)", start, u, resp.StatusCode)
	}
	action, err := u.Parse(html.UnescapeString(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = b.PostForm(action.String(), url.Values{"username": {username}, "password": {password}, "credentialId": {""}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Request.URL.Host != tc.cfg.Host("auth") {
		return resp, ""
	}
	page = readBody(t, resp)
	for words, reason := range refusals {
		if strings.Contains(page, words) {
			return nil, reason
		}
	}
	t.Fatalf("sign-in ended at the identity's %s (HTTP %d): %.300s", resp.Request.URL.Path, resp.StatusCode, page)
	return nil, ""
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// grant signs an account in at the identity with its password (a person's
// own, a machine account's app password) for one of the cell's clients.
func (tc *testCell) grant(clientID, username, password string) (*http.Response, error) {
	return tc.hc.PostForm(keycloak.Issuer("https://"+tc.cfg.Host("auth"))+"/protocol/openid-connect/token", url.Values{
		"grant_type": {"password"}, "client_id": {clientID}, "username": {username}, "password": {password}, "scope": {"openid profile"}})
}
