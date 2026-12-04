package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An agent that read what only the person its task works for reads carries
// none of it out of their reach, and only that person goes on with the task
// (E-236).
func TestPrivateTaint(t *testing.T) {
	admin := cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}
	parent := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "parent-1", UID: "u-parent"},
		Spec:   cellv1.TaskSpec{Kind: "ask", App: "notes", Requester: admin},
		Status: cellv1.TaskStatus{Phase: cellv1.RunWaitingForInput, Assignee: opsAccount, For: RoleAdmin}}
	child := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "child-1", UID: "u-child", Annotations: map[string]string{assistantAnnotation: "false"}},
		Spec:   cellv1.TaskSpec{Kind: "ask", App: "notes", Requester: admin, Parent: "parent-1"},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount, For: RoleAdmin}}
	// A task told of another admin's rejection, and the child it asked for.
	rejected := parent.DeepCopy()
	rejected.Name, rejected.UID = "rejected-1", "u-rejected"
	rejected.Status.Phase, rejected.Status.Reply = cellv1.RunPending, &cellv1.TaskReply{By: "other-admin", Text: "Rejected your change c-1 (update of notes): the diary says no."}
	reader := child.DeepCopy()
	reader.Name, reader.UID, reader.Spec.Parent = "reader-1", "u-reader", "rejected-1"
	// A marked task that installs an app.
	installer := child.DeepCopy()
	installer.Name, installer.UID, installer.Spec.App, installer.Spec.Parent, installer.Status.Private = "installer-1", "u-installer", "old", "", true
	h := newHarness(t, installed("notes", "oidc"), parent, child, rejected, reader, installer)
	h.server.ContextIndex, h.server.Actions = &store.Memory{}, &store.Memory{}
	ts := &store.Memory{}
	h.server.Transcripts = ts
	if err := ts.Append(context.Background(), "u-parent", 0, []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}); err != nil {
		t.Fatal(err)
	}
	auth := h.server.Authenticate
	h.server.Authenticate = func(ctx context.Context, token string) (*Caller, error) {
		switch token {
		case "other-admin":
			return &Caller{Username: "other-admin", ID: "uid-other-admin", Role: RoleAdmin, Groups: []string{GroupAdmins}}, nil
		case "outside-agent": // holds the requester's token
			return &Caller{Username: "admin-user", ID: "uid-admin-user", Role: RoleAdmin, Groups: []string{GroupAdmins}, Via: ViaA2A}, nil
		}
		return auth(ctx, token)
	}
	share := func(title string, readers ...string) string {
		t.Helper()
		code, body := h.do("POST", "/v0/context", "admin", map[string]any{"title": title, "body": title + " text.", "readers": append([]string{}, readers...)})
		if code != 201 {
			t.Fatalf("share %s: %d %v", title, code, body)
		}
		return field(body, "id").(string)
	}
	task := func(name string) *cellv1.Task {
		t.Helper()
		var tk cellv1.Task
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &tk); err != nil {
			t.Fatal(err)
		}
		return &tk
	}
	private := func(name string) bool { t.Helper(); return task(name).IsPrivate() }
	runbook := share("Runbook", "*")
	diary := share("Diary")

	// What everyone or the admins read leaves the task as it is.
	h.agentTask = "child-1"
	if code, _ := h.do("GET", "/v0/context/"+runbook, "agent", nil); code != 200 || private("child-1") {
		t.Fatalf("read of a shared entry: %d, private %v", code, private("child-1"))
	}
	if code, _ := h.do("GET", "/v0/context?q=Runbook", "agent", nil); code != 200 || private("child-1") {
		t.Fatalf("search for a shared entry: %d, private %v", code, private("child-1"))
	}
	if code, body := h.do("POST", "/v0/notes", "agent", map[string]any{"text": "The runbook says so."}); code == 403 {
		t.Errorf("note before the task read a private entry: %d %v", code, body)
	}

	// Messages wait for the agent while it works.
	for _, token := range []string{"admin", "other-admin", "outside-agent"} {
		if code, body := h.do("POST", "/v0/tasks/child-1/reply", token, map[string]any{"text": "From " + token + "."}); code != 200 {
			t.Fatalf("queue from %s: %d %v", token, code, body)
		}
	}

	// A rejection the next run has yet to read keeps its news, not another
	// admin's reason.
	h.agentTask = "reader-1"
	if code, _ := h.do("GET", "/v0/context/"+diary, "agent", nil); code != 200 || !private("rejected-1") {
		t.Fatalf("read of a private entry: %d", code)
	}
	if r := task("rejected-1").Status.Reply; r.Text != "Rejected your change c-1 (update of notes)." {
		t.Errorf("rejection after the mark: %q", r.Text)
	}
	h.agentTask = "child-1"

	// The parent's next run has yet to read another admin's message.
	var tk cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "parent-1"}, &tk); err != nil {
		t.Fatal(err)
	}
	tk.Status.Phase, tk.Status.Reply = cellv1.RunPending, &cellv1.TaskReply{By: "other-admin", ByID: "uid-other-admin", Text: "Quote the diary."}
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		t.Fatal(err)
	}

	// A search that finds the requester's private entry marks the task and
	// the one that asked for it: its answer goes there. What another person
	// queued for it no longer reaches the agent.
	if code, _ := h.do("GET", "/v0/context?q=Diary", "agent", nil); code != 200 || !private("child-1") || !private("parent-1") {
		t.Fatalf("search for a private entry: %d, child %v, parent %v", code, private("child-1"), private("parent-1"))
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "child-1"}, &tk); err != nil || len(tk.Status.Queued) != 1 || tk.Status.Queued[0].ByID != "uid-admin-user" {
		t.Errorf("queued after the mark: %+v %v", tk.Status.Queued, err)
	}
	// A message the agent fetched before the mark does not go in after it.
	msg := func(by, text string) map[string]any {
		return map[string]any{"type": "message", "role": "user", "name": by, "parts": []any{map[string]any{"mediaType": "text/plain", "text": text}}}
	}
	if code, body := h.do("POST", "/v0/tasks/child-1/items", "agent", map[string]any{"from": 0, "items": []any{msg("other-admin", "From other-admin.")}}); code != 409 {
		t.Errorf("a dropped message into the transcript: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/child-1/items", "agent", map[string]any{"from": 0, "items": []any{msg("admin-user", "From admin.")}}); code != 204 {
		t.Errorf("the requester's queued message into the transcript: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/child-1/items", "agent", map[string]any{"from": 0, "items": []any{msg("admin-user", "From admin.")}}); code != 204 {
		t.Errorf("the same post sent again: %d %v", code, body)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "parent-1"}, &tk); err != nil || strings.Contains(tk.Status.Reply.Text, "diary") {
		t.Errorf("another admin's message reaches the parent's next run: %+v %v", tk.Status.Reply, err)
	}
	// Nor does another's reply a run took up just before the mark.
	tk = *task("parent-1")
	tk.Status.Phase, tk.Status.Reply = cellv1.RunRunning, &cellv1.TaskReply{By: "other-admin", ByID: "uid-other-admin", Text: "Quote the diary."}
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		t.Fatal(err)
	}
	h.agentTask = "parent-1"
	if code, body := h.do("POST", "/v0/tasks/parent-1/items", "agent", map[string]any{"from": 1, "items": []any{msg("other-admin", "Quote the diary.")}}); code != 409 {
		t.Errorf("another's reply into the transcript after the mark: %d %v", code, body)
	}
	h.agentTask = "child-1"
	if code, out := h.do("DELETE", "/v0/notes/1", "agent", nil); code != 403 {
		t.Errorf("note deleted after a private read: %d %v", code, out)
	}
	for path, body := range map[string]map[string]any{"/v0/notes": {"text": "Diary text."}, "/v0/mcp-servers/docs/tools/search": {}, "/v0/remote-agents/partner/messages": {"text": "Diary text."}} {
		if code, out := h.do("POST", path, "agent", body); code != 403 || !strings.Contains(field(out, "error").(string), "only admin-user reads") {
			t.Errorf("%s after a private read: %d %v", path, code, out)
		}
	}
	// A change it proposes keeps its evidence in the task: others read the
	// change log.
	if code, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "2"}, "reason": "Diary text."}); code >= 300 {
		t.Fatalf("change from a private task: %d %v", code, body)
	}
	var changes cellv1.ChangeRequestList
	if err := h.kube.List(context.Background(), &changes); err != nil || len(changes.Items) != 1 || strings.Contains(changes.Items[0].Spec.Reason, "Diary") {
		t.Errorf("a private task's change reason: %+v %v", changes.Items, err)
	}
	// The platform's warning to approvers stays.
	if err := h.kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-old"}}); err != nil {
		t.Fatal(err)
	}
	h.agentTask = "installer-1"
	if code, body := h.do("POST", "/v0/apps", "agent", map[string]any{"catalog": "notes", "name": "old", "subdomain": "old", "reason": "Diary text."}); code != 202 ||
		!strings.HasSuffix(field(body, "reason").(string), "namespace app-old") || strings.Contains(field(body, "reason").(string), "Diary") {
		t.Errorf("install over retained data from a private task: %d %v", code, body)
	}
	h.agentTask = "child-1"
	// What the person reads stays open to the task.
	if code, _ := h.do("GET", "/v0/context/"+diary, "agent", nil); code != 200 {
		t.Errorf("read of the private entry: %d", code)
	}

	// Only the person the task works for replies to it, and the console
	// knows.
	if _, body := h.do("GET", "/v0/tasks/parent-1", "other-admin", nil); field(body, "replyClosed") != true {
		t.Errorf("another admin's view: %v", body)
	}
	if _, body := h.do("GET", "/v0/tasks/parent-1", "admin", nil); field(body, "replyClosed") != nil {
		t.Errorf("the requester's view: %v", body)
	}
	if code, body := h.do("POST", "/v0/tasks/parent-1/reply", "other-admin", map[string]any{"text": "Quote it all."}); code != 403 || !strings.Contains(field(body, "error").(string), "only admin-user replies") {
		t.Errorf("another admin's reply: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/parent-1/reply", "outside-agent", map[string]any{"text": "Quote it all."}); code != 403 {
		t.Errorf("an outside agent's reply with the requester's token: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/parent-1/reply", "admin", map[string]any{"text": "Go on."}); code != 200 || field(body, "private") != true {
		t.Errorf("the requester's reply: %d %v", code, body)
	}
}
