package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// upload sends a file as the console does and checks the exchange against
// the OpenAPI document.
func (h *harness) upload(token, name string, data []byte) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+"/v0/attachments?name="+url.QueryEscape(name), bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	h.validate(req, data, resp, body)
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		h.t.Fatalf("invalid JSON %q", body)
	}
	return resp.StatusCode, out
}

// fetch reads a task's file as token, with its type.
func (h *harness) fetch(token, task, id string) (int, string, string) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+"/v0/tasks/"+task+"/attachments/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	h.validate(req, nil, resp, body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(body)
}

var png = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 100)...)

// Files reach a task's agent only through the task they were sent with,
// from the person who uploaded them, within their bounds (E-209).
func TestAttachments(t *testing.T) {
	// The fake cluster gives created tasks no UID.
	h := newHarnessWith(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		obj.SetUID(types.UID(rand.Text()))
		return c.Create(ctx, obj, opts...)
	}})
	h.agentTask = ""
	if code, _ := h.upload("admin", "a.png", png); code != 503 {
		t.Errorf("without a database: %d", code)
	}
	mem := &store.Memory{}
	h.server.Attachments, h.server.Transcripts = mem, mem

	for _, tc := range []struct {
		token, name string
		data        []byte
		code        int
		kind        string
	}{
		{"viewer", "a.png", png, 403, ""},
		{"agent", "a.png", png, 403, ""},
		{"admin", "a.png", nil, 400, ""},
		{"admin", "a.bin", []byte{0, 1, 2, 0xff}, 415, ""},
		{"admin", "big.txt", bytes.Repeat([]byte("x"), maxTextFile+1), 413, ""},
		{"admin", "huge.png", append(png, make([]byte, maxFile)...), 413, ""},
		{"admin", "full.png", append(png, make([]byte, maxFile-len(png))...), 201, "image/png"},
		{"admin", `C:\shots\screen.png`, png, 201, "image/png"},
		{"admin", "notes.md", []byte("# Notes\nÄrger mit dem Port"), 201, "text/plain"},
	} {
		code, body := h.upload(tc.token, tc.name, tc.data)
		if code != tc.code || tc.kind != "" && body["mediaType"] != tc.kind {
			t.Errorf("upload %s as %s: %d %v, want %d %s", tc.name, tc.token, code, body, tc.code, tc.kind)
		}
	}
	_, shot := h.upload("admin", "/home/ann/screen.png", png)
	_, text := h.upload("admin", "log.txt", []byte("port 8080 refused"))
	if shot["name"] != "screen.png" || text["size"] != float64(17) {
		t.Fatalf("uploads: %v %v", shot, text)
	}
	shotID, textID := shot["id"].(string), text["id"].(string)
	// Another person's file, and one a task has.
	if err := mem.PutAttachment(context.Background(), store.Attachment{ID: "theirs", Uploader: "someone", Name: "x.png", MediaType: "image/png"}, png, fileRoom); err != nil {
		t.Fatal(err)
	}

	ask := func(ids ...string) (int, any) {
		return h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "input": "Why does it refuse?", "attachments": ids})
	}
	for _, ids := range [][]string{{"theirs"}, {"nope"}, {shotID, shotID}, {"a", "b", "c", "d", "e"}} {
		if code, body := ask(ids...); code != 400 {
			t.Errorf("ask with %v: %d %v", ids, code, body)
		}
	}
	code, body := ask(shotID, textID)
	if code != 201 || field(nth(field(body, "attachments"), 0), "name") != "screen.png" || field(nth(field(body, "attachments"), 1), "mediaType") != "text/plain" {
		t.Fatalf("ask with files: %d %v", code, body)
	}
	task := field(body, "name").(string)
	if code, body := ask(shotID); code != 400 {
		t.Errorf("a file of another task: %d %v", code, body)
	}

	// People and the task's agent read the task's files, and only those.
	if code, kind, got := h.fetch("admin", task, shotID); code != 200 || kind != "image/png" || got != string(png) {
		t.Errorf("admin reads the image: %d %s", code, kind)
	}
	if code, kind, got := h.fetch("admin", task, textID); code != 200 || kind != "text/plain; charset=utf-8" || got != "port 8080 refused" {
		t.Errorf("admin reads the text: %d %s %q", code, kind, got)
	}
	if code, _, _ := h.fetch("agent", task, shotID); code != 403 {
		t.Errorf("an agent that does not hold the task: %d", code)
	}
	if code, _, _ := h.fetch("viewer", task, shotID); code != 403 {
		t.Errorf("a viewer: %d", code)
	}
	if code, _, _ := h.fetch("admin", task, "theirs"); code != 404 {
		t.Errorf("a file of no task: %d", code)
	}

	// A task whose files were not bound when it was created binds them on
	// the first read; a file it does not list stays unbound.
	_, late := h.upload("admin", "late.pdf", []byte("%PDF-1.7\n"))
	_, loose := h.upload("admin", "loose.png", png)
	lateID, looseID := late["id"].(string), loose["id"].(string)
	held := pendingTask("held")
	held.Spec.Requester = cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}
	held.Spec.Attachments = []cellv1.TaskAttachment{{ID: lateID, Name: "late.pdf", MediaType: "application/pdf", Size: 9}}
	held.Status = cellv1.TaskStatus{Phase: cellv1.RunSucceeded, Assignee: opsAccount}
	if err := h.kube.Create(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	if err := h.kube.Status().Update(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	key := string(held.UID)
	if code, _, _ := h.fetch("admin", "held", shotID); code != 404 {
		t.Errorf("a file of another task: %d", code)
	}
	if code, kind, _ := h.fetch("agent", "held", lateID); code != 200 || kind != "application/pdf" {
		t.Errorf("its agent reads the unbound file it lists: %d %s", code, kind)
	}
	if rows, _ := mem.Attachments(context.Background(), key, nil); len(rows) != 1 {
		t.Errorf("bound on read: %+v", rows)
	}
	if code, _, _ := h.fetch("agent", "held", looseID); code != 404 {
		t.Errorf("an unbound file the task does not list: %d", code)
	}

	// A reply brings files to the task's agent.
	brief := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}
	if err := mem.Append(context.Background(), key, 0, brief); err != nil {
		t.Fatal(err)
	}
	reply := func(ids ...string) (int, any) {
		return h.do("POST", "/v0/tasks/held/reply", "admin", map[string]any{"text": "Here is the screen.", "attachments": ids})
	}
	if code, body := reply(shotID); code != 400 {
		t.Errorf("reply with a file of another task: %d %v", code, body)
	}
	_, secret := h.upload("admin", "app.env", []byte("port 8080 refused\npassword: hunter2\n"))
	secretID := secret["id"].(string)
	if code, body := reply(looseID, lateID, secretID); code != 200 || field(nth(field(body, "reply", "attachments"), 0), "name") != "loose.png" {
		t.Fatalf("reply with files: %d %v", code, body)
	}
	// The agent reads a text file without its secrets, people as sent.
	if code, _, got := h.fetch("agent", "held", secretID); code != 200 || strings.Contains(got, "hunter2") || !strings.Contains(got, "8080") {
		t.Errorf("the agent reads the text: %d %q", code, got)
	}
	if code, _, got := h.fetch("admin", "held", secretID); code != 200 || !strings.Contains(got, "hunter2") {
		t.Errorf("admin reads the text: %d %q", code, got)
	}
	if code, _, _ := h.fetch("admin", "held", looseID); code != 200 {
		t.Errorf("the reply's file: %d", code)
	}
}

// An agent records the files of a message as file parts of its transcript.
func TestFileParts(t *testing.T) {
	for _, tc := range []struct {
		p  part
		ok bool
	}{
		{part{MediaType: "image/png", Attachment: "x", Name: "a.png"}, true},
		{part{MediaType: "text/plain", Attachment: "x", Name: "a.txt"}, true},
		{part{MediaType: "image/png", Attachment: "x"}, false},
		{part{MediaType: "image/png", Attachment: "x", Name: "a.png", Text: "t"}, false},
		{part{MediaType: "image/bmp", Attachment: "x", Name: "a.bmp"}, false},
		{part{MediaType: "image/png", Text: "t"}, false},
	} {
		it := item{Type: "message", Role: "user", Parts: []part{{MediaType: "text/plain", Text: "Here"}, tc.p}}
		if err := it.check(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v, want ok %v", tc.p, err, tc.ok)
		}
	}
}
