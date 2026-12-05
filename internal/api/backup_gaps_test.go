package api

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// The apps without a working backup, by the rule of the health warnings:
// apps without data and personal apps never show; viewers get no reason,
// an agent only its own app (E-263).
func TestBackupGaps(t *testing.T) {
	// The harness's clock.
	ago := func(d time.Duration) metav1.Time {
		return metav1.NewTime(time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC).Add(-d))
	}
	app := func(name, schedule string, created time.Duration, data bool, owner string) *cellv1.App {
		a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: ago(created)}}
		a.Spec.Backup.Schedule, a.Spec.Needs.Bucket, a.Spec.Owner = schedule, data, owner
		return a
	}
	backup := func(name, app string, phase cellv1.RunPhase, ended time.Duration, message string) *cellv1.Backup {
		b := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: ago(ended + time.Minute)}, Spec: cellv1.BackupSpec{App: app}}
		done := ago(ended)
		b.Status.Phase, b.Status.CompletedAt, b.Status.Message = phase, &done, message
		return b
	}
	h := newHarness(t, []client.Object{
		app("notes", "", 48*time.Hour, true, ""), backup("notes-1", "notes", cellv1.RunCompleted, 26*time.Hour, ""),
		backup("notes-2", "notes", cellv1.RunFailed, 2*time.Hour, "restic: no answer"),
		app("wiki", "daily", 48*time.Hour, true, ""), backup("wiki-1", "wiki", cellv1.RunCompleted, 3*time.Hour, ""),
		app("chat", "weekly", 2*time.Hour, true, ""),
		app("plain", "daily", 48*time.Hour, false, ""),
		app("mine", "daily", 48*time.Hour, true, "lea"),
	}...)
	code, body := h.do("GET", "/v0/backup-gaps", "admin", nil)
	list, _ := body.([]any)
	if code != 200 || len(list) != 2 {
		t.Fatalf("admin: %d %v", code, body)
	}
	chat, notes := list[0], list[1]
	if field(chat, "app") != "chat" || field(chat, "state") != "none" || field(chat, "schedule") != "weekly" || field(chat, "lastCopy") != nil {
		t.Errorf("chat: %v", chat)
	}
	if field(notes, "app") != "notes" || field(notes, "state") != "failed" || field(notes, "schedule") != "daily" ||
		field(notes, "message") != "restic: no answer" || field(notes, "lastCopy") == nil || field(notes, "failedAt") == nil || field(notes, "running") != false {
		t.Errorf("notes: %v", notes)
	}
	if _, body := h.do("GET", "/v0/backup-gaps", "viewer", nil); field(body.([]any)[1], "message") != nil {
		t.Errorf("viewer sees why: %v", body)
	}
	// The harness's agent works on notes.
	if code, body := h.do("GET", "/v0/backup-gaps", "agent", nil); code != 200 || len(body.([]any)) != 1 || field(body.([]any)[0], "app") != "notes" {
		t.Errorf("agent: %d %v", code, body)
	}
}

// An agent starts a backup of the app its task is about, no other (E-265).
func TestAgentStartsBackup(t *testing.T) {
	h := newHarness(t, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}})
	if code, body := h.do("POST", "/v0/apps/notes/backups", "agent", nil); code != 201 {
		t.Errorf("own app: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/apps/wiki/backups", "agent", nil); code != 403 {
		t.Errorf("another app: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/apps/notes/backups", "viewer", nil); code != 403 {
		t.Errorf("viewer: %d", code)
	}
}
