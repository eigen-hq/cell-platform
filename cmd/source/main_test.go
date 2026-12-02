package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/eigen-hq/eigen-platform/internal/oci"
)

// fake is the part of the distribution API the commands use.
type fake struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
	uploads   map[string]*bytes.Buffer
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, p, _ := r.BasicAuth(); u != "builder" || p != "password-of-16-chars" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(r.Body)
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(p, "/blobs/uploads/"):
		repo, id, _ := strings.Cut(p, "/blobs/uploads/")
		switch r.Method {
		case http.MethodPost:
			id = fmt.Sprint(len(f.uploads))
			f.uploads[id] = &bytes.Buffer{}
		case http.MethodPatch:
			f.uploads[id].Write(body)
		case http.MethodPut:
			b := f.uploads[id].Bytes()
			if oci.Digest(b) != r.URL.Query().Get("digest") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.blobs[repo+"@"+oci.Digest(b)] = b
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
		w.WriteHeader(http.StatusAccepted)
	case strings.Contains(p, "/blobs/"):
		repo, d, _ := strings.Cut(p, "/blobs/")
		b, ok := f.blobs[repo+"@"+d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	case strings.Contains(p, "/manifests/"):
		repo, ref, _ := strings.Cut(p, "/manifests/")
		if r.Method == http.MethodPut {
			f.manifests[repo+":"+ref] = body
			f.manifests[repo+":"+oci.Digest(body)] = body
			w.WriteHeader(http.StatusCreated)
			return
		}
		b, ok := f.manifests[repo+":"+ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	}
}

func setup(t *testing.T) (*oci.Registry, *fake) {
	f := &fake{blobs: map[string][]byte{}, manifests: map[string][]byte{}, uploads: map[string]*bytes.Buffer{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	termination = filepath.Join(t.TempDir(), "termination-log")
	return &oci.Registry{URL: srv.URL, Password: "password-of-16-chars"}, f
}

func reported(t *testing.T) map[string]any {
	b, err := os.ReadFile(termination)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func write(t *testing.T, dir string, files map[string]string) {
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPackPull: a checkout packs without .git, names its commit and
// unpacks the same, exec bits and inner links kept.
func TestPackPull(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	src := t.TempDir()
	commit := strings.Repeat("ab", 20)
	write(t, src, map[string]string{"index.html": "hi", "bin/run.sh": "#!/bin/sh", ".git/HEAD": commit + "\n"})
	if err := os.Chmod(filepath.Join(src, "bin/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("index.html", filepath.Join(src, "home.html")); err != nil {
		t.Fatal(err)
	}
	if err := pack(ctx, r, src, "sources/d1:d1", ""); err != nil {
		t.Fatal(err)
	}
	got := reported(t)
	if got["commit"] != commit || !strings.HasPrefix(got["artifact"].(string), "sources/d1@sha256:") {
		t.Fatalf("report %v", got)
	}
	dst := filepath.Join(t.TempDir(), "src")
	if err := pull(ctx, r, got["artifact"].(string), dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "index.html")); string(b) != "hi" {
		t.Errorf("index.html = %q", b)
	}
	if info, err := os.Stat(filepath.Join(dst, "bin/run.sh")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh lost its exec bit: %v %v", info, err)
	}
	if l, _ := os.Readlink(filepath.Join(dst, "home.html")); l != "index.html" {
		t.Errorf("link = %q", l)
	}
	if _, err := os.Stat(filepath.Join(dst, ".git")); !os.IsNotExist(err) {
		t.Errorf(".git was packed: %v", err)
	}
}

// TestUpload: a zip that holds one folder packs as that folder.
func TestUpload(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, _ := zw.Create("app/package.json")
	_, _ = w.Write([]byte("{}"))
	_ = zw.Close()
	ref, err := r.PushSource(ctx, "sources/d2", "d2-upload", oci.UploadType, oci.MediaZip, &zb, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(t.TempDir(), "src")
	if err := pull(ctx, r, ref, raw); err != nil {
		t.Fatal(err)
	}
	if err := pack(ctx, r, raw, "sources/d2:d2", ""); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "src")
	if err := pull(ctx, r, reported(t)["artifact"].(string), dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "package.json")); string(b) != "{}" {
		t.Errorf("package.json = %q", b)
	}
}

// TestUploadKeepsNamedPath: a folder named as the app's path is not taken
// for a wrapper; one that is not there is looked for inside it.
func TestUploadKeepsNamedPath(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	for keep, want := range map[string]string{"apps/web": "apps/web/Dockerfile", "web": "web/Dockerfile"} {
		src := t.TempDir()
		write(t, src, map[string]string{"apps/web/Dockerfile": "FROM nginx"})
		if err := pack(ctx, r, src, "sources/d4:d4", keep); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(t.TempDir(), "src")
		if err := pull(ctx, r, reported(t)["artifact"].(string), dst); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dst, want)); err != nil {
			t.Errorf("%s: %v", keep, err)
		}
	}
}

// TestPullRefuses: names and links that leave the tree fail the pull and
// write nothing outside.
func TestPullRefuses(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	for i, h := range []tar.Header{
		{Name: "../evil", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644},
		{Name: "/abs", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		{Name: "a/link", Typeflag: tar.TypeSymlink, Linkname: "../../x"},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&h)
		if h.Size > 0 {
			_, _ = tw.Write([]byte("x"))
		}
		_ = tw.Close()
		_ = gz.Close()
		ref, err := r.PushSource(ctx, "sources/bad", fmt.Sprint(i), oci.SourceType, oci.MediaTarGz, &buf, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		parent := t.TempDir()
		if err := pull(ctx, r, ref, filepath.Join(parent, "src")); err == nil {
			t.Errorf("%s: pulled", h.Name)
		}
		if _, err := os.Stat(filepath.Join(parent, "evil")); err == nil {
			t.Errorf("%s: wrote outside", h.Name)
		}
	}
}

// TestPush: a layout's index, manifest, config and layer arrive, the
// image's platform and ports come back.
func TestPush(t *testing.T) {
	r, f := setup(t)
	layout := t.TempDir()
	put := func(b []byte) string {
		d := oci.Digest(b)
		write(t, layout, map[string]string{"blobs/sha256/" + strings.TrimPrefix(d, "sha256:"): string(b)})
		return d
	}
	cfg := []byte(`{"os":"linux","architecture":"arm64","config":{"ExposedPorts":{"80/tcp":{}}}}`)
	layer := []byte("layer")
	m, _ := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaImage,
		Config: &oci.Descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: put(cfg), Size: int64(len(cfg))},
		Layers: []oci.Descriptor{{MediaType: oci.MediaTarGz, Digest: put(layer), Size: int64(len(layer))}}})
	md := put(m)
	idx, _ := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaIndex,
		Manifests: []oci.Descriptor{{MediaType: oci.MediaImage, Digest: md, Size: int64(len(m))}}})
	write(t, layout, map[string]string{"index.json": string(idx)})
	if err := push(context.Background(), r, layout, "apps/web:d3"); err != nil {
		t.Fatal(err)
	}
	got := reported(t)
	if got["digest"] != md || fmt.Sprint(got["platforms"]) != "[linux/arm64]" || fmt.Sprint(got["ports"]) != "[80]" {
		t.Fatalf("report %v", got)
	}
	if !bytes.Equal(f.manifests["apps/web:d3"], m) || !bytes.Equal(f.blobs["apps/web@"+oci.Digest(layer)], layer) {
		t.Fatal("image not in the registry")
	}
}

