package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

func TestMCPServers(t *testing.T) {
	other := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask", "diagnose"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	otherWork := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "other-work"},
		Spec:   cellv1.TaskSpec{Kind: "ask", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: "cell-agent-other.other-1"}}
	// The task in which an agent proposes calls of tools not marked read-only.
	mcpWork := pendingTask("mcp-work")
	mcpWork.UID = "u-mcp"
	mcpWork.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	h := newHarness(t, other, otherWork, mcpWork)

	// Two servers: /old speaks MCP 2025-11-25 in a session and answers
	// tools/list as an event stream; /new speaks 2026-07-28 without one.
	type seen struct{ path, auth, method, session string }
	var calls []seen
	var called []string   // each tools/call: its tool and arguments
	var onCall func()     // runs as a tools/call arrives
	var onDiscover func() // runs as a server/discover arrives
	sessions := map[string]bool{}
	// repo mirrors two arguments into headers; broken marks one MCP does not allow.
	// /old gives them in two pages, with a cursor that holds only in its session.
	page1 := `{"name":"search","description":"Finds pages."},{"name":"wipe","annotations":{"readOnlyHint":true}}`
	page2 := `{"name":"repo","inputSchema":{"type":"object","properties":{"owner":{"type":"string","x-mcp-header":"Owner"},"ref":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"}}}}}},` +
		`{"name":"broken","inputSchema":{"type":"object","properties":{"list":{"type":"array","items":{"type":"string","x-mcp-header":"Item"}}}}}`
	tools := `{"tools":[` + page1 + `,` + page2 + `]}`
	session := 0
	ids := map[string]bool{}
	mcp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string                     `json:"name"`
				Cursor    string                     `json:"cursor"`
				Arguments map[string]json.RawMessage `json:"arguments"`
				Meta      map[string]json.RawMessage `json:"_meta"`
			} `json:"params"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &req)
		endpoint := r.URL.RequestURI()
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/key-123") // a key in the path, as some hosts give one
		sid := r.Header.Get("Mcp-Session-Id")
		// A request ID comes once in a session.
		reused := req.ID != nil && ids[string(req.ID)]
		if req.ID != nil {
			ids[string(req.ID)] = true
		}
		if r.Method == http.MethodDelete {
			req.Method = "DELETE"
		}
		calls = append(calls, seen{r.URL.Path, r.Header.Get("Authorization"), req.Method, sid})
		if req.Method == "tools/call" {
			args, _ := json.Marshal(req.Params.Arguments)
			called = append(called, req.Params.Name+" "+string(args))
			if onCall != nil {
				onCall()
			}
		}
		if req.Method == "server/discover" && onDiscover != nil {
			onDiscover()
		}
		refuse := func(code int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":%d,"message":%q}}`, code, msg)
		}
		result := func(res string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`+res+`}`)
		}
		answer := `{"content":[{"type":"text","text":"found"}]}`
		if req.Params.Name == "fail" {
			answer = `{"content":[{"type":"text","text":"down"}],"isError":true}`
		}
		switch r.URL.Path {
		case "/old", "/sdk", "/strict":
			switch {
			case req.Method == "server/discover" && r.URL.Path == "/sdk":
				result(`{"resultType":"complete","supportedVersions":["2025-11-25","2025-06-18"],"capabilities":{"tools":{}},"ttlMs":0,"cacheScope":"public"}`)
			case req.Method == "server/discover" && r.URL.Path == "/strict":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32022,"message":"unsupported","data":{"supported":["2025-11-25"],"requested":"2026-07-28"}}}`)
			case req.Method == "initialize":
				session++
				ids = map[string]bool{string(req.ID): true}
				w.Header().Set("Mcp-Session-Id", "s-1")
				result(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"old","version":"1"}}`)
			case req.Method == "DELETE":
				delete(sessions, sid)
			case sid != "s-1" || r.Header.Get("Mcp-Protocol-Version") != "2025-11-25":
				refuse(-32000, "Bad Request: no valid session")
			case req.Method == "notifications/initialized":
				sessions[sid] = true
				w.WriteHeader(http.StatusAccepted)
			case !sessions[sid]:
				refuse(-32000, "not initialized")
			case reused:
				refuse(-32600, "an ID used before in this session")
			case req.Method == "tools/list" && req.Params.Cursor != "" && req.Params.Cursor != fmt.Sprint(session):
				refuse(-32602, "a cursor of another session")
			case req.Method == "tools/list":
				page := `{"tools":[` + page1 + `],"nextCursor":"` + fmt.Sprint(session) + `"}`
				if req.Params.Cursor != "" {
					page = `{"tools":[` + page2 + `]}`
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\ndata: \"result\":"+page+"}\n\n") // the answer on two data lines
				w.(http.Flusher).Flush()
				<-r.Context().Done() // the stream stays open after the answer
			case req.Params.Name == "slow" || req.Params.Name == "hang":
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			default:
				result(answer)
			}
		case "/new":
			version := string(req.Params.Meta["io.modelcontextprotocol/protocolVersion"])
			switch {
			case req.Method == "initialize":
				refuse(-32601, "no initialize in this version")
			case version != `"2026-07-28"` || r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" || req.Params.Meta["io.modelcontextprotocol/clientCapabilities"] == nil:
				refuse(-32022, "unsupported protocol version")
			case r.Header.Get("Mcp-Method") != req.Method || req.Method == "tools/call" && r.Header.Get("Mcp-Name") != req.Params.Name:
				refuse(-32020, "headers do not match the body")
			case req.Method == "tools/call" && req.Params.Name == "repo" &&
				(r.Header.Get("Mcp-Param-Owner") != "=?base64?"+base64.StdEncoding.EncodeToString([]byte("Zoë"))+"?=" || r.Header.Get("Mcp-Param-N") != "7"):
				refuse(-32020, "Mcp-Param headers do not match the body")
			case req.Method == "server/discover":
				result(`{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"ttlMs":0,"cacheScope":"public"}`)
			case req.Params.Arguments != nil && string(req.Params.Arguments["id"]) != "" && string(req.Params.Arguments["id"]) != "12345678901234567890":
				refuse(-32602, "the id lost its digits")
			case req.Method == "tools/list":
				result(tools)
			default:
				result(answer)
			}
		case "/future":
			refuse(-32022, "unsupported protocol version at "+endpoint)
		default:
			http.Redirect(w, r, "/new", http.StatusFound)
		}
	}))
	t.Cleanup(mcp.Close)
	client0 := remoteClient
	remoteClient = &http.Client{Transport: mcp.Client().Transport, CheckRedirect: client0.CheckRedirect}
	t.Cleanup(func() { remoteClient = client0 })
	wait0 := remoteWait
	t.Cleanup(func() { remoteWait = wait0 })
	remoteWait = 2 * time.Second // a stream kept open must not hold a call

	// put saves over the version it read last, unless body names one.
	version := ""
	put := func(body map[string]any) (int, any) {
		t.Helper()
		if _, ok := body["version"]; !ok {
			body["version"] = version
		}
		code, out := h.do("PUT", "/v0/mcp-servers/docs", "admin", body)
		if code == 200 {
			version = field(out, "version").(string)
		}
		return code, out
	}
	for _, bad := range []map[string]any{
		{"url": "http://docs.example/mcp"},
		{"url": mcp.URL + "/old", "readOnly": []string{"no spaces"}},
	} {
		if code, _ := put(bad); code != 400 {
			t.Fatalf("register %v: %d, want 400", bad, code)
		}
	}
	old := mcp.URL + "/key-123/old"
	if code, body := put(map[string]any{"url": old, "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 || field(body, "credential") != true {
		t.Fatalf("register: %d %v", code, body)
	}
	// A save from an older read gives no access back that was taken away,
	// and a change of the endpoint alone is a change too.
	stale := version
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}}); code != 200 {
		t.Fatalf("change: %d", code)
	}
	if code, _ := put(map[string]any{"url": old, "agents": []string{"ops", "other"}, "readOnly": []string{"search"}, "version": stale}); code != 409 {
		t.Fatalf("stale save: %d, want 409", code)
	}
	stale = version
	if code, _ := put(map[string]any{"url": old + "?x=1", "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 {
		t.Fatalf("new endpoint: %d", code)
	}
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "version": stale}); code != 409 {
		t.Fatalf("stale save after a new endpoint: %d, want 409", code)
	}
	if code, body := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 || field(body, "url") != old {
		t.Fatalf("back to the endpoint: %d %v", code, body)
	}
	var res cellv1.MCPServer
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "docs"}, &res); err != nil {
		t.Fatal(err)
	}
	// The endpoint and its key are only in the Secret, not in what kubectl shows.
	if raw, _ := json.Marshal(res); strings.Contains(string(raw), "key-123") {
		t.Fatalf("the resource shows the endpoint: %s", raw)
	}
	// A save that changes only the token changes the resource too, so its version changes.
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 {
		t.Fatalf("token: %d", code)
	}
	endpoint := res.Spec.Endpoint
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "docs"}, &res); err != nil || res.Spec.Endpoint == endpoint {
		t.Fatalf("a new token left the resource as it was: %v", err)
	}
	if code, _ := h.do("PUT", "/v0/mcp-servers/docs", "agent", map[string]any{"url": old}); code != 403 {
		t.Fatalf("an agent registers: %d, want 403", code)
	}

	// Only listed agents see it, and nobody sees its token.
	code, body := h.do("GET", "/v0/mcp-servers", "agent", nil)
	if raw, _ := json.Marshal(body); code != 200 || field(nth(body, 0), "name") != "docs" || strings.Contains(string(raw), "t1") || strings.Contains(string(raw), "key-123") {
		t.Fatalf("list for ops: %d %s", code, raw)
	}
	h.agentTask = "other-work"
	if code, body := h.do("GET", "/v0/mcp-servers", "agent-other", nil); code != 200 || len(body.([]any)) != 0 {
		t.Fatalf("list for other: %d %v", code, body)
	}
	for _, path := range []string{"/v0/mcp-servers/docs/tools", "/v0/mcp-servers/docs/tools/search"} {
		method := map[bool]string{true: "POST", false: "GET"}[strings.HasSuffix(path, "search")]
		if code, _ := h.do(method, path, "agent-other", map[bool]any{true: map[string]any{}}[method == "POST"]); code != 404 {
			t.Fatalf("%s %s by an agent not listed: %d, want 404", method, path, code)
		}
	}
	h.agentTask = agentWork
	if len(calls) != 0 {
		t.Fatalf("an agent not listed reached the server: %v", calls)
	}

	// While the resource and its endpoint name different IDs, a change is
	// under way or stopped halfway: no call goes until an admin saves again.
	var secret corev1.Secret
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: cell.SystemNamespace, Name: mcpServersSecret}, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["docs"] = []byte(`{"url":"` + old + `?x=1","token":"t1","id":"other"}`)
	if err := h.kube.Update(context.Background(), &secret); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{}); code != 409 || len(calls) != 0 {
		t.Fatalf("halfway: %d, want 409; the server saw %v", code, calls)
	}
	// Its marks may be for the other endpoint: a form shows none, so a save sets them anew.
	if code, body := h.do("GET", "/v0/mcp-servers", "admin", nil); code != 200 || len(field(nth(body, 0), "readOnly").([]any)) != 0 {
		t.Fatalf("halfway list: %d %v", code, body)
	}
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 {
		t.Fatalf("saved again: %d", code)
	}

	// An agent sees all tools, and calls only those the admin marked,
	// whatever the server says of them; the old server gets its session.
	code, body = h.do("GET", "/v0/mcp-servers/docs/tools", "agent", nil)
	if code != 200 || len(field(body, "tools").([]any)) != 3 {
		t.Fatalf("tools for an agent: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/mcp-servers/docs/tools", "admin", nil); code != 200 || len(field(body, "tools").([]any)) != 3 {
		t.Fatalf("tools for an admin: %d %v", code, body)
	}
	// One tool by name, as the list of all may be long.
	for _, c := range []struct{ token, tool string }{{"agent", "search"}, {"agent", "wipe"}, {"admin", "repo"}} {
		code, body := h.do("GET", "/v0/mcp-servers/docs/tools?tool="+c.tool, c.token, nil)
		got := field(body, "tools").([]any)
		if code != 200 || len(got) != 1 || field(got[0], "name") != c.tool {
			t.Fatalf("tool %s for %s: %d %v", c.tool, c.token, code, body)
		}
	}
	calls = nil
	code, body = h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{"arguments": map[string]any{"q": "vpn"}})
	if code != 200 || fmt.Sprint(body) != "map[content:[map[text:found type:text]]]" {
		t.Fatalf("call: %d %v", code, body)
	}
	want := []seen{{"/old", "Bearer t1", "server/discover", ""}, {"/old", "Bearer t1", "initialize", ""},
		{"/old", "Bearer t1", "notifications/initialized", "s-1"}, {"/old", "Bearer t1", "tools/call", "s-1"}, {"/old", "Bearer t1", "DELETE", "s-1"}}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("the server saw %v, want %v", calls, want)
	}
	// A call the agent made in parallel marks the task private while this
	// one waits for the server: it does not go (E-236).
	mark := func(private bool) {
		var work cellv1.Task
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: agentWork}, &work); err != nil {
			t.Error(err)
			return
		}
		work.Status.Private = private
		if err := h.kube.Status().Update(context.Background(), &work); err != nil {
			t.Error(err)
		}
	}
	calls, onDiscover = nil, func() { mark(true) }
	code, body = h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{"arguments": map[string]any{"q": "vpn"}})
	onDiscover = nil
	if code != 403 || slices.ContainsFunc(calls, func(c seen) bool { return c.method == "tools/call" }) {
		t.Fatalf("call after a parallel private read: %d %v, the server saw %v", code, body, calls)
	}
	// The cell kept that call: it says nothing of the server.
	if code, body := h.do("GET", "/v0/mcp-servers", "admin", nil); code != 200 || field(field(nth(body, 0), "lastCall"), "ok") != true {
		t.Errorf("server after a call the cell kept: %d %v", code, body)
	}
	mark(false)

	// An agent proposes a call of a tool not marked read-only: a person
	// approves it, and it goes once, with the arguments as written.
	ctx := context.Background()
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Actions = mem, mem
	if err := mem.Append(ctx, "u-mcp", 0, []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}); err != nil {
		t.Fatal(err)
	}
	h.agentTask = "mcp-work"
	work := func() *cellv1.Task {
		var tk cellv1.Task
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "mcp-work"}, &tk); err != nil {
			t.Fatal(err)
		}
		return &tk
	}
	phase := func(p cellv1.RunPhase) {
		tk := work()
		tk.Status.Phase = p
		if err := h.kube.Status().Update(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	// heard is what the agent's model reads after an approval: the
	// approver's reply, and what came back as the result of a call.
	heard := func(step any) (reply, result string) {
		if r := work().Status.Reply; r != nil {
			reply = r.Text
		}
		items, err := mem.Items(ctx, "u-mcp")
		if err != nil || len(items) < 2 {
			t.Fatalf("transcript: %v, %d items", err, len(items))
		}
		id := fmt.Sprintf(`"callId":"approved-%v"`, step)
		call, out := string(items[len(items)-2].Item), string(items[len(items)-1].Item)
		if !strings.Contains(call, `"type":"function_call"`) || !strings.Contains(call, id) || !strings.Contains(call, `"name":"callMCPTool"`) ||
			!strings.Contains(out, `"type":"function_call_output"`) || !strings.Contains(out, id) {
			t.Fatalf("the approved call in the transcript: %s %s", call, out)
		}
		return reply, out
	}
	propose := func(tool, args string) any {
		t.Helper()
		phase(cellv1.RunRunning)
		calls = nil
		code, body := h.do("POST", "/v0/mcp-servers/docs/tools/"+tool, "agent", json.RawMessage(`{"arguments":`+args+`}`))
		if code != 202 || field(body, "operation") != "callMCPTool" || field(body, "values", "tool") != tool || field(body, "values", "arguments") != args || len(calls) != 0 {
			t.Fatalf("propose %s: %d %v, the server saw %v", tool, code, body, calls)
		}
		phase(cellv1.RunWaitingForInput)
		return field(body, "step")
	}
	approve := func(step any) (int, any) {
		t.Helper()
		calls, called = nil, nil
		return h.do("POST", "/v0/tasks/mcp-work/proposal/approve", "admin", map[string]any{"step": step})
	}
	step := propose("wipe", `{"id":12345678901234567890}`)
	// The proposal is marked sent before the call goes out, so a restart of
	// the API does not send it twice, and the platform still tells the task
	// no news while it runs.
	onCall = func() {
		var tk cellv1.Task
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "mcp-work"}, &tk); err != nil || tk.Status.Proposal == nil ||
			tk.Status.Proposal.Sent == nil || !tk.Status.Approving(h.server.now()) {
			t.Errorf("as the call went out: %v, proposal %+v", err, tk.Status.Proposal)
		}
	}
	if code, body := approve(step); code != 200 || field(body, "proposal") != nil ||
		fmt.Sprint(called) != `[wipe {"id":12345678901234567890}]` {
		t.Fatalf("approve: %d %v, the server got %v", code, body, called)
	}
	// The tool's answer is a call's result, never the approver's words.
	if reply, result := heard(step); strings.Contains(reply, "found") || !strings.Contains(reply, fmt.Sprintf("approved-%v", step)) || !strings.Contains(result, "found") {
		t.Fatalf("the agent heard %q and %s", reply, result)
	}
	onCall = nil
	// Another agent that may take the task reads neither the tool's answer
	// nor a proposal's arguments.
	for _, path := range []string{"/v0/tasks/mcp-work", "/v0/tasks"} {
		if code, body := h.do("GET", path, "agent-other", nil); code != 200 || !strings.Contains(fmt.Sprint(body), "mcp-work") || strings.Contains(fmt.Sprint(body), "found") {
			t.Fatalf("another agent reads %s: %d %v", path, code, body)
		}
	}
	actions, err := mem.Actions(ctx, store.ActionFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := json.Marshal(actions[0]); !strings.Contains(string(rec), `"approveProposal"`) || !strings.Contains(string(rec), "mcp-server/docs") ||
		!strings.Contains(string(rec), "tool/wipe") || !strings.Contains(string(rec), "cannot undo") {
		t.Fatalf("action record: %s", rec)
	}
	if code, _ := approve(step); code != 409 || len(calls) != 0 {
		t.Fatalf("approved twice: %d, the server saw %v", code, calls)
	}
	// A call that went out and failed may have run: it does not go twice.
	remoteWait = 100 * time.Millisecond
	step = propose("hang", `{}`)
	if code, body := approve(step); code != 200 || field(body, "proposal") != nil || fmt.Sprint(called) != "[hang {}]" {
		t.Fatalf("approve a call that fails: %d %v, the server got %v", code, body, called)
	}
	if _, result := heard(step); !strings.Contains(result, "may have run") {
		t.Fatalf("the agent heard %s", result)
	}
	remoteWait = 2 * time.Second
	if code, _ := approve(step); code != 409 || len(calls) != 0 {
		t.Fatalf("a failed call approved again: %d, the server saw %v", code, calls)
	}
	// A stop while a call runs out of time holds: the call does not go
	// twice, and its record says what went out.
	remoteWait = 100 * time.Millisecond
	step = propose("hang", `{}`)
	onCall = func() {
		if code, body := h.do("POST", "/v0/tasks/mcp-work/stop", "admin", nil); code != 200 {
			t.Errorf("stop: %d %v", code, body)
		}
	}
	if code, body := approve(step); code != 200 || field(body, "proposal", "sent") == nil || !strings.Contains(fmt.Sprint(field(body, "proposal", "outcome")), "may have run") {
		t.Fatalf("stopped while the call ran: %d %v", code, body)
	}
	onCall, remoteWait = nil, 2*time.Second
	if actions, err := mem.Actions(ctx, store.ActionFilter{Limit: 100}); err != nil {
		t.Fatal(err)
	} else if rec, _ := json.Marshal(actions[1]); !strings.Contains(string(rec), "may have run") || !strings.Contains(string(rec), "cannot undo") ||
		!strings.Contains(string(rec), "stopped meanwhile") {
		// The approval started before the stop, so the stop is newest.
		t.Fatalf("action record of a stopped call: %s", rec)
	}
	if code, body := approve(step); code != 409 || len(calls) != 0 {
		t.Fatalf("a sent call approved again: %d %v, the server saw %v", code, body, calls)
	}
	// A reply ends a sent proposal: what came back reaches the agent once,
	// ahead of the reply, also when the approval could not add it.
	count := func() int {
		items, err := mem.Items(ctx, "u-mcp")
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	goOn := func() {
		t.Helper()
		if code, body := h.do("POST", "/v0/tasks/mcp-work/reply", "admin", map[string]any{"text": "Go on."}); code != 200 || work().Status.Proposal != nil {
			t.Fatalf("reply to a sent call: %d %v", code, body)
		}
	}
	sent, n := *work().Status.Proposal, count()
	if code, body := h.do("POST", "/v0/tasks/mcp-work/reply", "admin", map[string]any{"text": "No.", "proposal": step}); code != 409 || work().Status.Proposal == nil {
		t.Fatalf("reject a sent call: %d %v", code, body)
	}
	goOn()
	if count() != n {
		t.Fatalf("an answer already heard was added again: %d items, %d before", count(), n)
	}
	tk := work()
	sent.Step, sent.Outcome = 99, "it answered: lost"
	tk.Status.Phase, tk.Status.Proposal = cellv1.RunWaitingForInput, &sent
	if err := h.kube.Status().Update(ctx, tk); err != nil {
		t.Fatal(err)
	}
	goOn()
	if _, result := heard(99); count() != n+2 || !strings.Contains(result, "lost") {
		t.Fatalf("the kept outcome: %d items, %d before, %s", count(), n, result)
	}
	// A server changed after the proposal is not the one proposed.
	step = propose("wipe", `{}`)
	// Nor does a second call replace the first.
	phase(cellv1.RunRunning)
	if code, _ := h.do("POST", "/v0/mcp-servers/docs/tools/wipe", "agent", map[string]any{"arguments": map[string]any{"id": 2}}); code != 409 {
		t.Fatalf("a second proposed call: %d", code)
	}
	phase(cellv1.RunWaitingForInput)
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t2"}); code != 200 {
		t.Fatalf("new token: %d", code)
	}
	if code, body := approve(step); code != 409 || len(calls) != 0 || work().Status.Proposal == nil {
		t.Fatalf("approve for a changed server: %d %v, the server saw %v", code, body, calls)
	}
	if code, _ := put(map[string]any{"url": old, "description": "Docs", "agents": []string{"ops"}, "readOnly": []string{"search", "fail", "slow"}, "token": "t1"}); code != 200 {
		t.Fatalf("token back: %d", code)
	}
	h.agentTask, h.server.Transcripts, h.server.Actions = agentWork, &store.Memory{}, nil

	if code, _ := h.do("POST", "/v0/mcp-servers/docs/tools/wipe", "admin", map[string]any{}); code != 200 {
		t.Fatalf("an admin calls an unmarked tool: %d", code)
	}
	// A tool that fails answers, and its action record says so.
	if code, body := h.do("POST", "/v0/mcp-servers/docs/tools/fail", "agent", map[string]any{}); code != 200 || field(body, "isError") != true {
		t.Fatalf("failing tool: %d %v", code, body)
	}
	// The server answered: its dot says it works (E-223).
	if code, body := h.do("GET", "/v0/mcp-servers", "admin", nil); code != 200 || field(field(nth(body, 0), "lastCall"), "ok") != true {
		t.Fatalf("last call after a tool error: %d %v", code, body)
	}

	// A call that runs out of time still ends its session.
	remoteWait = 100 * time.Millisecond
	calls = nil
	if code, body := h.do("POST", "/v0/mcp-servers/docs/tools/slow", "agent", map[string]any{}); code < 500 || calls[len(calls)-1].method != "DELETE" || strings.Contains(fmt.Sprint(body), "key-123") {
		t.Fatalf("slow tool: %d %v, the server saw %v", code, body, calls)
	}
	if code, body := h.do("GET", "/v0/mcp-servers", "admin", nil); code != 200 || field(field(nth(body, 0), "lastCall"), "ok") != false || field(field(nth(body, 0), "lastCall"), "error") == nil {
		t.Fatalf("last call after a timeout: %d %v", code, body)
	}
	remoteWait = 2 * time.Second

	// The new server gets the call once, without a session, and its
	// arguments as written; a new URL drops the token.
	if code, body := put(map[string]any{"url": mcp.URL + "/new", "agents": []string{"*"}, "readOnly": []string{"search", "repo"}}); code != 200 || field(body, "credential") != false {
		t.Fatalf("new URL: %d %v", code, body)
	}
	calls = nil
	if code, body := h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", json.RawMessage(`{"arguments":{"id":12345678901234567890}}`)); code != 200 || fmt.Sprint(calls) != "[{/new  server/discover } {/new  tools/list } {/new  tools/call }]" {
		t.Fatalf("new server: %d %v, it saw %v", code, body, calls)
	}
	// Arguments the tool marks go in Mcp-Param headers too, Base64 when not plain ASCII.
	if code, body := h.do("POST", "/v0/mcp-servers/docs/tools/repo", "agent", map[string]any{"arguments": map[string]any{"owner": "Zoë", "ref": map[string]any{"n": 7}}}); code != 200 {
		t.Fatalf("repo: %d %v", code, body)
	}

	// A server of the new version that refuses ours gets no session.
	// Its refusal echoes the endpoint, so its text does not reach the agent.
	if code, _ := put(map[string]any{"url": mcp.URL + "/key-123/future", "agents": []string{"*"}, "readOnly": []string{"search"}}); code != 200 {
		t.Fatalf("future: %d", code)
	}
	calls = nil
	if code, body := h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{}); code != 502 || fmt.Sprint(calls) != "[{/future  server/discover }]" || strings.Contains(fmt.Sprint(body), "key-123") {
		t.Fatalf("future server: %d %v, it saw %v", code, body, calls)
	}

	// Servers that name only older versions, in a discovery or in a
	// refusal, get a session; an endpoint may carry a query.
	for _, path := range []string{"/sdk?read_only=true", "/strict"} {
		if code, _ := put(map[string]any{"url": mcp.URL + path, "agents": []string{"*"}, "readOnly": []string{"search"}}); code != 200 {
			t.Fatalf("%s: %d", path, code)
		}
		calls = nil
		code, _ := h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{})
		want := fmt.Sprintf("[{%[1]s  server/discover } {%[1]s  initialize } {%[1]s  notifications/initialized s-1} {%[1]s  tools/call s-1} {%[1]s  DELETE s-1}]", strings.Split(path, "?")[0])
		if code != 200 || fmt.Sprint(calls) != want {
			t.Fatalf("%s: %d, it saw %v", path, code, calls)
		}
	}

	// A redirect is not followed, and an answer without MCP is refused.
	if code, _ := put(map[string]any{"url": mcp.URL + "/moved", "agents": []string{"*"}, "readOnly": []string{"search"}}); code != 200 {
		t.Fatalf("moved: %d", code)
	}
	if code, _ := h.do("POST", "/v0/mcp-servers/docs/tools/search", "agent", map[string]any{}); code != 502 {
		t.Fatalf("redirect: %d, want 502", code)
	}

	if code, _ := h.do("DELETE", "/v0/mcp-servers/docs", "admin", nil); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	if code, _ := h.do("GET", "/v0/mcp-servers/docs/tools", "admin", nil); code != 404 {
		t.Fatalf("removed: %d, want 404", code)
	}
}
