package api

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A copy is proposed as an install of <name>-copy for a person to approve,
// with the original's spec less what only the original may hold (E-318).
// Only the copy endpoint sets copyOf.
func TestCopyApp(t *testing.T) {
	done := metav1.NewTime(time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC))
	backup := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "notes-new", CreationTimestamp: done},
		Spec: cellv1.BackupSpec{App: "notes"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: &done}}
	notes := installed("notes", "oidc")
	notes.Spec.Needs.Volumes = []cellv1.Volume{{Name: "data", Size: resource.MustParse("1Gi")}}
	notes.Spec.Access.Ports = []cellv1.Port{{Name: "ssh", Port: 22, Protocol: "TCP"}}
	notes.Spec.Access.Hosts = []cellv1.Host{{Name: "call", Subdomain: "call"}}
	notes.Spec.MCP = &cellv1.MCP{Path: "/mcp"}
	notes.Spec.SecondCopy = true
	copied := installed("old-copy", "oidc")
	copied.Spec.CopyOf = &cellv1.CopyOf{App: "old", Backup: "old-1"}
	h := newHarness(t, notes, installed("plain", "none"), copied, backup)

	code, body := h.do("POST", "/v0/apps/notes/copy", "admin", map[string]any{})
	if code != 202 || field(body, "app") != "notes-copy" || field(body, "action") != "install" || field(body, "approval", "required") != true {
		t.Fatalf("copy: %d %v", code, body)
	}
	if v := field(body, "patch", "copyOf"); field(v, "app") != "notes" || field(v, "backup") != "notes-new" {
		t.Errorf("copyOf: %v", v)
	}
	if field(body, "patch", "access", "subdomain") != "notes-copy" || field(body, "patch", "title") != "Notes (copy)" {
		t.Errorf("address and title: %v", field(body, "patch"))
	}
	for _, f := range [][]string{{"access", "ports"}, {"access", "hosts"}, {"mcp"}, {"secondCopy"}} {
		if v := field(body, append([]string{"patch"}, f...)...); v != nil {
			t.Errorf("%v kept: %v", f, v)
		}
	}
	if v := field(body, "patch", "needs", "volumes"); v == nil {
		t.Errorf("volumes dropped: %v", field(body, "patch"))
	}

	for path, want := range map[string]int{
		"/v0/apps/plain/copy":    409, // keeps no data
		"/v0/apps/old-copy/copy": 409, // a copy of a copy
		"/v0/apps/nope/copy":     404,
	} {
		if code, _ := h.do("POST", path, "admin", map[string]any{}); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	// A copy has no backups of its own: none to take, none to bring back.
	if code, _ := h.do("POST", "/v0/apps/old-copy/backups", "admin", nil); code != 409 {
		t.Errorf("backup of a copy: %d", code)
	}
	if code, _ := h.do("POST", "/v0/apps/old-copy/restore", "admin", map[string]any{"backup": "old-1"}); code != 409 {
		t.Errorf("restore over a copy: %d", code)
	}
	// Nobody makes a copy by hand: a manifest with copyOf is refused.
	manifest := map[string]any{"version": "1", "source": map[string]any{"image": map[string]any{"repository": "example/notes"}},
		"access": map[string]any{"subdomain": "sneaky", "port": 80, "auth": map[string]any{"mode": "none"}},
		"copyOf": map[string]any{"app": "notes", "backup": "notes-new"}}
	if code, body := h.do("POST", "/v0/apps", "admin", map[string]any{"name": "sneaky", "manifest": manifest}); code != 400 {
		t.Errorf("install with copyOf: %d %v", code, body)
	}
	if code, body = h.do("GET", "/v0/apps/old-copy", "viewer", nil); code != 200 || field(body, "copyOf", "app") != "old" {
		t.Errorf("app view: %d %v", code, body)
	}
}

