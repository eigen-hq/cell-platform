//go:build e2e

package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/cell"
)

// An MCP client sees the tools of two installed apps through the one
// endpoint of the cell's gateway. An account without access to an app sees
// none of its tools and cannot call them. The apps are two Memos from the
// catalog, one for everyone, one for a group.
func TestMCPGateway(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	member := admin.account(t, "e2e-mcp-member", "e2e-Mcp-member-1", "e2e-mcp-team")
	outsider := admin.account(t, "e2e-mcp-outsider", "e2e-Mcp-outsider-1")
	admin.installedAs(t, "notes", map[string]any{"catalog": "memos", "name": "notes", "subdomain": "notes"}, 10*time.Minute)
	admin.installedAs(t, "journal", map[string]any{"catalog": "memos", "name": "journal", "subdomain": "journal",
		"groups": []string{"e2e-mcp-team"}}, 10*time.Minute)

	memberToken, outsiderToken := member.login(t, "cell-mcp"), outsider.login(t, "cell-mcp")
	// Tokens for the gateway are short-lived (E-74).
	if d := lifetime(t, memberToken); d <= 0 || d > 5*time.Minute {
		t.Errorf("a token for the gateway lasts %s, want at most 5m", d)
	}
	const list, call = "notes_memo_list_memos", "journal_memo_list_memos"
	// The operator writes the gateway's configuration; the kubelet takes
	// about a minute to hand it to the gateway.
	waitFor(t, 3*time.Minute, func() error {
		code, msg := tc.mcp(t, memberToken, "tools/list", nil)
		if names := toolNames(msg); code != http.StatusOK || !slices.Contains(names, list) || !slices.Contains(names, call) {
			return fmt.Errorf("member sees HTTP %d %v", code, names)
		}
		return nil
	})
	// The wait may have used up most of the tokens' lifetime.
	memberToken, outsiderToken = member.login(t, "cell-mcp"), outsider.login(t, "cell-mcp")
	_, msg := tc.mcp(t, memberToken, "tools/list", nil)
	t.Logf("through https://%s/mcp a member of e2e-mcp-team sees %d tools of notes and journal, e.g. %s", tc.cfg.Host("mcp"), len(toolNames(msg)), call)
	code, msg := tc.mcp(t, outsiderToken, "tools/list", nil)
	names := toolNames(msg)
	if code != http.StatusOK || !slices.Contains(names, list) {
		t.Fatalf("outsider: HTTP %d %v", code, msg)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "notes_") {
			t.Errorf("outsider sees %s", n)
		}
	}
	t.Logf("an account outside the group sees %d tools, all of notes", len(names))

	// A call to an app the account may not use does not reach the app.
	code, msg = tc.mcp(t, outsiderToken, "tools/call", map[string]any{"name": call, "arguments": map[string]any{}})
	if msg["error"] == nil || msg["result"] != nil {
		t.Errorf("outsider calls %s: HTTP %d %v", call, code, msg)
	}
	// The member's call reaches Memos. Memos wants a token of its own,
	// which the gateway does not have (O-18), and says so as the tool's
	// answer; the user's token for the gateway does not reach the app.
	code, msg = tc.mcp(t, memberToken, "tools/call", map[string]any{"name": call, "arguments": map[string]any{}})
	text, _ := json.Marshal(field(msg, "result", "content"))
	if code != http.StatusOK || field(msg, "result", "isError") != true || !strings.Contains(string(text), "authentication required") {
		t.Errorf("member calls %s: HTTP %d %v", call, code, msg)
	}

	// Only tokens for the gateway count: none, or one for the API, is
	// refused, and a token for the gateway does not work at the API.
	for _, token := range []string{"", member.bearer(t)} {
		if code, _ := tc.mcp(t, token, "tools/list", nil); code != http.StatusUnauthorized {
			t.Errorf("tools/list with token %.10q: HTTP %d, want 401", token, code)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "https://"+tc.cfg.Host("api")+"/v0/apps", nil)
	req.Header.Set("Authorization", "Bearer "+memberToken)
	resp, err := tc.akHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, resp); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API with a gateway token: HTTP %d %.200s", resp.StatusCode, body)
	}

	// An agent reaches app tools only through the API, in a task and for
	// the person who opened it (E-143); its own token gets none of them at
	// the gateway.
	worker := tc.agentAccount(t, "e2e-tools", cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"notes"},
		Tools: []string{"listAppTools", "callAppTool"}, Paused: true})
	agentToken := worker.login(t, "cell-mcp")
	if code, msg := tc.mcp(t, agentToken, "tools/list", nil); code != http.StatusOK || msg["result"] == nil || len(toolNames(msg)) != 0 {
		t.Errorf("an agent's own token lists at the gateway: HTTP %d %v", code, msg)
	}
	if code, msg := tc.mcp(t, agentToken, "tools/call", map[string]any{"name": list, "arguments": map[string]any{}}); msg["error"] == nil || msg["result"] != nil {
		t.Errorf("an agent's own token calls %s: HTTP %d %v", list, code, msg)
	}
	// The gateway's listener for the API trusts the username header, so
	// only the API reaches it; a pod beside it reaches the public one.
	agentsURL := fmt.Sprintf("http://cell-mcp.cell-system.svc.cluster.local:%d/apps/notes/mcp", cell.AppToolsPort)
	if got := probe(t, "cell-system", "e2e-probe-mcp", "http://cell-mcp.cell-system.svc.cluster.local/mcp"); got != "reached" {
		t.Errorf("the public listener from a pod in cell-system: %s", got)
	}
	if got := probe(t, "cell-system", "e2e-probe-mcp", agentsURL); got != "blocked" {
		t.Errorf("%s from a pod other than the API: %s", agentsURL, got)
	}
	worker = worker.working(t, admin, "notes")
	var tool string
	for _, v := range field(worker.do(t, http.MethodGet, "/v0/apps/notes/tools", nil, http.StatusOK), "tools").([]any) {
		if n, _ := field(v, "name").(string); strings.HasSuffix(n, "memo_list_memos") {
			tool = n
		}
	}
	if tool == "" {
		t.Fatal("the API lists no memo_list_memos of notes")
	}
	out := worker.do(t, http.MethodPost, "/v0/apps/notes/tools/"+tool, map[string]any{"arguments": map[string]any{}}, http.StatusOK)
	if text, _ := json.Marshal(field(out, "content")); field(out, "isError") != true || !strings.Contains(string(text), "authentication required") {
		t.Errorf("agent calls %s of notes: %v", tool, out)
	}
	if code, out := worker.call(t, http.MethodGet, "/v0/apps/journal/tools", nil); code != http.StatusForbidden {
		t.Errorf("agent lists the tools of another app than its task's: HTTP %d %v", code, out)
	}
	t.Logf("in task %s the agent calls %s of notes through the API; its own token gets no tools at the gateway", worker.task, tool)
}

