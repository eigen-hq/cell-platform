package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (f *fakeIdentity) CheckAccess(_ context.Context, app, username string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.access[[2]string{username, app}], nil
}

// toolsHarness has app notes with an MCP endpoint behind a fake gateway
// listener that records what reached it and answers as an event stream,
// with a notification before the answer.
func toolsHarness(t *testing.T, access bool) (*harness, *[]*http.Request, *[]map[string]any) {
	t.Helper()
	app := installed("notes", "oidc")
	app.Spec.MCP = &cellv1.MCP{Path: "/mcp"}
	app.Status.MCPEndpoint = "http://notes.app-notes.svc.cluster.local:80/mcp"
	h := newHarness(t, app)
	h.server.Identity.(*fakeIdentity).access = map[[2]string]bool{{"admin-user", "notes"}: access}
	var reqs []*http.Request
	var bodies []map[string]any
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &msg)
		reqs, bodies = append(reqs, r), append(bodies, msg)
		w.Header().Set("Content-Type", "text/event-stream")
		result := `{"tools":[{"name":"whoami","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}],"nextCursor":"p2"}`
		if params, _ := msg["params"].(map[string]any); params["cursor"] == "p2" {
			result = `{"tools":[{"name":"fails","inputSchema":{"type":"object"},"annotations":{"destructiveHint":false}},` +
				`{"name":"wipe","inputSchema":{"type":"object"}}]}`
		}
		if msg["method"] == "tools/call" {
			result = `{"content":[{"type":"text","text":"admin-user"}],"isError":false}`
			if params, _ := msg["params"].(map[string]any); params["name"] == "fails" {
				result = `{"content":[{"type":"text","text":"authentication required"}],"isError":true}`
			}
		}
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n"+
			"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":"+result+"}\n\n")
	}))
	t.Cleanup(gw.Close)
	h.server.AppTools = gw.URL
	return h, &reqs, &bodies
}

func TestAppToolsActForTheRequester(t *testing.T) {
	h, reqs, bodies := toolsHarness(t, true)
	mem := &store.Memory{}
	h.server.Actions = mem
	code, body := h.do("GET", "/v0/apps/notes/tools", "agent", nil)
	if code != 200 || field(body, "tools") == nil || field(body, "nextCursor") != "p2" {
		t.Fatalf("list: %d %v", code, body)
	}
	// The next page: the cursor reaches the app.
	code, body = h.do("GET", "/v0/apps/notes/tools?cursor=p2", "agent", nil)
	if code != 200 || field(nth(field(body, "tools"), 0), "name") != "fails" || field(body, "nextCursor") != nil {
		t.Fatalf("second page: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/apps/notes/tools/whoami", "agent", map[string]any{"arguments": map[string]any{"verbose": true}})
	if code != 200 || field(body, "isError") != false {
		t.Fatalf("call: %d %v", code, body)
	}
	// Two pages, then the call after a look at the tool's marks.
	if len(*reqs) != 4 {
		t.Fatalf("%d requests reached the gateway, want 4", len(*reqs))
	}
	r := (*reqs)[3]
	if r.URL.Path != "/apps/notes/mcp" || r.Header.Get(cell.UserHeader) != "admin-user" || r.Header.Get("Authorization") != "" {
		t.Errorf("gateway got %s user %q auth %q", r.URL.Path, r.Header.Get(cell.UserHeader), r.Header.Get("Authorization"))
	}
	params, _ := (*bodies)[3]["params"].(map[string]any)
	if (*bodies)[3]["method"] != "tools/call" || params["name"] != "whoami" || field(params, "arguments", "verbose") != true {
		t.Errorf("gateway got %v", (*bodies)[3])
	}
	var task cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: agentWork}, &task); err != nil || len(task.Status.Steps) != 3 {
		t.Errorf("task steps: %v %v", task.Status.Steps, err)
	}
	// A tool that reports an error: its answer reaches the agent, the
	// record says it failed.
	code, body = h.do("POST", "/v0/apps/notes/tools/fails", "agent", map[string]any{})
	if code != 200 || field(body, "isError") != true {
		t.Fatalf("failing tool: %d %v", code, body)
	}
	// A tool without marks may destroy data: no agent calls it.
	n := len(*reqs)
	if code, body := h.do("POST", "/v0/apps/notes/tools/wipe", "agent", map[string]any{}); code != 403 {
		t.Errorf("destructive tool: %d %v", code, body)
	}
	for _, b := range (*bodies)[n:] {
		if b["method"] == "tools/call" {
			t.Errorf("destructive tool reached the app: %v", b)
		}
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	slices.SortFunc(all, func(a, b store.Action) int { return strings.Compare(a.Targets[1], b.Targets[1]) })
	if len(all) != 3 || all[1].Action != "callAppTool" || all[1].Detail != "for admin-user" || all[1].Outcome != store.Succeeded ||
		!slices.Equal(all[1].Targets, []string{"app/notes", "tool/whoami"}) || all[0].Outcome != store.Failed || all[2].Outcome != store.Failed {
		t.Errorf("recorded %+v", all)
	}
}

// An app without a login has nothing to check: it is open unless it names
// access groups, which then cannot be enforced.
func TestMayUseWithoutLogin(t *testing.T) {
	s, app := &Server{}, installed("notes", "none")
	if ok, err := s.mayUse(context.Background(), "bob", app); !ok || err != nil {
		t.Errorf("open app: %v %v", ok, err)
	}
	app.Spec.Access.Groups = []string{"team"}
	if ok, err := s.mayUse(context.Background(), "bob", app); ok || err == nil {
		t.Errorf("app with groups: %v %v", ok, err)
	}
}

// After the agent restarts, a call of a tool that only reads runs again; one
// that adds runs once (E-184).
func TestAppToolsReplay(t *testing.T) {
	h, _, _ := toolsHarness(t, true)
	for _, try := range []struct {
		call, tool string
		codes      [2]int
	}{{"4", "whoami", [2]int{200, 200}}, {"5", "fails", [2]int{200, 409}}} {
		h.call = try.call
		for i, want := range try.codes {
			code, body := h.do("POST", "/v0/apps/notes/tools/"+try.tool, "agent", map[string]any{})
			if e, _ := field(body, "error").(string); code != want || want == 409 && !strings.Contains(e, "already ran as step") {
				t.Fatalf("%s, call %d: %d %v, want %d", try.tool, i, code, body, want)
			}
		}
	}
}

func TestAppToolsRefused(t *testing.T) {
	// The requester does not pass the app's login.
	h, reqs, _ := toolsHarness(t, false)
	if code, body := h.do("GET", "/v0/apps/notes/tools", "agent", nil); code != 403 {
		t.Errorf("requester without access: %d %v", code, body)
	}
	// A task no person opened.
	var task cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: agentWork}, &task); err != nil {
		t.Fatal(err)
	}
	task.Spec.Requester = cellv1.Requester{Kind: "Operator", Name: "cell-operator"}
	if err := h.kube.Update(context.Background(), &task); err != nil {
		t.Fatal(err)
	}
	h.server.Identity.(*fakeIdentity).access[[2]string{"cell-operator", "notes"}] = true
	if code, body := h.do("GET", "/v0/apps/notes/tools", "agent", nil); code != 403 {
		t.Errorf("operator task: %d %v", code, body)
	}
	// Another app than the task's.
	if code, body := h.do("GET", "/v0/apps/other/tools", "agent", nil); code != 403 {
		t.Errorf("other app: %d %v", code, body)
	}
	if len(*reqs) != 0 {
		t.Errorf("%d refused calls reached the gateway", len(*reqs))
	}
}
