package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// At 80 percent of a budget the admins get one mail per budget and month,
// and the view tells the budget is nearly used.
func TestBudgetSoft(t *testing.T) {
	task := pendingTask("notes-diagnose-1")
	task.UID = types.UID("u-1")
	task.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	mailSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings},
		Data: cell.Mail{Host: "smtp.example.org", Port: 587, From: "cell@example.org"}.Data()}
	h := newHarness(t, task, status, budget, mailSecret)
	h.agentTask = ""
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Usage = mem, mem
	h.server.Identity.(*fakeIdentity).users = map[string]keycloak.User{
		"ann": {Username: "ann", Email: "ann@example.org", Groups: []string{cell.AdminGroup}, Active: true},
		"bob": {Username: "bob", Email: "bob@example.org", Active: true},
		"dan": {Username: "dan", Email: "dan@example.org", Groups: []string{cell.AdminGroup}, Active: true}, // refused at first
		"cat": {Username: "cat", Email: "cat@example.org", Groups: []string{cell.AdminGroup}},               // locked
	}
	var sent []string // read only after the warning ended
	danRefused := true
	h.server.Send = func(_ context.Context, _ cell.Mail, to []string, subject, _ string) error {
		if to[0] == "dan@example.org" && danRefused {
			return errors.New("452 try again later")
		}
		sent = append(sent, strings.Join(to, ",")+": "+subject)
		return nil
	}
	msg := map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": "x"}}}
	n := 0
	post := func(in int64) {
		t.Helper()
		if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/items", "agent", map[string]any{"from": n, "items": []any{msg},
			"usage": map[string]any{"inputTokens": in}}); code != 204 {
			t.Fatalf("post: %d %v", code, body)
		}
		n++
	}
	price := map[string]any{"m1": map[string]any{"input": 1, "output": 10}}
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "monthly": 1, "agents": map[string]any{"ops": 0.5}, "prices": price}); code != 200 {
		t.Fatalf("set: %d %v", code, body)
	}

	post(390_000) // 0.39 of ops' 0.5 and of the 1 of all
	if len(sent) != 0 {
		t.Fatalf("below 80 percent: %v", sent)
	}
	post(10_000) // 0.40: 80 percent of ops' budget
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "ann@example.org: ") {
		t.Fatalf("ops at 80 percent mails the active admins only, one refused address keeps no other from it: %v", sent)
	}
	_, body := h.do("GET", "/v0/models/budget", "admin", nil)
	if nth(field(body, "spent", "agentsNearly"), 0) != "ops" || field(body, "spent", "nearly") != false {
		t.Errorf("view: %v", body)
	}
	post(1_000) // dan's address is tried again, ann's is not
	if len(sent) != 1 {
		t.Fatalf("a mail again: %v", sent)
	}
	danRefused = false
	post(99_000) // 0.50: ops reached; dan gets his, ann none again
	if len(sent) != 2 || !strings.HasPrefix(sent[1], "dan@example.org: ") {
		t.Fatalf("one mail per budget and admin: %v", sent)
	}
	post(300_000) // 0.80 of all
	if len(sent) != 4 {
		t.Fatalf("all agents at 80 percent: %v", sent)
	}
	post(10_000)
	if len(sent) != 4 {
		t.Errorf("again: %v", sent)
	}
	if _, body := h.do("GET", "/v0/models/budget", "admin", nil); field(body, "spent", "nearly") != true {
		t.Errorf("all nearly: %v", body)
	}
}