// mcp sends one JSON-RPC request to the cell's MCP gateway and returns the
// HTTP status and the message (from JSON or the first server-sent event);
// the message is nil if the answer is none.
func (tc *testCell) mcp(t *testing.T, token, method string, params any) (int, map[string]any) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, "https://"+tc.cfg.Host("mcp")+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := tc.akHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data := readBody(t, resp)
	for _, line := range strings.Split(data, "\n") {
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			data = rest
			break
		}
	}
	var msg map[string]any
	if json.Unmarshal([]byte(data), &msg) != nil {
		msg = nil
	}
	return resp.StatusCode, msg
}

// lifetime is how long a JWT is valid from its issue (exp - iat).
func lifetime(t *testing.T, token string) time.Duration {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %.20q", token)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Exp, Iat int64 }
	if err == nil {
		err = json.Unmarshal(payload, &claims)
	}
	if err != nil {
		t.Fatalf("claims of the token: %v", err)
	}
	return time.Duration(claims.Exp-claims.Iat) * time.Second
}

func toolNames(msg map[string]any) []string {
	var names []string
	tools, _ := field(msg, "result", "tools").([]any)
	for _, tool := range tools {
		if n, ok := field(tool, "name").(string); ok {
			names = append(names, n)
		}
	}
	return names
}

// probe runs a pod in a namespace that fetches a URL and tells whether
// the network let it through: only a refused or silent connection means
// "blocked", any HTTP answer means "reached". It runs detached and is read
// from its log; a new pod may be refused for a second or two until the
// network policy knows its address, so it tries five times.
func probe(t *testing.T, ns, pod, url string) string {
	t.Helper()
	kc := func(args ...string) ([]byte, error) {
		return exec.Command(filepath.Join(repoRoot(), "bin", "kubectl"), append([]string{"-n", ns}, args...)...).CombinedOutput()
	}
	_, _ = kc("delete", "pod", pod, "--ignore-not-found", "--wait")
	defer func() { _, _ = kc("delete", "pod", pod, "--ignore-not-found", "--wait=false") }()
	if out, err := kc("run", pod, "--restart=Never", "--image=busybox:1.37", "--",
		"sh", "-c", "for i in 1 2 3 4 5; do wget -q -T 5 -O /dev/null "+url+" 2>&1 && { echo PROBE:answered; break; }; sleep 2; done; echo PROBE:done"); err != nil {
		t.Fatalf("probe in %s did not start: %v %s", ns, err, out)
	}
	out, err := kc("wait", "pod/"+pod, "--for=jsonpath={.status.phase}=Succeeded", "--timeout=3m")
	if err == nil {
		out, err = kc("logs", pod)
	}
	text := string(out)
	switch {
	case err != nil || !strings.Contains(text, "PROBE:done"):
		t.Fatalf("probe in %s did not run: %v %s", ns, err, text)
	case strings.Contains(text, "PROBE:answered") || strings.Contains(text, "server returned error"):
		return "reached"
	case strings.Contains(text, "Connection refused") || strings.Contains(text, "timed out"):
		return "blocked"
	}
	t.Fatalf("probe of %s in %s: unclear answer %s", url, ns, text)
	return ""
}
