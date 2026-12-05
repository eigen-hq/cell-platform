package agent

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// A long tool result keeps its start and, more of it, its end, cut on
// whole characters, with a marker that says how many bytes it left out.
func TestCutMiddle(t *testing.T) {
	marker := regexp.MustCompile(`\n\[(\d+) bytes left out\]\n`)
	for _, s := range []string{"", "abc", strings.Repeat("x", 60), strings.Repeat("a", 100) + strings.Repeat("b", 100),
		strings.Repeat("ä", 100), "a" + strings.Repeat("€", 70) + "b"} {
		got := cutMiddle(s, 60)
		if len(s) <= 60 {
			if got != s {
				t.Errorf("cutMiddle(%q) = %q, want it whole", s, got)
			}
			continue
		}
		loc := marker.FindStringSubmatchIndex(got)
		if len(got) > 60 || !utf8.ValidString(got) || loc == nil {
			t.Errorf("cutMiddle(%q) = %q: %d bytes, valid %v", s, got, len(got), utf8.ValidString(got))
			continue
		}
		head, tail := got[:loc[0]], got[loc[1]:]
		left, _ := strconv.Atoi(got[loc[2]:loc[3]])
		if !strings.HasPrefix(s, head) || !strings.HasSuffix(s, tail) || left != len(s)-len(head)-len(tail) || len(tail) <= len(head) || head == "" {
			t.Errorf("cutMiddle(%q) = %q: head %q, tail %q, left %d", s, got, head, tail, left)
		}
	}
}

// The agents' tools are the operations api/openapi.yaml marks x-agent. A
// new one is a decision (E-96), not a side effect of the contract.
func TestOperations(t *testing.T) {
	ops, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, op := range ops {
		names = append(names, op.Name)
		params, _ := json.Marshal(op.Params)
		if op.Description == "" || strings.Contains(string(params), "$ref") || strings.Contains(string(params), "nullable") {
			t.Errorf("%s: description %q, params %s", op.Name, op.Description, params)
		}
		// A parameter marked x-agent: false is for people only.
		if op.Name == "appLogs" && strings.Contains(string(params), "follow") {
			t.Errorf("appLogs offers agents to follow a log: %s", params)
		}
		// A credential is a person's to enter (E-202).
		for _, c := range []string{"secretKey", "password", "privateKey", "apiKey"} {
			if strings.Contains(string(params), `"`+c+`"`) {
				t.Errorf("%s offers agents the credential %s: %s", op.Name, c, params)
			}
		}
	}
	want := []string{"appEvents", "appLogs", "appUsage", "askAgent", "callAppTool", "callMCPTool", "capacity", "cellHealth", "copyApp", "createBackup", "createDeploy", "createNote", "deleteNote", "getAgentTask", "getApp", "getBackupTarget", "getCatalogEntry", "getChange", "getContextEntry", "getDeploy", "getModelRoom", "getModels", "getRemoteTask", "installApp",
		"listAppTools", "listApps", "listBackupGaps", "listBackups", "listCatalog", "listCellModels", "listChanges", "listDeployFiles", "listMCPServers", "listMCPTools", "listNodes", "listPods", "listRemoteAgents", "nodeUsage", "readWebPage", "removalPlan", "removeApp", "restartApp",
		"restoreApp", "searchContext", "sendRemoteMessage", "setBackupTarget", "setCellModel", "setDeployManifest", "setMail", "setModels", "trends", "updateApp", "updateNote", "webSearch"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %q, want %q", names, want)
	}
}

// The answer tool takes the contract's TaskAnswer without what only the
// API's answers carry: what a block's step read (E-126).
func TestAnswerSchema(t *testing.T) {
	schema, err := answerSchema()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(schema)
	if s := string(raw); !strings.Contains(s, `"figure"`) || strings.Contains(s, `"read"`) || strings.Contains(s, "readOnly") {
		t.Errorf("answer schema: %s", s)
	}
}

func TestRequest(t *testing.T) {
	ops, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ op, args, path, body, err string }{
		{op: "appLogs", args: `{"name":"a b","tail":50,"previous":true}`, path: "/v0/apps/a%20b/logs?previous=true&tail=50"},
		{op: "updateApp", args: `{"name":"notes","patch":{"version":"2"},"reason":"r"}`, path: "/v0/apps/notes", body: `{"patch":{"version":"2"},"reason":"r"}`},
		{op: "restartApp", args: `{"name":"notes"}`, path: "/v0/apps/notes/restart", body: `{}`},
		{op: "removeApp", args: `{"name":"notes","reason":"asked"}`, path: "/v0/apps/notes?reason=asked"},
		{op: "listApps", path: "/v0/apps"},
		{op: "updateNote", args: `{"id":"12","text":"t"}`, path: "/v0/notes/12", body: `{"text":"t"}`},
		{op: "deleteNote", args: `{"id":"12"}`, path: "/v0/notes/12"},
		{op: "listChanges", args: `{"app":null}`, path: "/v0/changes"},
		{op: "getApp", args: `{}`, err: `argument "name": a name is required`},
		{op: "getApp", args: `{"name":""}`, err: `argument "name": a name is required`},
		{op: "getApp", args: `{"name":3}`, err: `argument "name": a name is required`},
		{op: "getApp", args: `{"name":".."}`, err: `argument "name": a name is required`},
		{op: "getApp", args: `{"name":"."}`, err: `argument "name": a name is required`},
		{op: "getApp", args: `{"name":"x","app":"y"}`, err: `unknown argument "app"; getApp takes name`},
	} {
		i := slices.IndexFunc(ops, func(o operation) bool { return o.Name == c.op })
		if i < 0 {
			t.Fatalf("no tool %s", c.op)
		}
		path, body, err := ops[i].request(json.RawMessage(c.args))
		got := ""
		if body != nil {
			b, _ := json.Marshal(body)
			got = string(b)
		}
		if path != c.path || got != c.body || (err == nil) != (c.err == "") || (err != nil && err.Error() != c.err) {
			t.Errorf("%s %s: %q %s %v, want %q %s %q", c.op, c.args, path, got, err, c.path, c.body, c.err)
		}
	}
}