// tarOf packs headers as tar+gzip, each regular file holding "x".
func tarOf(hs ...tar.Header) *bytes.Buffer {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range hs {
		if h.Typeflag == tar.TypeReg {
			h.Size = 1
		}
		_ = tw.WriteHeader(&h)
		if h.Size > 0 {
			_, _ = tw.Write([]byte("x"))
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return &buf
}

// TestPullLinkChains: links that each point inside but lead outside
// together fail the pull.
func TestPullLinkChains(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	ref, err := r.PushSource(ctx, "sources/chain", "c", oci.SourceType, oci.MediaTarGz, tarOf(
		tar.Header{Name: "a/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "a/up", Typeflag: tar.TypeSymlink, Linkname: ".."},
		tar.Header{Name: "a/up/escape", Typeflag: tar.TypeSymlink, Linkname: "../.."},
		tar.Header{Name: ".git/HEAD", Typeflag: tar.TypeSymlink, Linkname: "../escape/etc/hostname"},
	), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := pull(ctx, r, ref, filepath.Join(t.TempDir(), "src")); err == nil || !strings.Contains(err.Error(), "leads outside") {
		t.Fatalf("pulled a chain out of the tree: %v", err)
	}
}

// TestPackReadsHeadInside: a HEAD that links out of the checkout is not
// read, and nothing outside reaches the report or the error.
func TestPackReadsHeadInside(t *testing.T) {
	r, _ := setup(t)
	outside := t.TempDir()
	secret := strings.Repeat("cd", 20)
	write(t, outside, map[string]string{"secret": secret})
	src := t.TempDir()
	write(t, src, map[string]string{"index.html": "hi"})
	if err := os.Mkdir(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(src, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	err := pack(context.Background(), r, src, "sources/d3:d3", "")
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("pack read HEAD outside the checkout: %v", err)
	}
}

// TestPullTopFolder: an archive made by tar -c . names its top folder
// "./"; a link that points nowhere is dropped.
func TestPullTopFolder(t *testing.T) {
	r, _ := setup(t)
	ctx := context.Background()
	ref, err := r.PushSource(ctx, "sources/top", "t", oci.UploadType, oci.MediaTarGz, tarOf(
		tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "./Dockerfile", Typeflag: tar.TypeReg, Mode: 0o644},
		tar.Header{Name: "./gone", Typeflag: tar.TypeSymlink, Linkname: "nothing"},
	), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "src")
	if err := pull(ctx, r, ref, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "Dockerfile")); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "gone")); !os.IsNotExist(err) {
		t.Errorf("dangling link kept: %v", err)
	}
}

func TestHtpasswd(t *testing.T) {
	t.Setenv("REGISTRY_PASSWORD", "password-of-16-chars")
	p := filepath.Join(t.TempDir(), "htpasswd")
	if err := htpasswd(p); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	user, hash, _ := strings.Cut(strings.TrimSpace(string(b)), ":")
	if user != "builder" || bcrypt.CompareHashAndPassword([]byte(hash), []byte("password-of-16-chars")) != nil {
		t.Fatalf("htpasswd %q", b)
	}
}
