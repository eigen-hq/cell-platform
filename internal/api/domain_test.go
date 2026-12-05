package api

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An app's own domain (E-330) is a change like any other, refused before
// anyone approves it when the cell cannot serve it or another app has it;
// the app shows how far it is.
func TestAppDomain(t *testing.T) {
	taken := installed("plain", "none")
	taken.Spec.Access.Domain = "plain.example.com"
	notes := installed("notes", "oidc")
	notes.Status.Domain = &cellv1.DomainStatus{Name: "old.example.com", State: cellv1.DomainWaiting,
		Record: &cellv1.DNSRecord{Type: "A", Name: "old.example.com", Value: "192.0.2.10"}}
	h := newHarness(t, notes, taken, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"},
		Data: map[string]string{"domain": "cell.localhost", "tls": "acme", "publicAddress": "192.0.2.10"}})

	code, body := h.do("GET", "/v0/apps/notes", "viewer", nil)
	if code != 200 || field(body, "domain", "record", "value") != "192.0.2.10" || field(body, "domain", "state") != "Waiting" {
		t.Errorf("app: %d %v", code, body)
	}
	use := func(domain string) int {
		code, _ := h.do("PATCH", "/v0/apps/notes", "admin", map[string]any{"patch": map[string]any{"access": map[string]any{"domain": domain}}})
		return code
	}
	if code := use("wiki.example.com"); code != 202 {
		t.Errorf("own domain: %d", code)
	}
	if code := use("plain.example.com"); code != 409 {
		t.Errorf("another app's domain: %d", code)
	}
	if code := use("x.cell.localhost"); code != 409 {
		t.Errorf("a name of the cell's domain: %d", code)
	}
}
