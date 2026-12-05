package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"codeberg.org/readeck/go-readability/v2"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Web access for agents (E-359): a search through the cell's own search
// engine (SearXNG, which asks public search engines without an account)
// and the readable text of a page, read by the API itself. Off until an
// admin turns it on.

const (
	// pageChunk is the most of a page's text one call returns; an agent
	// reads on from the offset the answer gives.
	pageChunk = 12000
	// pageMax is the most of a page the API downloads.
	pageMax = 4 << 20
)

// seen holds, per agent task, the addresses its searches answered and the
// pages it read linked to: an agent reads only those and the ones in the
// person's request (E-359). An address the model made up, which could carry
// what it read in the cell to someone else's server, is refused.
// ponytail: in memory, kept until the API restarts (then the agent searches
// again); a store of its own when tasks outgrow memory.
type seen struct {
	mu   sync.Mutex
	urls map[string]bool
}

var linkPattern = regexp.MustCompile(`https?://[^\s<>"'()\[\]{}|\\^` + "`" + `]+`)

func (s *Server) saw(task string, urls ...string) {
	if task == "" {
		return
	}
	v, _ := s.webSeen.LoadOrStore(task, &seen{urls: map[string]bool{}})
	k := v.(*seen)
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, u := range urls {
		if len(k.urls) >= 5000 {
			return
		}
		k.urls[strings.TrimRight(u, ".,;:!?")] = true
	}
}

// mayRead says whether the agent's task came across raw: in its searches,
// the pages it read or the request of the person the task (or the task
// that asked for it) works for. People read any public page.
func (s *Server) mayRead(ctx context.Context, raw string) (bool, error) {
	ref := taskOf(ctx)
	if ref.Name == "" {
		return true, nil
	}
	if v, ok := s.webSeen.Load(ref.Name); ok {
		k := v.(*seen)
		k.mu.Lock()
		hit := has(k.urls, raw)
		k.mu.Unlock()
		if hit {
			return true, nil
		}
	}
	// A child task's input is the asking agent's words: the person's
	// request is the first task's.
	for name := ref.Name; name != ""; {
		var t cellv1.Task
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if t.Spec.Parent == "" {
			asked := map[string]bool{}
			for _, u := range linkPattern.FindAllString(t.Spec.Input, -1) {
				asked[strings.TrimRight(u, ".,;:!?")] = true
			}
			return has(asked, raw), nil
		}
		name = t.Spec.Parent
	}
	return false, nil
}

// has says whether urls holds raw, with or without a closing slash.
func has(urls map[string]bool, raw string) bool {
	return urls[raw] || urls[strings.TrimSuffix(raw, "/")] || urls[raw+"/"]
}

var errWebOff = errorf(http.StatusConflict, "web access is off: an admin turns it on in the console (Agents, Web access)")

func (s *Server) webOn(ctx context.Context) (bool, error) {
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.WebAccess}, &cm)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return cell.WebOn(cm.Data), err
}

type webAccess struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) getWebAccess(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	on, err := s.webOn(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, webAccess{Enabled: on})
	return nil
}

func (s *Server) setWebAccess(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Enabled == nil {
		return errorf(http.StatusBadRequest, "enabled is required")
	}
	patch := fmt.Appendf(nil, `{"data":{"enabled":%q}}`, strconv.FormatBool(*req.Enabled))
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = cell.SystemNamespace, cell.WebAccess
	if err := s.Kube.Patch(r.Context(), cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, webAccess{Enabled: *req.Enabled})
	return nil
}

type webResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

