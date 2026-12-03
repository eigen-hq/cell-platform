package api

import (
	"encoding/json"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

func TestUndoChange(t *testing.T) {
	app := installed("notes", "oidc")
	app.Generation, app.UID, app.Spec.Version = 3, "notes-1", "1.1"
	before := installed("notes", "oidc").Spec
	before.Health.TimeoutSeconds = 30
	prev, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	done := func(name string, gen int64) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "update", Patch: &apiextensionsv1.JSON{Raw: []byte(`{"version":"1.1"}`)}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, PreviousSpec: &apiextensionsv1.JSON{Raw: prev},
				AppliedGeneration: gen, AppUID: "notes-1"}}
	}
	h := newHarness(t, app, done("notes-update-a", 3), done("notes-update-old", 2))

	if code, _ := h.do("POST", "/v0/changes/notes-update-a/undo", "viewer", nil); code != 403 {
		t.Errorf("viewer undoes: %d", code)
	}
	if code, _ := h.do("POST", "/v0/changes/notes-update-old/undo", "admin", nil); code != 409 {
		t.Errorf("undo under a later change: %d", code)
	}
	code, body := h.do("POST", "/v0/changes/notes-update-a/undo", "admin", nil)
	if code != 202 || field(body, "action") != "update" || field(body, "patch", "version") != "1.0" ||
		field(body, "approval", "decision") != "Approved" || field(body, "approval", "by") != "admin-user" || field(body, "reason") != "Undo of notes-update-a" {
		t.Fatalf("undo: %d %v", code, body)
	}
	if field(body, "patch", "health", "timeoutSeconds") != 30.0 || field(body, "replace") != nil {
		t.Errorf("undo patch: %v", body)
	}
	if code, _ := h.do("POST", "/v0/changes/"+field(body, "name").(string)+"/undo", "admin", nil); code != 409 {
		t.Errorf("undo of a change that has not run: %d", code)
	}
}
