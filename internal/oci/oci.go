// Package oci reads what an image is from its registry, over the OCI
// distribution API: the digest that pins it, the platforms it runs on and
// the ports it exposes. It never pulls a layer. Every connection goes to a
// public address only: a link a person pastes must not reach into the cell
// or the machine's network; Mirrors names the one way into the cell, the
// cell's own registry. Registry writes to that registry and walks the
// source artifacts in it.
package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrPermanent marks an answer that asking again does not change: no such
// image, a private one, a malformed one.
var ErrPermanent = errors.New("image")

// Image is what the registry says about a reference.
type Image struct {
	// Repository as a pod names it, e.g. docker.io/library/nginx.
	Repository string
	// Tag of the reference; "" for a reference by digest only.
	Tag string
	// Digest of the manifest or index the reference names.
	Digest string
	// Platforms the image runs on, as os/arch, sorted.
	Platforms []string
	// Ports the image exposes over TCP, sorted.
	Ports []int32
	// UDPPorts it exposes over UDP, sorted.
	UDPPorts []int32
}

// Resolver resolves image references. Client nil: SafeClient().
type Resolver struct {
	Client *http.Client
	// Mirrors maps a registry host to the base URL it is read from, over
	// the cell's plain client: the cell's own registry, which no public
	// address reaches. The platform sets it; nothing a person typed does.
	Mirrors map[string]string
}

const (
	maxManifest = 4 << 20
	maxToken    = 64 << 10
	mediaIndex  = "application/vnd.oci.image.index.v1+json"
	mediaList   = "application/vnd.docker.distribution.manifest.list.v2+json"
	accept      = mediaIndex + ", " + mediaList + ", application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
)

type ref struct{ host, api, repo, tag, digest string }

// parse splits [registry/]path[:tag][@digest] the way Docker does:
// docker.io and library/ when left out.
func parse(s string) (ref, error) {
	var r ref
	if name, d, ok := strings.Cut(s, "@"); ok {
		s, r.digest = name, d
		if !ValidDigest(d) {
			return r, fmt.Errorf("%w: digest %q is not sha256:<64 hex>", ErrPermanent, d)
		}
	}
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		s, r.tag = s[:i], s[i+1:]
		if r.tag == "" || len(r.tag) > 128 {
			return r, fmt.Errorf("%w: tag %q", ErrPermanent, r.tag)
		}
	}
	if r.tag == "" && r.digest == "" {
		r.tag = "latest"
	}
	first, rest, ok := strings.Cut(s, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.host, s = first, rest
	} else {
		r.host = "docker.io"
	}
	if r.host == "docker.io" && !strings.Contains(s, "/") {
		s = "library/" + s
	}
	if s == "" || s != strings.ToLower(s) || strings.ContainsAny(s, " \t\n?#") {
		return r, fmt.Errorf("%w: repository %q", ErrPermanent, s)
	}
	r.repo, r.api = s, r.host
	if r.host == "docker.io" {
		r.api = "registry-1.docker.io"
	}
	return r, nil
}

// TCPPorts reads the TCP ports of an image config's ExposedPorts.
func TCPPorts(exposed map[string]struct{}) []int32 { return exposedPorts(exposed, "tcp") }

// UDPPorts reads its UDP ports.
func UDPPorts(exposed map[string]struct{}) []int32 { return exposedPorts(exposed, "udp") }

func exposedPorts(exposed map[string]struct{}, want string) []int32 {
	var ports []int32
	for p := range exposed {
		port, proto, _ := strings.Cut(p, "/")
		if n, err := strconv.ParseUint(port, 10, 16); err == nil && n > 0 && (proto == want || proto == "" && want == "tcp") {
			ports = append(ports, int32(n))
		}
	}
	return ports
}

// Digest is the sha256 digest of b.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidDigest reports whether d is sha256:<64 lowercase hex>.
func ValidDigest(d string) bool {
	h, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil && h == strings.ToLower(h)
}

