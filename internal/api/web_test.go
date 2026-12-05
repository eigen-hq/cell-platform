package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Web access is off until an admin turns it on; then agents search through
// the cell's search engine and read pages as Markdown (E-359).
func TestWebAccess(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Install Nextcloud</title></head><body><nav>Home | Pricing | Login</nav><article><h1>Desktop apps</h1>` +
			strings.Repeat(`<p>The desktop client keeps your files in sync on Windows, macOS and Linux, and it signs in through your server's own page.</p>`, 20) +
			`<a href="/download">Download</a></article><footer>Imprint</footer></body></html>`))
	}))
	defer page.Close()
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" || r.URL.Query().Get("q") != "nextcloud apps" {
			t.Errorf("search engine asked %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"Install","url":"` + page.URL + `/install","content":"` + strings.Repeat("x", 500) + `","engines":["duckduckgo"]},{"title":"Two","url":"https://b.example/","content":"b"}],"unresponsive_engines":[["google","CAPTCHA"]]}`))
	}))
	defer search.Close()

	h := newHarness(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.WebAccess}})
	h.server.SearchURL = search.URL
	h.server.Fetch = page.Client()

	if code, body := h.do("GET", "/v0/web-access", "admin", nil); code != 200 || field(body, "enabled") != false {
		t.Errorf("default: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/web/search?q=nextcloud+apps", "agent", nil); code != 409 {
		t.Errorf("search while off: %d", code)
	}
	if code, body := h.do("GET", "/v0/whoami", "agent", nil); code != 200 || jsonOf(field(body, "agent", "withoutTools")) != `["webSearch","readWebPage"]` {
		t.Errorf("an agent is offered the web tools while off: %v", body)
	}
	if code, _ := h.do("PUT", "/v0/web-access", "agent", map[string]any{"enabled": true}); code != 403 {
		t.Errorf("an agent turns it on: %d", code)
	}
	if code, body := h.do("PUT", "/v0/web-access", "admin", map[string]any{"enabled": true}); code != 200 || field(body, "enabled") != true {
		t.Fatalf("turn on: %d %v", code, body)
	}
	if _, body := h.do("GET", "/v0/whoami", "agent", nil); strings.Contains(jsonOf(field(body, "agent", "withoutTools")), "webSearch") {
		t.Errorf("the web tools stay hidden while on: %v", body)
	}

	code, body := h.do("GET", "/v0/web/search?q=nextcloud+apps&count=1", "agent", nil)
	results, _ := field(body, "results").([]any)
	if code != 200 || len(results) != 1 || field(results[0], "url") != page.URL+"/install" || len(field(results[0], "content").(string)) != 400 {
		t.Errorf("search: %d %v", code, body)
	}
	if got := jsonOf(field(body, "unanswered")); got != `["google"]` {
		t.Errorf("unanswered: %s", got)
	}

	// An agent reads what it found, and what those pages link to; an
	// address it made up could carry what it read in the cell away.
	if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL+"/elsewhere"), "agent", nil); code != 403 {
		t.Errorf("an address the agent made up: %d", code)
	}
	code, body = h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL+"/install"), "agent", nil)
	text, _ := field(body, "text").(string)
	if code != 200 || field(body, "title") != "Install Nextcloud" || !strings.Contains(text, "# Desktop apps") || strings.Contains(text, "Pricing") ||
		!strings.Contains(text, "("+page.URL+"/download)") || field(body, "next") != nil {
		t.Errorf("page: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL+"/download"), "agent", nil); code != 200 {
		t.Errorf("a link on a page it read: %d", code)
	}
	if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL+"/download?d=secret"), "agent", nil); code != 403 {
		t.Errorf("a link with something added: %d", code)
	}
	if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL+"/elsewhere"), "admin", nil); code != 200 {
		t.Errorf("a person reads any page: %d", code)
	}
	for _, bad := range []string{"ftp://example.com/", "https://user:pw@example.com/", "/install"} {
		if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(bad), "agent", nil); code != 400 {
			t.Errorf("%s: %d", bad, code)
		}
	}
}

// A long page comes in parts that end on whole characters.
func TestWebPageParts(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(strings.Repeat("ä", pageChunk)))
	}))
	defer page.Close()
	h := newHarness(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.WebAccess}, Data: map[string]string{"enabled": "true"}})
	h.server.Fetch = page.Client()
	var all string
	for offset := 0.0; ; {
		code, body := h.do("GET", "/v0/web/page?url="+url.QueryEscape(page.URL)+"&offset="+jsonOf(offset), "admin", nil)
		if code != 200 {
			t.Fatalf("offset %v: %d %v", offset, code, body)
		}
		all += field(body, "text").(string)
		next, ok := field(body, "next").(float64)
		if !ok {
			break
		}
		offset = next
	}
	if all != strings.Repeat("ä", pageChunk) {
		t.Errorf("the parts make %d bytes, not the page", len(all))
	}
}

// Pages are read from public addresses only: nothing inside the cell, the
// mesh, a machine's network or a cloud's metadata service.
func TestPublicAddresses(t *testing.T) {
	for a, want := range map[string]bool{
		"10.43.0.10": false, "127.0.0.1": false, "169.254.169.254": false, "100.64.0.7": false, "192.168.1.1": false,
		"172.20.0.1": false, "0.0.0.0": false, "::1": false, "fd7a:115c:a1e0::1": false, "fe80::1": false,
		"::ffff:10.0.0.1": false, "64:ff9b::a00:1": false, "198.51.100.7": false,
		"95.217.1.1": true, "2a01:4f8::1": true,
	} {
		if got := public(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s public: %v, want %v", a, got, want)
		}
	}
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer inside.Close()
	if _, err := publicClient().Get(inside.URL); err == nil || !strings.Contains(err.Error(), "no public address") {
		t.Errorf("a page on 127.0.0.1: %v", err)
	}
}

// An address in the person's request is read as written, not a shorter
// one: a prefix could name another page or another site.
func TestWebRequestAddresses(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	defer page.Close()
	h := newHarness(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.WebAccess}, Data: map[string]string{"enabled": "true"}})
	h.server.Fetch = page.Client()
	var task cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: agentWork}, &task); err != nil {
		t.Fatal(err)
	}
	task.Spec.Input = "Please read " + page.URL + "/install. Thanks"
	if err := h.kube.Update(context.Background(), &task); err != nil {
		t.Fatal(err)
	}
	for u, want := range map[string]int{page.URL + "/install": 200, page.URL + "/install/": 200, page.URL + "/inst": 403, page.URL: 403} {
		if code, _ := h.do("GET", "/v0/web/page?url="+url.QueryEscape(u), "agent", nil); code != want {
			t.Errorf("%s: %d, want %d", u, code, want)
		}
	}
}
