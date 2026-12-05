package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// The source artifact (E-188): a tar+gzip of a checkout or an upload as the
// one layer of an OCI artifact, with the empty config.
const (
	SourceType  = "application/vnd.cell.source.v1"
	UploadType  = "application/vnd.cell.upload.v1"
	MediaTarGz  = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaZip    = "application/zip"
	MediaImage  = "application/vnd.oci.image.manifest.v1+json"
	MediaIndex  = mediaIndex
	mediaEmpty  = "application/vnd.oci.empty.v1+json"
	emptyDigest = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
)

// RegistryURL is where the cell's registry answers inside the cluster.
const RegistryURL = "http://cell-registry.cell-build.svc.cluster.local:5000"

// Registry talks to the cell's own registry as the builder, the one account
// it has: plain HTTP inside the cluster, basic auth. Nothing a person typed
// picks the address.
type Registry struct {
	// URL of the registry; "" for RegistryURL.
	URL      string
	Password string
	// Client nil: one that gives up when a request stalls.
	Client *http.Client
}

// Descriptor names a blob or manifest by digest.
type Descriptor struct {
	MediaType    string `json:"mediaType"`
	Digest       string `json:"digest"`
	Size         int64  `json:"size"`
	ArtifactType string `json:"artifactType,omitempty"`
}

// Manifest is an OCI image manifest or index, the fields the platform reads.
type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType,omitempty"`
	Config        *Descriptor  `json:"config,omitempty"`
	Layers        []Descriptor `json:"layers,omitempty"`
	Manifests     []Descriptor `json:"manifests,omitempty"`
}

var registryClient = &http.Client{Transport: &http.Transport{
	ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10,
}}