// Resolve asks the registry for reference s. Errors wrapping ErrPermanent
// say the image cannot be used; others may pass when asked again.
func (r *Resolver) Resolve(ctx context.Context, s string) (*Image, error) {
	ref, err := parse(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	c := &session{client: r.Client, ref: ref, base: "https://" + ref.api}
	if base, ok := r.Mirrors[ref.host]; ok {
		c.client, c.base = registryClient, strings.TrimSuffix(base, "/")
	} else if c.client == nil {
		c.client = SafeClient()
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	want := ref.digest
	if want == "" {
		want = ref.tag
	}
	body, media, digest, err := c.manifest(ctx, want)
	if err != nil {
		return nil, err
	}
	if ref.digest != "" && digest != ref.digest {
		return nil, fmt.Errorf("%w: the registry sent %s for %s", ErrPermanent, digest, ref.digest)
	}
	img := &Image{Repository: ref.host + "/" + ref.repo, Tag: ref.tag, Digest: digest}
	if media == mediaIndex || media == mediaList {
		var idx struct {
			Manifests []struct {
				Digest   string `json:"digest"`
				Platform struct {
					OS           string `json:"os"`
					Architecture string `json:"architecture"`
				} `json:"platform"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(body, &idx); err != nil {
			return nil, fmt.Errorf("%w: index: %v", ErrPermanent, err)
		}
		child := ""
		for _, m := range idx.Manifests {
			// Attestations and other entries name no real platform.
			if m.Platform.OS == "" || m.Platform.OS == "unknown" || m.Platform.Architecture == "" || m.Platform.Architecture == "unknown" {
				continue
			}
			p := m.Platform.OS + "/" + m.Platform.Architecture
			if !slices.Contains(img.Platforms, p) {
				img.Platforms = append(img.Platforms, p)
			}
			if child == "" && m.Platform.OS == "linux" && ValidDigest(m.Digest) {
				child = m.Digest
			}
		}
		if child == "" {
			return nil, fmt.Errorf("%w: %s has no image for linux", ErrPermanent, s)
		}
		if body, _, digest, err = c.manifest(ctx, child); err != nil {
			return nil, err
		}
		if digest != child {
			return nil, fmt.Errorf("%w: the registry sent %s for %s", ErrPermanent, digest, child)
		}
	}
	var m struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &m); err != nil || !ValidDigest(m.Config.Digest) {
		return nil, fmt.Errorf("%w: manifest without a config", ErrPermanent)
	}
	blob, err := c.get(ctx, "blobs/"+m.Config.Digest, "")
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(blob.body); "sha256:"+hex.EncodeToString(sum[:]) != m.Config.Digest {
		return nil, fmt.Errorf("%w: config does not match its digest", ErrPermanent)
	}
	var cfg struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"config"`
	}
	if err := json.Unmarshal(blob.body, &cfg); err != nil {
		return nil, fmt.Errorf("%w: config: %v", ErrPermanent, err)
	}
	if len(img.Platforms) == 0 && cfg.OS != "" {
		img.Platforms = []string{cfg.OS + "/" + cfg.Architecture}
	}
	img.Ports, img.UDPPorts = TCPPorts(cfg.Config.ExposedPorts), UDPPorts(cfg.Config.ExposedPorts)
	sort.Strings(img.Platforms)
	slices.Sort(img.Ports)
	slices.Sort(img.UDPPorts)
	return img, nil
}

type session struct {
	client *http.Client
	ref    ref
	base   string
	token  string
}

type response struct {
	body  []byte
	media string
}

func (c *session) manifest(ctx context.Context, ref string) ([]byte, string, string, error) {
	res, err := c.get(ctx, "manifests/"+ref, accept)
	if err != nil {
		return nil, "", "", err
	}
	media, _, _ := strings.Cut(res.media, ";")
	if media == "" || media == "application/json" {
		var probe struct {
			MediaType string `json:"mediaType"`
		}
		_ = json.Unmarshal(res.body, &probe)
		media = probe.MediaType
	}
	// The digest is ours: what the registry says it is proves nothing.
	sum := sha256.Sum256(res.body)
	return res.body, strings.TrimSpace(media), "sha256:" + hex.EncodeToString(sum[:]), nil
}

// get fetches one path of the repository, anonymously or with the pull
// token the registry hands out to anybody (public images only).
func (c *session) get(ctx context.Context, path, accept string) (*response, error) {
	u := c.base + "/v2/" + c.ref.repo + "/" + path
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPermanent, err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		res, err := c.client.Do(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, maxManifest+1))
		_ = res.Body.Close()
		switch {
		case err != nil:
			return nil, err
		case res.StatusCode == http.StatusUnauthorized && try == 0 && c.token == "":
			if err := c.login(ctx, res.Header.Get("WWW-Authenticate")); err != nil {
				return nil, err
			}
			continue
		case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
			return nil, fmt.Errorf("%w: %s/%s needs credentials: only public images for now", ErrPermanent, c.ref.host, c.ref.repo)
		case res.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("%w: %s/%s has no %s", ErrPermanent, c.ref.host, c.ref.repo, path)
		case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
			return nil, fmt.Errorf("registry %s: %s", c.ref.host, res.Status)
		case res.StatusCode != http.StatusOK:
			return nil, fmt.Errorf("%w: registry %s: %s", ErrPermanent, c.ref.host, res.Status)
		case len(body) > maxManifest:
			return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrPermanent, path, maxManifest)
		}
		return &response{body: body, media: res.Header.Get("Content-Type")}, nil
	}
}

// login takes the anonymous pull token a Bearer challenge points to.
func (c *session) login(ctx context.Context, challenge string) error {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("%w: %s/%s needs credentials: only public images for now", ErrPermanent, c.ref.host, c.ref.repo)
	}
	p := map[string]string{}
	for _, kv := range splitParams(params) {
		k, v, _ := strings.Cut(kv, "=")
		p[strings.ToLower(strings.TrimSpace(k))] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Scheme != "https" || realm.Host == "" {
		return fmt.Errorf("%w: registry %s points to a token service that is not https", ErrPermanent, c.ref.host)
	}
	q := realm.Query()
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	q.Set("scope", "repository:"+c.ref.repo+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPermanent, err)
	}
	res, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	switch {
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
		return fmt.Errorf("token service of %s: %s", c.ref.host, res.Status)
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("%w: %s/%s needs credentials: only public images for now", ErrPermanent, c.ref.host, c.ref.repo)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxToken)).Decode(&tok); err != nil {
		return fmt.Errorf("token service of %s: %v", c.ref.host, err)
	}
	if c.token = tok.Token; c.token == "" {
		c.token = tok.AccessToken
	}
	if c.token == "" {
		return fmt.Errorf("%w: token service of %s sent no token", ErrPermanent, c.ref.host)
	}
	return nil
}

// splitParams splits a,b="x,y",c at the commas outside quotes.
func splitParams(s string) []string {
	var out []string
	quoted, start := false, 0
	for i, ch := range s {
		switch {
		case ch == '"':
			quoted = !quoted
		case ch == ',' && !quoted:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// blocked are the ranges no registry lives in: this machine, the cell's
// and the provider's networks, and the ranges that embed one of them.
var blocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

// Public says whether ip is an address on the internet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// SafeClient connects only to public addresses, checked on the address it
// dials after the name resolved, so a name that resolves to the cell later
// gets nowhere. It uses no proxy, follows at most five redirects, all
// https, and gives up after a minute.
func SafeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !Public(ip) {
			return fmt.Errorf("%w: %s is not a public address", ErrPermanent, host)
		}
		return nil
	}}
	return &http.Client{
		Timeout: time.Minute,
		Transport: &http.Transport{
			DialContext: dialer.DialContext, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 20 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("%w: more than five redirects", ErrPermanent)
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("%w: a redirect to %s, not https", ErrPermanent, req.URL.Scheme)
			}
			return nil
		},
	}
}