// An agent tries a change on its app's copy first (E-319): it may ask for
// the copy (a person decides), changes of the copy apply themselves, also
// after one failed, and the change it then proposes for the app shows the
// try. An app that is merely named like a copy stays out of its reach.
func TestTryOnCopy(t *testing.T) {
	ctx := context.Background()
	done := metav1.NewTime(time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC))
	backup := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "notes-new", CreationTimestamp: done},
		Spec: cellv1.BackupSpec{App: "notes"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: &done}}
	withData := func(a *cellv1.App) *cellv1.App {
		a.Spec.Needs.Volumes = []cellv1.Volume{{Name: "data", Size: resource.MustParse("1Gi")}}
		return a
	}
	h := newHarness(t, withData(installed("notes", "oidc")), backup)
	code, body := h.do("POST", "/v0/apps/notes/copy", "agent", map[string]any{"reason": "try 1.1 first"})
	if code != 202 || field(body, "app") != "notes-copy" || field(body, "approval", "decision") != nil {
		t.Fatalf("agent asks for a copy: %d %v", code, body)
	}

	copied := withData(installed("notes-copy", "oidc"))
	copied.Spec.CopyOf = &cellv1.CopyOf{App: "notes", Backup: "notes-new"}
	h = newHarness(t, withData(installed("notes", "oidc")), copied)
	update := map[string]any{"patch": map[string]any{"version": "1.1"}, "checks": []any{map[string]any{"kind": "noRestarts", "for": 600}}}
	tries := 0
	try := func() string {
		t.Helper()
		tries++
		code, body := h.do("PATCH", "/v0/apps/notes-copy", "agent", update)
		if code != 202 || field(body, "approval", "by") != cellv1.PolicyAutonomy {
			t.Fatalf("try on the copy: %d %v", code, body)
		}
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &cr); err != nil {
			t.Fatal(err)
		}
		cr.Status.Phase, cr.Status.Message = cellv1.RunFailed, "noRestarts failed"
		cr.CreationTimestamp = metav1.NewTime(done.Add(time.Duration(tries) * time.Minute))
		if err := h.kube.Update(ctx, &cr); err != nil {
			t.Fatal(err)
		}
		return cr.Name
	}
	try()
	second := try()
	// Its access is a person's to change: the copy holds the app's data.
	open := map[string]any{"patch": map[string]any{"access": map[string]any{"groups": []any{}}}}
	if code, body := h.do("PATCH", "/v0/apps/notes-copy", "agent", open); code != 202 || field(body, "approval", "decision") != nil {
		t.Errorf("agent opens the copy to everyone: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/changes/"+second, "agent", nil); code != 200 {
		t.Errorf("agent reads its try: %d %v", code, body)
	}
	code, body = h.do("PATCH", "/v0/apps/notes", "agent", update)
	if code != 202 || field(body, "approval", "decision") != nil {
		t.Errorf("the change for the app: %d %v", code, body)
	}
	// The cluster dates a change when it records it; the fake does not.
	var real cellv1.ChangeRequest
	if err := h.kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &real); err != nil {
		t.Fatal(err)
	}
	real.CreationTimestamp = metav1.NewTime(done.Add(time.Hour))
	if err := h.kube.Update(ctx, &real); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/changes/"+real.Name, "admin", nil); code != 200 ||
		field(body, "tried", "change") != second || field(body, "tried", "phase") != "Failed" || field(body, "tried", "message") != "noRestarts failed" {
		t.Errorf("the slip's try: %d %v", code, field(body, "tried"))
	}
	if code, body := h.do("DELETE", "/v0/apps/notes-copy", "agent", nil); code != 202 || field(body, "approval", "by") != cellv1.PolicyAutonomy {
		t.Errorf("agent removes the copy: %d %v", code, body)
	}

	h = newHarness(t, withData(installed("notes", "oidc")), installed("notes-copy", "oidc"))
	if code, _ := h.do("PATCH", "/v0/apps/notes-copy", "agent", update); code != 403 {
		t.Errorf("an app named like a copy: %d", code)
	}
	if code, _ := h.do("GET", "/v0/apps/notes-copy/logs", "agent", nil); code != 403 {
		t.Errorf("its logs: %d", code)
	}
}
