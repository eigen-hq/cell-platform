package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// appToolsClient calls the gateway's listener for the API. A tool may take a
// while; it does not follow redirects.
var appToolsClient = &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// listAppTools lists the tools of an app's MCP endpoint (E-143), a page
// at a time: the answer's nextCursor is the next call's cursor.
func (s *Server) listAppTools(w http.ResponseWriter, r *http.Request, c *Caller) error {
	params := map[string]any{}
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		params["cursor"] = cursor
	}
	res, err := s.appTool(r, c, "tools/list", params)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// callAppTool calls one tool of an app's MCP endpoint (E-143).
func (s *Server) callAppTool(w http.ResponseWriter, r *http.Request, c *Caller) error {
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
	if c.Role == RoleAgent {
		read, err := s.harmless(r, c, r.PathValue("tool"))
		if err != nil {
			return err
		}
		// A read repeats after a restart; a tool that adds runs once (E-184).
		if ran := taskOf(r.Context()).Ran; ran != "" && !read {
			return errorf(http.StatusConflict, "%s", ran)
		}
	}
	res, err := s.appTool(r, c, "tools/call", map[string]any{"name": r.PathValue("tool"), "arguments": body.Arguments})
	if err != nil {
		return err
	}
	// The tool ran and said it failed: the caller gets its answer, the
	// record says it failed.
	var out struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(res, &out) == nil && out.IsError {
		actionFailed(r.Context())
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// harmless refuses a tool the app does not mark as read-only or as only
// adding: an agent does not destroy data, a person decides that (E-95).
// Without the marks MCP counts a tool as destructive. The marks are the
// app's own, the app that runs the tool anyway. read tells a tool that
// only reads.
func (s *Server) harmless(r *http.Request, c *Caller, tool string) (read bool, err error) {
	params := map[string]any{}
	for range 50 {
		res, err := s.appTool(r, c, "tools/list", params)
		if err != nil {
			return false, err
		}
		var page struct {
			Tools []struct {
				Name        string `json:"name"`
				Annotations struct {
					ReadOnly    bool  `json:"readOnlyHint"`
					Destructive *bool `json:"destructiveHint"`
				} `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return false, errorf(http.StatusBadGateway, "app %s listed no tools: %v", r.PathValue("name"), err)
		}
		for _, t := range page.Tools {
			if t.Name != tool {
				continue
			}
			if a := t.Annotations; a.ReadOnly || a.Destructive != nil && !*a.Destructive {
				return a.ReadOnly, nil
			}
			return false, errorf(http.StatusForbidden, "tool %s of app %s may destroy data, so a person calls it, not an agent", tool, r.PathValue("name"))
		}
		if page.NextCursor == "" {
			break
		}
		params = map[string]any{"cursor": page.NextCursor}
	}
	return false, errorf(http.StatusNotFound, "app %s has no tool %s", r.PathValue("name"), tool)
}

// appTool sends one MCP request to the app as the person the call is for:
// an agent's requester, or the caller. The gateway's listener for the API
// passes the username header to the app, so the app applies that person's
// rights; the API first checks they may use the app at all (E-144).
func (s *Server) appTool(r *http.Request, c *Caller, method string, params any) (json.RawMessage, error) {
	ctx := r.Context()
	app, err := s.app(ctx, r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	if app.Spec.MCP == nil || app.Status.MCPEndpoint == "" {
		return nil, errorf(http.StatusNotFound, "app %s has no MCP endpoint", app.Name)
	}
	person := c.Username
	if c.Role == RoleAgent {
		task := taskOf(ctx)
		if task.Requester.Kind != "Human" {
			return nil, errorf(http.StatusForbidden, "task %s was not opened by a person, so it gets no app tools", task.Name)
		}
		// The account's name now: a renamed person keeps their login, and a
		// name given to someone else since is not theirs (E-234).
		u, err := s.requesterOf(ctx, task.Requester)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, errorf(http.StatusForbidden, "task %s works for %s, who has no active account", task.Name, task.Requester.Name)
		}
		person = u.Username
	}
	ok, err := s.mayUse(ctx, person, app)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errorf(http.StatusForbidden, "%s may not use app %s", person, app.Name)
	}
	actionDetail(ctx, "for "+person)
	base := s.AppTools
	if base == "" {
		base = fmt.Sprintf("http://cell-mcp.%s.svc.cluster.local:%d", cell.SystemNamespace, cell.AppToolsPort)
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/apps/"+app.Name+"/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	req.Header.Set(cell.UserHeader, person)
	res, err := appToolsClient.Do(req)
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "app %s: %v", app.Name, err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := mcpBody(res, 1<<20)
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "app %s: %v", app.Name, err)
	}
	if res.StatusCode/100 != 2 {
		return nil, errorf(http.StatusBadGateway, "app %s answered %d: %.200s", app.Name, res.StatusCode, data)
	}
	msg, ok := mcpMessage(res.Header.Get("Content-Type"), data)
	if !ok {
		return nil, errorf(http.StatusBadGateway, "app %s answered no MCP message", app.Name)
	}
	if msg.Error != nil {
		return nil, errorf(http.StatusBadGateway, "app %s: %s (%d)", app.Name, msg.Error.Message, msg.Error.Code)
	}
	return msg.Result, nil
}

// mcpBody reads at most limit bytes of an MCP server's answer. A server
// may keep an event stream open after its answer, so reading stops there.
func mcpBody(res *http.Response, limit int64) ([]byte, error) {
	r := &io.LimitedReader{R: res.Body, N: limit}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return io.ReadAll(r)
	}
	var data []byte
	event := 0 // where the event being read starts
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, int(limit)+1)
	for sc.Scan() {
		data = append(append(data, sc.Bytes()...), '\n')
		if len(sc.Bytes()) > 0 {
			continue
		}
		if _, ok := mcpMessage("text/event-stream", data[event:]); ok {
			break
		}
		event = len(data)
	}
	return data, sc.Err()
}

// mcpAnswer is an MCP server's answer to a request: a result or an error.
type mcpAnswer struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// mcpMessage reads an MCP server's answer. A streamable HTTP endpoint may
// answer as an event stream, with notifications before the answer: the
// answer is the first event whose data, its data lines joined, carries a
// result or an error.
func mcpMessage(contentType string, data []byte) (mcpAnswer, bool) {
	answer := func(data []byte) (mcpAnswer, bool) {
		var msg mcpAnswer
		return msg, json.Unmarshal(data, &msg) == nil && (msg.Result != nil || msg.Error != nil)
	}
	if !strings.HasPrefix(contentType, "text/event-stream") {
		return answer(data)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, len(data)+1)
	var lines []string
	for {
		more := sc.Scan()
		if more && sc.Text() != "" {
			if rest, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				lines = append(lines, strings.TrimPrefix(rest, " "))
			}
			continue
		}
		// An event ends with an empty line, the last one with the stream.
		if msg, ok := answer([]byte(strings.Join(lines, "\n"))); ok {
			return msg, true
		}
		if !more {
			return mcpAnswer{}, false
		}
		lines = nil
	}
}
