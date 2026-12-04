package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// Outside MCP servers (E-163): MCP servers outside the cell whose tools the
// cell's agents call. An admin registers one with the agents that may call
// it and the tools found to only read; the agents call only those.

// mcpServersSecret holds each server's endpoint and token under its name,
// as JSON {url, token}: an endpoint may carry a key in its path or query, so
// it is not in the resource, which agents and kubectl read.
const mcpServersSecret = "cell-mcp-servers"

// mcpVersions are the MCP versions the API speaks, the newest first: it
// asks in that one without a session (MCP 2026-07-28) and, if the server
// refuses, opens a session as the older ones have it.
var mcpVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

var (
	mcpTool   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	mcpClient = map[string]any{"name": "cell", "version": "1"}
	// httpToken is a header name (RFC 9110 tchar).
	httpToken = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

type mcpServerView struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Description string   `json:"description"`
	Agents      []string `json:"agents"`
	ReadOnly    []string `json:"readOnly"`
	// Credential tells whether a token goes with each call.
	Credential bool `json:"credential"`
	// Version changes with each change; a change names the one it read.
	Version string `json:"version"`
	// LastCall is how the API's last request of the server went; nil
	// until one since the API started.
	LastCall *mcpLastCall `json:"lastCall,omitempty"`
}

// mcpLastCall is how the last request of a server went: a tool that
// answers with an error, or a JSON-RPC error answer, counts as working: the
// server answered.
type mcpLastCall struct {
	OK    bool      `json:"ok"`
	At    time.Time `json:"at"`
	Error string    `json:"error,omitempty"`
}

// call makes one request of an outside MCP server and keeps how it went
// for the server's dot (E-223), by save: a changed server starts unknown.
// ponytail: in memory, gone at a restart and
// per replica; a status on the resource when that matters.
func (s *Server) call(ctx context.Context, m *cellv1.MCPServer, c remoteCred, method string, params map[string]any) (json.RawMessage, error) {
	res, err := mcpCall(ctx, m, c, method, params)
	if ctx.Err() == nil && !errors.As(err, new(notSent)) { // the caller left, or the cell kept the call: says nothing of the server
		last := mcpLastCall{OK: err == nil || errors.As(err, new(mcpAnswered)), At: time.Now().UTC()}
		if !last.OK {
			last.Error = err.Error()
		}
		s.mcpLast.Store(m.Spec.Endpoint, last)
	}
	return res, err
}

// notSent is a call the cell refused before it went out.
type notSent struct{ error }

func (e notSent) Unwrap() error { return e.error }

