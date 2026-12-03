package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func TestParse(t *testing.T) {
	for in, want := range map[string]ref{
		"nginx":                       {host: "docker.io", api: "registry-1.docker.io", repo: "library/nginx", tag: "latest"},
		"bitnami/redis:7":             {host: "docker.io", api: "registry-1.docker.io", repo: "bitnami/redis", tag: "7"},
		"ghcr.io/o/app:1.2":           {host: "ghcr.io", api: "ghcr.io", repo: "o/app", tag: "1.2"},
		"localhost:5000/app":          {host: "localhost:5000", api: "localhost:5000", repo: "app", tag: "latest"},
		"ghcr.io/o/app@sha256:" + h64: {host: "ghcr.io", api: "ghcr.io", repo: "o/app", digest: "sha256:" + h64},
		"ghcr.io/o/a:1@sha256:" + h64: {host: "ghcr.io", api: "ghcr.io", repo: "o/a", tag: "1", digest: "sha256:" + h64},
	} {
		got, err := parse(in)
		if err != nil || got != want {
			t.Errorf("parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"Nginx", "ghcr.io/o/app@sha256:12", "ghcr.io/o/app:"} {
		if _, err := parse(in); !errors.Is(err, ErrPermanent) {
			t.Errorf("parse(%q) = %v, want a permanent error", in, err)
		}
	}
}

const h64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestResolve: an index behind an anonymous token, an attestation entry
// left out, the linux image's config read for its ports.
func TestResolve(t *testing.T) {
	cfg := []byte(`{"os":"linux","architecture":"amd64","config":{"ExposedPorts":{"8080/tcp":{},"53/udp":{},"3000":{}}}}`)
	image := fmt.Appendf(nil, `{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q}}`, digest(cfg))
	index := fmt.Appendf(nil, `{"mediaType":%q,"manifests":[
		{"digest":%q,"platform":{"os":"linux","architecture":"amd64"}},
		{"digest":%q,"platform":{"os":"linux","architecture":"arm64"}},
		{"digest":%q,"platform":{"os":"unknown","architecture":"unknown"}}]}`, mediaIndex, digest(image), digest(image), "sha256:"+h64)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if s := r.URL.Query().Get("scope"); !strings.HasPrefix(s, "repository:o/") || !strings.HasSuffix(s, ":pull") {
				t.Errorf("scope %q", s)
			}
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:o/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/o/app/manifests/1.0":
			w.Header().Set("Content-Type", mediaIndex)
			_, _ = w.Write(index)
		case "/v2/o/app/manifests/" + digest(image):
			_, _ = w.Write(image)
		case "/v2/o/app/blobs/" + digest(cfg):
			_, _ = w.Write(cfg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	res := &Resolver{Client: srv.Client()}
	img, err := res.Resolve(context.Background(), host+"/o/app:1.0")
	if err != nil {
		t.Fatal(err)
	}
	if img.Digest != digest(index) || img.Repository != host+"/o/app" || img.Tag != "1.0" ||
		!slices.Equal(img.Platforms, []string{"linux/amd64", "linux/arm64"}) || !slices.Equal(img.Ports, []int32{3000, 8080}) || !slices.Equal(img.UDPPorts, []int32{53}) {
		t.Errorf("got %+v", img)
	}
	// A digest the registry does not send back is refused.
	if _, err := res.Resolve(context.Background(), host+"/o/app:1.0@sha256:"+h64); !errors.Is(err, ErrPermanent) {
		t.Errorf("wrong digest: %v", err)
	}
	if _, err := res.Resolve(context.Background(), host+"/o/none:1"); !errors.Is(err, ErrPermanent) {
		t.Errorf("missing image: %v", err)
	}
}

// TestResolveMirror: the cell's registry answers for its host over plain
// HTTP on a private address, which the public client never reaches.
func TestResolveMirror(t *testing.T) {
	cfg := []byte(`{"os":"linux","architecture":"arm64","config":{}}`)
	image := fmt.Appendf(nil, `{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q}}`, digest(cfg))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/apps/web/manifests/d1":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write(image)
		case "/v2/apps/web/blobs/" + digest(cfg):
			_, _ = w.Write(cfg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	res := &Resolver{Mirrors: map[string]string{"apps.cell.internal": srv.URL + "/"}}
	img, err := res.Resolve(context.Background(), "apps.cell.internal/apps/web:d1")
	if err != nil || img.Digest != digest(image) || !slices.Equal(img.Platforms, []string{"linux/arm64"}) {
		t.Fatalf("%+v %v", img, err)
	}
	if _, err := (&Resolver{}).Resolve(context.Background(), strings.TrimPrefix(srv.URL, "http://")+"/apps/web:d1"); err == nil {
		t.Error("an unmirrored private address resolved")
	}
}

func TestPublic(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "192.168.0.1", "172.16.0.1", "169.254.169.254", "100.64.0.1",
		"0.0.0.0", "::1", "::", "fd00::1", "fe80::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::1", "224.0.0.1"} {
		if Public(netip.MustParseAddr(s)) {
			t.Errorf("%s counts as public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "140.82.112.3", "2606:4700::1111"} {
		if !Public(netip.MustParseAddr(s)) {
			t.Errorf("%s does not count as public", s)
		}
	}
}

// TestSafeClient: the dial to a private address fails before it connects.
func TestSafeClient(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the client reached the loopback server")
	}))
	defer srv.Close()
	for _, u := range []string{srv.URL, "https://10.0.0.1/", "https://[::ffff:10.0.0.1]/"} {
		_, err := SafeClient().Get(u)
		if !errors.Is(err, ErrPermanent) || !strings.Contains(err.Error(), "not a public address") {
			t.Errorf("%s: %v", u, err)
		}
	}
}