func (s *Server) webSearch(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	on, err := s.webOn(r.Context())
	if err != nil {
		return err
	}
	if !on {
		return errWebOff
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 400 {
		return errorf(http.StatusBadRequest, "q: the search words, at most 400 characters")
	}
	n := 8
	if v := r.URL.Query().Get("count"); v != "" {
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > 20 {
			return errorf(http.StatusBadRequest, "count: 1 to 20")
		}
	}
	base := s.SearchURL
	if base == "" {
		base = "http://" + cell.Search + "." + cell.SystemNamespace + ".svc"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/search?"+url.Values{"q": {q}, "format": {"json"}}.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return errorf(http.StatusServiceUnavailable, "the cell's search engine does not answer (it starts within a minute of turning web access on): %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errorf(http.StatusBadGateway, "the cell's search engine answered %d", resp.StatusCode)
	}
	var got struct {
		Results []webResult `json:"results"`
		// Each an engine's name and why it gave nothing.
		Unresponsive [][]string `json:"unresponsive_engines"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&got); err != nil {
		return errorf(http.StatusBadGateway, "the cell's search engine: %v", err)
	}
	out := struct {
		Results []webResult `json:"results"`
		// Engines that gave nothing this time (blocked, too slow).
		Unanswered []string `json:"unanswered,omitempty"`
	}{Results: []webResult{}}
	for _, res := range got.Results {
		if len(out.Results) == n {
			break
		}
		res.Content = cut(res.Content, 400)
		out.Results = append(out.Results, res)
		s.saw(taskOf(r.Context()).Name, res.URL)
	}
	for _, e := range got.Unresponsive {
		if len(e) > 0 {
			out.Unanswered = append(out.Unanswered, e[0])
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

type webPage struct {
	// URL is where the page was read, after redirects.
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
	// Text is the page's readable text as Markdown, from Offset on.
	Text   string `json:"text"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	// Next is the offset of the rest; absent at the end.
	Next int `json:"next,omitempty"`
}

func (s *Server) readWebPage(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	on, err := s.webOn(r.Context())
	if err != nil {
		return err
	}
	if !on {
		return errWebOff
	}
	raw := r.URL.Query().Get("url")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || len(raw) > 2000 {
		return errorf(http.StatusBadRequest, "url: an http or https address of a page, at most 2000 characters")
	}
	ok, err := s.mayRead(r.Context(), raw)
	if err != nil {
		return err
	}
	if !ok {
		return errorf(http.StatusForbidden, "%s came up in no search, page or request of this task: an agent reads only addresses it found, search for it first", raw)
	}
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		if offset, err = strconv.Atoi(v); err != nil || offset < 0 {
			return errorf(http.StatusBadRequest, "offset: a number from 0, as the last answer's next")
		}
	}
	c := s.Fetch
	if c == nil {
		c = publicClient()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; cell-agent)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,text/markdown,application/json;q=0.9,*/*;q=0.1")
	resp, err := c.Do(req)
	if err != nil {
		return errorf(http.StatusBadGateway, "%s: %v", u.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return errorf(http.StatusBadGateway, "%s answered %d", resp.Request.URL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, pageMax))
	if err != nil {
		return errorf(http.StatusBadGateway, "%s: %v", u.Host, err)
	}
	page := webPage{URL: resp.Request.URL.String(), Offset: offset}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var text string
	switch {
	case kind == "" || kind == "text/html" || kind == "application/xhtml+xml":
		page.Title, text, err = readable(body, resp.Request.URL)
		if err != nil {
			return errorf(http.StatusBadGateway, "%s: %v", page.URL, err)
		}
	case strings.HasPrefix(kind, "text/") || kind == "application/json" || kind == "application/xml":
		text = string(body)
	default:
		return errorf(http.StatusUnsupportedMediaType, "%s is a %s file: only pages and text are read", page.URL, kind)
	}
	text = strings.ToValidUTF8(text, "")
	s.saw(taskOf(r.Context()).Name, append(linkPattern.FindAllString(text, -1), page.URL)...)
	page.Length = len(text)
	if offset > len(text) {
		return errorf(http.StatusBadRequest, "offset: the text has %d characters", len(text))
	}
	end := min(offset+pageChunk, len(text))
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	page.Text = text[offset:end]
	if end < len(text) {
		page.Next = end
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

// readable is a page's title and its main content as Markdown, without
// navigation, ads and footers; all of it when no main content stands out.
func readable(body []byte, at *url.URL) (string, string, error) {
	domain := at.Scheme + "://" + at.Host
	article, err := readability.FromReader(bytes.NewReader(body), at)
	if err != nil || article.Node == nil {
		md, err := htmltomarkdown.ConvertString(string(body), converter.WithDomain(domain))
		return "", md, err
	}
	md, err := htmltomarkdown.ConvertNode(article.Node, converter.WithDomain(domain))
	return article.Title(), string(md), err
}

// publicClient reaches public addresses only, on ports 80 and 443: the
// check runs on the address each connection dials, after DNS and on every
// redirect, so no name leads an agent into the cell, the mesh, a machine's
// network or a cloud's metadata service. No proxy, no cookies.
func publicClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if !public(ap.Addr()) {
			return fmt.Errorf("%s is no public address", ap.Addr())
		}
		if p := ap.Port(); p != 80 && p != 443 {
			return fmt.Errorf("port %d: pages are read on ports 80 and 443 only", p)
		}
		return nil
	}}
	return &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second, MaxResponseHeaderBytes: 64 << 10},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("more than 5 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("a redirect to %s", req.URL.Scheme)
			}
			return nil
		},
	}
}

// notPublic are ranges that IsGlobalUnicast and IsPrivate let through: the
// shared address space (the mesh's addresses), benchmarks, IETF and
// documentation ranges, and NAT64, which can lead to any of them.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