func mcpView(m *cellv1.MCPServer, creds map[string]remoteCred) mcpServerView {
	c := creds[m.Name]
	marks := m.Spec.ReadOnly
	if c.ID != m.Spec.Endpoint {
		marks = nil // a change stopped halfway: the marks may be for another endpoint
	}
	return mcpServerView{Name: m.Name, URL: c.URL, Description: m.Spec.Description,
		Agents: orEmpty(m.Spec.Agents), ReadOnly: orEmpty(marks), Credential: c.Token != "",
		Version: m.ResourceVersion}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// listMCPServers lists the outside MCP servers; an agent sees only those
// it may call.
func (s *Server) listMCPServers(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var list cellv1.MCPServerList
	if err := s.Kube.List(r.Context(), &list); err != nil {
		return err
	}
	creds, err := s.creds(r.Context(), mcpServersSecret)
	if err != nil {
		return err
	}
	a := agentOf(r.Context())
	out := []mcpServerView{}
	for i := range list.Items {
		if m := &list.Items[i]; allowed(r.Context(), m.Spec.Allows) {
			v := mcpView(m, creds)
			if last, ok := s.mcpLast.Load(m.Spec.Endpoint); ok {
				l := last.(mcpLastCall)
				v.LastCall = &l
			}
			if a != nil {
				v.URL, v.Version = "", "" // an endpoint may carry a key: agents call by name
			}
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// setMCPServer registers an outside MCP server or changes it. The token
// stays only while the URL does: a new URL needs it again.
func (s *Server) setMCPServer(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		outsideSpec
		ReadOnly []string `json:"readOnly"`
		Version  string   `json:"version"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	name := r.PathValue("name")
	if err := req.check(name, "the server's streamable HTTP endpoint", true); err != nil {
		return err
	}
	if i := slices.IndexFunc(req.ReadOnly, func(t string) bool { return !mcpTool.MatchString(t) }); i >= 0 || len(req.ReadOnly) > 500 {
		return errorf(http.StatusBadRequest, "readOnly: at most 500 names of the server's tools")
	}
	ctx := r.Context()
	remoteMu.Lock()
	defer remoteMu.Unlock()
	var m cellv1.MCPServer
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &m)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	creds, err := s.creds(ctx, mcpServersSecret)
	if err != nil {
		return err
	}
	old, had := creds[name]
	// A save from an older read would undo what changed since, such as an
	// agent's access taken away.
	if req.Version != m.ResourceVersion {
		return errorf(http.StatusConflict, "MCP server %s changed meanwhile: read it again and change what it says now", name)
	}
	// Each save gets a new ID, so the resource and its version change even
	// when only the token does. The resource first, the endpoint after:
	// calls wait until both name the ID.
	c := remoteCred{URL: req.URL, ID: rand.Text()}
	if had && exists && old.URL == req.URL {
		c.Token = old.Token
	}
	if req.Token != nil {
		c.Token = *req.Token
	}
	m.Spec = cellv1.MCPServerSpec{Endpoint: c.ID, Description: req.Description, Agents: req.Agents, ReadOnly: req.ReadOnly}
	if exists {
		err = s.Kube.Update(ctx, &m)
	} else {
		m.Name = name
		err = s.Kube.Create(ctx, &m)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return errorf(http.StatusConflict, "MCP server %s changed meanwhile; try again", name)
	}
	if err != nil {
		return err
	}
	if err := s.setCred(ctx, mcpServersSecret, name, &c); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, mcpView(&m, map[string]remoteCred{name: c}))
	return nil
}

// removeMCPServer removes an outside MCP server, its credential first.
func (s *Server) removeMCPServer(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	remoteMu.Lock()
	defer remoteMu.Unlock()
	if err := s.setCred(r.Context(), mcpServersSecret, name, nil); err != nil {
		return err
	}
	err := s.Kube.Delete(r.Context(), &cellv1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if apierrors.IsNotFound(err) {
		return errorf(http.StatusNotFound, "no MCP server %q", name)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// mcpServer is the server of the path if the caller may call it, with its
// credential.
func (s *Server) mcpServer(ctx context.Context, name string) (*cellv1.MCPServer, remoteCred, error) {
	var m cellv1.MCPServer
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &m)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, remoteCred{}, err
	}
	// An agent not listed learns nothing of it, as in the list.
	if err != nil || !m.DeletionTimestamp.IsZero() || !allowed(ctx, m.Spec.Allows) {
		return nil, remoteCred{}, errorf(http.StatusNotFound, "no MCP server %q", name)
	}
	creds, err := s.creds(ctx, mcpServersSecret)
	if err != nil {
		return nil, remoteCred{}, err
	}
	c, ok := creds[name]
	if !ok || c.URL == "" || c.ID != m.Spec.Endpoint {
		return nil, remoteCred{}, errorf(http.StatusConflict, "MCP server %s is being changed, or its change stopped halfway: try again, or an admin saves it again", name)
	}
	return &m, c, nil
}

// listMCPTools lists all of a server's tools, or the one the query names.
// An agent sees all: it calls those an admin marked read-only and
// proposes calls of the others (E-203).
func (s *Server) listMCPTools(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	m, c, err := s.mcpServer(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	res, err := s.call(r.Context(), m, c, "tools/list", map[string]any{})
	if err != nil {
		return err
	}
	var page struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(res, &page); err != nil {
		return errorf(http.StatusBadGateway, "MCP server %s listed no tools: %v", m.Name, err)
	}
	// A tool whose x-mcp-header MCP does not allow is left out, as MCP wants.
	only := r.URL.Query().Get("tool")
	page.Tools = slices.DeleteFunc(page.Tools, func(raw json.RawMessage) bool {
		var t mcpToolDef
		if json.Unmarshal(raw, &t) != nil {
			return true
		}
		_, err := mcpParams(t.InputSchema)
		return err != nil || only != "" && t.Name != only
	})
	page.Tools = append([]json.RawMessage{}, page.Tools...)
	writeJSON(w, http.StatusOK, page)
	return nil
}

// callMCPTool calls one tool of a server. An agent calls only a tool an
// admin marked read-only: the server's own marks do not count (E-95). It
// proposes a call of another, which a person approves (E-203).
func (s *Server) callMCPTool(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var body struct {
		// Raw, so that a large number reaches the tool as it was written.
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := readJSON(r, &body); err != nil {
		return err
	}
	if body.Arguments == nil {
		body.Arguments = map[string]json.RawMessage{}
	}
	tool := r.PathValue("tool")
	if !mcpTool.MatchString(tool) {
		return errorf(http.StatusBadRequest, "tool: a tool's name, as listMCPTools gives it")
	}
	m, c, err := s.mcpServer(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if agentOf(r.Context()) != nil && !slices.Contains(m.Spec.ReadOnly, tool) {
		args, err := json.Marshal(body.Arguments)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(mcpProposal{Server: m.Name, Tool: tool, Arguments: string(args), Endpoint: m.Spec.Endpoint})
		if err != nil {
			return err
		}
		return s.keepProposal(w, r, "callMCPTool", raw, nil)
	}
	// An approved call goes only to the save of the server it was proposed
	// for, checked on the same read as the token it goes with.
	if want, ok := r.Context().Value(mcpEndpointKey{}).(string); ok && m.Spec.Endpoint != want {
		return errorf(http.StatusConflict, "MCP server %s was saved again after the agent proposed the call: reject it, and the agent may propose it again", m.Name)
	}
	ctx := r.Context()
	if _, approved := ctx.Value(sentKey{}).(func() error); !approved && agentOf(ctx) != nil {
		ctx = context.WithValue(ctx, sentKey{}, func() error { return s.stillOpen(ctx) })
	}
	res, err := s.call(ctx, m, c, "tools/call", map[string]any{"name": tool, "arguments": body.Arguments})
	if err != nil {
		return err
	}
	var out struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(res, &out) == nil && out.IsError {
		actionFailed(r.Context())
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// mcpCall makes one request of an outside MCP server. It asks the server's
// version first with server/discover, which changes nothing, so the request
// itself goes once (MCP 2026-07-28): a server of that version gets it
// without a session, an older one in a session. A request without an
// answer does not go again, as the tool may have run.
// ponytail: one probe per call; keep each URL's version if the round trip matters.
func mcpCall(ctx context.Context, m *cellv1.MCPServer, c remoteCred, method string, params map[string]any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	modern := func(method string, params map[string]any, h http.Header) (json.RawMessage, *rpcError, error) {
		p := maps.Clone(params)
		p["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    mcpVersions[0],
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			"io.modelcontextprotocol/clientInfo":         mcpClient,
		}
		h = h.Clone()
		if h == nil {
			h = http.Header{}
		}
		h.Set("Mcp-Protocol-Version", mcpVersions[0])
		return mcpRequest(ctx, m, c, h, method, p)
	}
	res, refused, err := modern("server/discover", map[string]any{}, nil)
	if err != nil {
		return nil, err
	}
	// The versions the server names: in its discovery, or in its refusal
	// of ours. A server of an older version may discover too.
	var named struct {
		SupportedVersions []string `json:"supportedVersions"`
		Supported         []string `json:"supported"`
	}
	switch {
	case refused == nil:
		_ = json.Unmarshal(res, &named)
	case refused.Code == -32022:
		_ = json.Unmarshal(refused.Data, &named)
	}
	versions := append(named.SupportedVersions, named.Supported...)
	older := slices.ContainsFunc(mcpVersions[1:], func(v string) bool { return slices.Contains(versions, v) })
	stateless := refused == nil && slices.Contains(versions, mcpVersions[0])
	send := modern
	switch {
	case stateless:
	case refused == nil && !older:
		return nil, errorf(http.StatusBadGateway, "MCP server %s speaks none of the versions the cell does", m.Name)
	case refused != nil && (refused.Code == -32020 || refused.Code == -32021 || refused.Code == -32022 && !older):
		// An error of MCP 2026-07-28 (header mismatch, capability, version)
		// comes from a server of that version: no session helps.
		return nil, mcpRefused(m, refused)
	default:
		sid, version, oerr := mcpOpen(ctx, m, c)
		if oerr != nil && refused != nil {
			// Not an older server either: its first answer tells why.
			return nil, mcpRefused(m, refused)
		}
		if oerr != nil {
			return nil, oerr
		}
		session := http.Header{"Mcp-Protocol-Version": {version}}
		if sid != "" {
			session.Set("Mcp-Session-Id", sid)
			defer mcpClose(ctx, m, c, session)
		}
		resp, _, serr := mcpSend(ctx, m, c, session, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
		if serr != nil {
			return nil, serr
		}
		if resp.StatusCode/100 != 2 {
			return nil, errorf(http.StatusBadGateway, "MCP server %s answered HTTP %d to the session's start", m.Name, resp.StatusCode)
		}
		send = func(method string, params map[string]any, _ http.Header) (json.RawMessage, *rpcError, error) {
			return mcpRequest(ctx, m, c, session, method, params)
		}
	}
	// All pages of tools come in the one session: a cursor need not hold in
	// another.
	list := func(p map[string]any) (json.RawMessage, *rpcError, error) { return send("tools/list", p, nil) }
	var h http.Header
	switch {
	case method == "tools/list":
		tools, err := mcpTools(m, list)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"tools": tools})
	case method == "tools/call" && stateless:
		tools, err := mcpTools(m, list)
		if err != nil {
			return nil, err
		}
		if h, err = mcpParamHeaders(m, params, tools); err != nil {
			return nil, err
		}
	}
	if out, ok := ctx.Value(sentKey{}).(func() error); ok {
		if err := out(); err != nil {
			return nil, notSent{err}
		}
	}
	res, refused, err = send(method, params, h)
	if err == nil && refused != nil {
		err = mcpRefused(m, refused)
	}
	return res, err
}

// mcpProposal is a call of a tool not marked read-only that an agent
// proposes (E-203). Arguments are JSON text, so that a person sees a large
// number with all its digits. Endpoint is the ID of the server's save it
// was proposed for: a person approves no call to a server saved since.
type mcpProposal struct {
	Server    string `json:"server"`
	Tool      string `json:"tool"`
	Arguments string `json:"arguments"`
	Endpoint  string `json:"endpoint"`
}

// mcpEndpointKey holds the endpoint ID an approved call must go to.
type mcpEndpointKey struct{}

// mcpApproval makes the call an approved proposal names.
func mcpApproval(_ *Server, r *http.Request, values []byte) (*http.Request, error) {
	var q mcpProposal
	if err := json.Unmarshal(values, &q); err != nil {
		return nil, fmt.Errorf("proposed MCP call: %w", err)
	}
	body, err := json.Marshal(map[string]json.RawMessage{"arguments": json.RawMessage(q.Arguments)})
	if err != nil {
		return nil, fmt.Errorf("proposed MCP call: %w", err)
	}
	r = r.WithContext(context.WithValue(r.Context(), mcpEndpointKey{}, q.Endpoint))
	r.SetPathValue("name", q.Server)
	r.SetPathValue("tool", q.Tool)
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	affects(r.Context(), "mcp-server/"+q.Server, "tool/"+q.Tool)
	return r, nil
}

// toolAnswer bounds the part of a tool's answer an approval tells the
// agent: a reply holds at most maxAsk characters.
const toolAnswer = 3500

// mcpDone tells the agent the tool's answer, as the tool's, not as the
// words of the person who approved the call.
// ponytail: cuts a longer answer; the agent reads more with a read-only tool.
func mcpDone(_ context.Context, _ *Server, answer []byte) (string, error) {
	var out struct {
		IsError bool `json:"isError"`
	}
	_ = json.Unmarshal(answer, &out)
	what := "the tool ran"
	if out.IsError {
		what = "the tool ran and reported an error"
	}
	a := []rune(strings.TrimSpace(string(answer)))
	if len(a) > toolAnswer {
		a = append(a[:toolAnswer], []rune(" [cut]")...)
	}
	return what + "; it answered: " + string(a), nil
}

type mcpToolDef struct {
	Name        string `json:"name"`
	InputSchema any    `json:"inputSchema"`
}

// mcpParamHeaders mirrors the arguments that a tool's schema marks with
// x-mcp-header into Mcp-Param headers, as MCP 2026-07-28 wants them, so
// that a proxy before the server can route by them.
// ponytail: lists the tools on each call; keep the schemas per URL if the round trips matter.
func mcpParamHeaders(m *cellv1.MCPServer, params map[string]any, tools []json.RawMessage) (http.Header, error) {
	tool, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]json.RawMessage)
	for _, raw := range tools {
		var t mcpToolDef
		if json.Unmarshal(raw, &t) != nil || t.Name != tool {
			continue
		}
		paths, err := mcpParams(t.InputSchema)
		if err != nil {
			return nil, errorf(http.StatusBadGateway, "MCP server %s: tool %s is not valid MCP: %v", m.Name, tool, err)
		}
		h := http.Header{}
		for name, path := range paths {
			if v, ok := mcpArg(args, path); ok {
				h.Set("Mcp-Param-"+name, mcpHeaderValue(v))
			}
		}
		return h, nil
	}
	return nil, nil // not listed: the server's answer to the call tells
}

// mcpTools lists all of a server's tools, page after page, at most 20.
func mcpTools(m *cellv1.MCPServer, list func(map[string]any) (json.RawMessage, *rpcError, error)) ([]json.RawMessage, error) {
	all := []json.RawMessage{}
	p := map[string]any{}
	for range 20 {
		res, refused, err := list(p)
		if err != nil {
			return nil, err
		}
		if refused != nil {
			return nil, mcpRefused(m, refused)
		}
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return nil, errorf(http.StatusBadGateway, "MCP server %s listed no tools: %v", m.Name, err)
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		p = map[string]any{"cursor": page.NextCursor}
	}
	return nil, errorf(http.StatusBadGateway, "MCP server %s lists more than 20 pages of tools", m.Name)
}

// mcpParams gives, for each x-mcp-header of a tool's input schema, the
// path of property names to its argument. An annotation MCP does not
// allow (not reached through properties alone, not a string, integer or
// boolean, a name twice) makes the tool invalid.
func mcpParams(schema any) (map[string][]string, error) {
	out := map[string][]string{}
	var walk func(v any, path []string, reachable bool) error
	walk = func(v any, path []string, reachable bool) error {
		switch v := v.(type) {
		case []any:
			for _, c := range v {
				if err := walk(c, path, false); err != nil {
					return err
				}
			}
		case map[string]any:
			if h, ok := v["x-mcp-header"]; ok {
				name, _ := h.(string)
				typ, _ := v["type"].(string)
				if !reachable || len(path) == 0 || !httpToken.MatchString(name) || !slices.Contains([]string{"string", "integer", "boolean"}, typ) ||
					slices.ContainsFunc(slices.Collect(maps.Keys(out)), func(k string) bool { return strings.EqualFold(k, name) }) {
					return fmt.Errorf("x-mcp-header %q at %q", name, strings.Join(path, "."))
				}
				out[name] = path
			}
			for k, c := range v {
				props, ok := c.(map[string]any)
				if k != "properties" || !ok {
					if err := walk(c, path, false); err != nil {
						return err
					}
					continue
				}
				for p, s := range props {
					if err := walk(s, append(slices.Clone(path), p), reachable); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return out, walk(schema, nil, true)
}

// mcpArg is the argument at path as a header gives it; a missing or null
// one has none.
func mcpArg(args map[string]json.RawMessage, path []string) (string, bool) {
	raw := args[path[0]]
	for _, p := range path[1:] {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return "", false
		}
		raw = obj[p]
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "", false
	}
	switch v := v.(type) {
	case string:
		return v, true
	case bool, float64:
		return string(bytes.TrimSpace(raw)), true // a number as written
	}
	return "", false
}

// mcpHeaderValue is v as a header carries it: plain ASCII as it is, else
// Base64 between the markers MCP gives.
func mcpHeaderValue(v string) string {
	if v == strings.Trim(v, " \t") && (!strings.HasPrefix(v, "=?base64?") || !strings.HasSuffix(v, "?=")) &&
		!strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// mcpRefused names the server's error code, not its text: the text may
// echo the endpoint, which may carry a key.
func mcpRefused(m *cellv1.MCPServer, e *rpcError) error {
	err := errorf(http.StatusBadGateway, "MCP server %s refused: error %d", m.Name, e.Code)
	if e.Code < 0 { // a JSON-RPC error, not an HTTP status
		return mcpAnswered{err}
	}
	return err
}

// mcpAnswered is a JSON-RPC error answer, such as for an unknown tool or a
// wrong argument: the server works, the request did not.
type mcpAnswered struct{ err *Error }

func (e mcpAnswered) Error() string { return e.err.Error() }
func (e mcpAnswered) Unwrap() error { return e.err }

// mcpIDs numbers the requests, so no ID comes twice in a session.
var mcpIDs atomic.Int64

// mcpRequest sends one request, with the method and the tool's name in
// headers as MCP 2026-07-28 wants them. refused is the server's error
// answer: a JSON-RPC error, or an HTTP 4xx as its status code; err is no answer.
func mcpRequest(ctx context.Context, m *cellv1.MCPServer, c remoteCred, h http.Header, method string, params map[string]any) (json.RawMessage, *rpcError, error) {
	h = h.Clone()
	h.Set("Mcp-Method", method)
	if name, ok := params["name"].(string); ok {
		h.Set("Mcp-Name", name) // a tool's name is plain ASCII (mcpTool)
	}
	resp, data, err := mcpSend(ctx, m, c, h, map[string]any{"jsonrpc": "2.0", "id": mcpIDs.Add(1), "method": method, "params": params})
	if err != nil {
		return nil, nil, err
	}
	msg, ok := mcpMessage(resp.Header.Get("Content-Type"), data)
	switch {
	case ok && msg.Error != nil:
		return nil, msg.Error, nil
	case resp.StatusCode/100 == 4:
		return nil, &rpcError{Code: resp.StatusCode}, nil
	case !ok:
		return nil, nil, errorf(http.StatusBadGateway, "MCP server %s gave no MCP answer", m.Name)
	}
	return msg.Result, nil, nil
}

// mcpOpen opens a session as MCP before 2026-07-28 has it. A server
// without sessions gives no id.
func mcpOpen(ctx context.Context, m *cellv1.MCPServer, c remoteCred) (sid, version string, err error) {
	params := map[string]any{"protocolVersion": mcpVersions[1], "capabilities": map[string]any{}, "clientInfo": mcpClient}
	resp, data, err := mcpSend(ctx, m, c, http.Header{}, map[string]any{"jsonrpc": "2.0", "id": mcpIDs.Add(1), "method": "initialize", "params": params})
	if err != nil {
		return "", "", err
	}
	msg, ok := mcpMessage(resp.Header.Get("Content-Type"), data)
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if !ok || msg.Error != nil || json.Unmarshal(msg.Result, &init) != nil || !slices.Contains(mcpVersions[1:], init.ProtocolVersion) {
		return "", "", errorf(http.StatusBadGateway, "MCP server %s opened no session in a version the cell speaks", m.Name)
	}
	return resp.Header.Get("Mcp-Session-Id"), init.ProtocolVersion, nil
}

// mcpClose ends a session. The server ends it anyway in time, and may not
// let a client end it, so its answer does not matter.
func mcpClose(ctx context.Context, m *cellv1.MCPServer, c remoteCred, h http.Header) {
	// The session ends even when the call ran out of time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.URL, nil)
	if err != nil {
		return
	}
	req.Header = h.Clone()
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if resp, err := remoteClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

// mcpSend posts one JSON-RPC message to the server, with the token if it
// has one, and reads at most 1 MiB of the answer. A server error or a
// redirect is no answer.
func mcpSend(ctx context.Context, m *cellv1.MCPServer, c remoteCred, h http.Header, msg map[string]any) (*http.Response, []byte, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header = h.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := remoteClient.Do(req)
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		err = ue.Err // without the URL, which may carry a key
	}
	if err != nil {
		return nil, nil, errorf(http.StatusBadGateway, "MCP server %s did not answer: %v", m.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := mcpBody(resp, 1<<20+1)
	if err != nil {
		return nil, nil, errorf(http.StatusBadGateway, "MCP server %s: %v", m.Name, err)
	}
	if len(data) > 1<<20 {
		return nil, nil, errorf(http.StatusBadGateway, "MCP server %s answered more than 1 MiB", m.Name)
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode/100 != 4 {
		return nil, nil, errorf(http.StatusBadGateway, "MCP server %s answered HTTP %d", m.Name, resp.StatusCode)
	}
	return resp, data, nil
}