func (r *Registry) do(ctx context.Context, method, u string, body io.Reader, header http.Header) (*http.Response, error) {
	c := r.Client
	if c == nil {
		c = registryClient
	}
	// A cell update restarts the registry, which then refuses connections
	// for some seconds: a request without a body that never reached it goes
	// again, for about a minute.
	for wait := time.Second; ; wait *= 2 {
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return nil, err
		}
		maps.Copy(req.Header, header)
		req.SetBasicAuth("builder", r.Password)
		res, err := c.Do(req)
		var op *net.OpError
		if err == nil || body != nil || wait > 32*time.Second || !errors.As(err, &op) || op.Op != "dial" {
			return res, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

func (r *Registry) url(repo, path string) string {
	base := r.URL
	if base == "" {
		base = RegistryURL
	}
	return strings.TrimSuffix(base, "/") + "/v2/" + repo + "/" + path
}

func status(res *http.Response, want int, what string) error {
	if res.StatusCode == want {
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	err := fmt.Errorf("registry: %s: %s %s", what, res.Status, strings.TrimSpace(string(msg)))
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusBadRequest {
		return fmt.Errorf("%w: %v", ErrPermanent, err)
	}
	return err
}

// PushBlob uploads what body holds, at most max bytes, and returns its
// descriptor. The body streams through: nothing lands on disk or in memory.
func (r *Registry) PushBlob(ctx context.Context, repo, media string, body io.Reader, max int64) (Descriptor, error) {
	res, err := r.do(ctx, http.MethodPost, r.url(repo, "blobs/uploads/"), nil, nil)
	if err != nil {
		return Descriptor{}, err
	}
	_ = res.Body.Close()
	if err := status(res, http.StatusAccepted, "start upload"); err != nil {
		return Descriptor{}, err
	}
	loc, err := r.location(res)
	if err != nil {
		return Descriptor{}, err
	}
	cr := &capped{r: body, left: max, h: sha256.New()}
	res, err = r.do(ctx, http.MethodPatch, loc, cr, http.Header{"Content-Type": {"application/octet-stream"}})
	if cr.err != nil {
		return Descriptor{}, cr.err
	}
	if err != nil {
		return Descriptor{}, err
	}
	_ = res.Body.Close()
	if err := status(res, http.StatusAccepted, "upload"); err != nil {
		return Descriptor{}, err
	}
	if loc, err = r.location(res); err != nil {
		return Descriptor{}, err
	}
	d := Descriptor{MediaType: media, Digest: "sha256:" + hex.EncodeToString(cr.h.Sum(nil)), Size: cr.n}
	u, err := url.Parse(loc)
	if err != nil {
		return Descriptor{}, err
	}
	q := u.Query()
	q.Set("digest", d.Digest)
	u.RawQuery = q.Encode()
	res, err = r.do(ctx, http.MethodPut, u.String(), nil, nil)
	if err != nil {
		return Descriptor{}, err
	}
	_ = res.Body.Close()
	return d, status(res, http.StatusCreated, "finish upload")
}

// location resolves the upload URL the registry answered against its own
// address: a registry that points elsewhere gets no password.
func (r *Registry) location(res *http.Response) (string, error) {
	base, err := url.Parse(r.url("x", ""))
	if err != nil {
		return "", err
	}
	loc, err := base.Parse(res.Header.Get("Location"))
	if err != nil || loc.Host != base.Host || loc.Scheme != base.Scheme {
		return "", fmt.Errorf("registry: upload location %q", res.Header.Get("Location"))
	}
	return loc.String(), nil
}

// capped hashes and counts what passes and fails past left bytes.
type capped struct {
	r    io.Reader
	left int64
	n    int64
	h    hash.Hash
	err  error
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.left -= int64(n)
	c.h.Write(p[:n])
	if c.left < 0 {
		c.err = fmt.Errorf("%w: larger than allowed", ErrPermanent)
		return n, c.err
	}
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

// HasBlob says whether the repository holds the blob.
func (r *Registry) HasBlob(ctx context.Context, repo, digest string) (bool, error) {
	res, err := r.do(ctx, http.MethodHead, r.url(repo, "blobs/"+digest), nil, nil)
	if err != nil {
		return false, err
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return true, status(res, http.StatusOK, "blob "+digest)
}

// PushManifest stores a manifest under ref, a tag or its digest, and
// returns its digest.
func (r *Registry) PushManifest(ctx context.Context, repo, ref, media string, body []byte) (string, error) {
	sum := sha256.Sum256(body)
	d := "sha256:" + hex.EncodeToString(sum[:])
	res, err := r.do(ctx, http.MethodPut, r.url(repo, "manifests/"+ref), bytes.NewReader(body), http.Header{"Content-Type": {media}})
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	return d, status(res, http.StatusCreated, "manifest "+ref)
}

// Manifest reads the manifest digest names and checks it is that one.
func (r *Registry) Manifest(ctx context.Context, repo, digest string) (*Manifest, error) {
	if !ValidDigest(digest) {
		return nil, fmt.Errorf("%w: digest %q", ErrPermanent, digest)
	}
	res, err := r.do(ctx, http.MethodGet, r.url(repo, "manifests/"+digest), nil, http.Header{"Accept": {MediaImage + ", " + MediaIndex}})
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if err := status(res, http.StatusOK, "manifest "+digest); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(body); len(body) > maxManifest || "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return nil, fmt.Errorf("%w: manifest %s does not match its digest", ErrPermanent, digest)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("%w: manifest %s: %v", ErrPermanent, digest, err)
	}
	return &m, nil
}

// Blob streams a blob; reading it to the end fails if the bytes do not
// match the digest.
func (r *Registry) Blob(ctx context.Context, repo string, d Descriptor) (io.ReadCloser, error) {
	if !ValidDigest(d.Digest) {
		return nil, fmt.Errorf("%w: digest %q", ErrPermanent, d.Digest)
	}
	res, err := r.do(ctx, http.MethodGet, r.url(repo, "blobs/"+d.Digest), nil, nil)
	if err != nil {
		return nil, err
	}
	if err := status(res, http.StatusOK, "blob "+d.Digest); err != nil {
		_ = res.Body.Close()
		return nil, err
	}
	return &verified{body: res.Body, c: capped{r: res.Body, left: d.Size, h: sha256.New()}, want: d}, nil
}

type verified struct {
	body io.Closer
	c    capped
	want Descriptor
}

func (v *verified) Read(p []byte) (int, error) {
	n, err := v.c.Read(p)
	if err == io.EOF && (v.c.n != v.want.Size || "sha256:"+hex.EncodeToString(v.c.h.Sum(nil)) != v.want.Digest) {
		return n, fmt.Errorf("%w: blob %s does not match its digest", ErrPermanent, v.want.Digest)
	}
	return n, err
}

func (v *verified) Close() error { return v.body.Close() }

// PushSource stores an archive as the one layer of an artifact of the
// given type under repo:tag and returns repo@digest.
func (r *Registry) PushSource(ctx context.Context, repo, tag, artifactType, media string, archive io.Reader, max int64) (string, error) {
	layer, err := r.PushBlob(ctx, repo, media, archive, max)
	if err != nil {
		return "", err
	}
	if _, err := r.PushBlob(ctx, repo, mediaEmpty, strings.NewReader("{}"), 2); err != nil {
		return "", err
	}
	m, err := json.Marshal(Manifest{
		SchemaVersion: 2, MediaType: MediaImage, ArtifactType: artifactType,
		Config: &Descriptor{MediaType: mediaEmpty, Digest: emptyDigest, Size: 2},
		Layers: []Descriptor{layer},
	})
	if err != nil {
		return "", err
	}
	d, err := r.PushManifest(ctx, repo, tag, MediaImage, m)
	if err != nil {
		return "", err
	}
	return repo + "@" + d, nil
}

// Source opens the archive of the artifact ref (repo@digest) names and
// says which kind of archive it is.
func (r *Registry) Source(ctx context.Context, ref string) (io.ReadCloser, Descriptor, error) {
	repo, digest, ok := strings.Cut(ref, "@")
	if !ok || !strings.HasPrefix(repo, "sources/") {
		return nil, Descriptor{}, fmt.Errorf("%w: source %q is not sources/<name>@<digest>", ErrPermanent, ref)
	}
	m, err := r.Manifest(ctx, repo, digest)
	if err != nil {
		return nil, Descriptor{}, err
	}
	if (m.ArtifactType != SourceType && m.ArtifactType != UploadType) || len(m.Layers) != 1 {
		return nil, Descriptor{}, fmt.Errorf("%w: %s is not a source", ErrPermanent, ref)
	}
	l := m.Layers[0]
	if l.MediaType != MediaTarGz && l.MediaType != MediaZip {
		return nil, Descriptor{}, fmt.Errorf("%w: %s holds %s", ErrPermanent, ref, l.MediaType)
	}
	body, err := r.Blob(ctx, repo, l)
	return body, Descriptor{MediaType: l.MediaType, Digest: l.Digest, Size: l.Size, ArtifactType: m.ArtifactType}, err
}

// Walk calls fn for every entry of the source artifact ref (a tar
// archive), named by its path from the top.
func (r *Registry) Walk(ctx context.Context, ref string, fn func(name string, h *tar.Header, rd io.Reader) error) error {
	body, desc, err := r.Source(ctx, ref)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if desc.MediaType != MediaTarGz {
		return fmt.Errorf("%w: %s is no tar archive", ErrPermanent, ref)
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrPermanent, ref, err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrPermanent, ref, err)
		}
		if err := fn(path.Clean("/"+h.Name), h, tr); err != nil {
			return err
		}
	}
	// To the end: the blob checks its digest there.
	_, err = io.Copy(io.Discard, body)
	return err
}

// Resolve follows the links of a tree, by path from its top, to where
// name really is: links of its folders too.
func Resolve(links map[string]string, name string) (string, error) {
	parts, cur := strings.Split(name[1:], "/"), "/"
	for i, hops := 0, 0; i < len(parts); i++ {
		next := path.Join(cur, parts[i])
		target, ok := links[next]
		if !ok {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return "", fmt.Errorf("%w: %s leads through too many links", ErrPermanent, name[1:])
		}
		parts = append(strings.Split(strings.TrimPrefix(path.Join(cur, target), "/"), "/"), parts[i+1:]...)
		cur, i = "/", -1
	}
	return cur, nil
}
