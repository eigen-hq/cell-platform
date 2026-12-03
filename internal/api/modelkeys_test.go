package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An admin makes a key for a client outside the cell, sees it once, and
// removes it; the cell keeps only its hash (E-231).
func TestModelKeys(t *testing.T) {
	h := newHarness(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}})
	h.server.ModelsHost = "models.example.org"
	if code, _ := h.do("POST", "/v0/models/keys", "agent", map[string]any{"name": "laptop"}); code != 403 {
		t.Errorf("agent makes a key: %d", code)
	}
	if code, _ := h.do("POST", "/v0/models/keys", "admin", map[string]any{"name": "Laptop"}); code != 400 {
		t.Errorf("bad name: %d", code)
	}
	code, got := h.do("POST", "/v0/models/keys", "admin", map[string]any{"name": "laptop"})
	key, _ := field(got, "key").(string)
	if code != 201 || !strings.HasPrefix(key, "cell-") || field(got, "openaiUrl") != "https://models.example.org/v1" || field(got, "by") != "admin-user" {
		t.Fatalf("add: %d %v", code, got)
	}
	if code, _ := h.do("POST", "/v0/models/keys", "admin", map[string]any{"name": "laptop"}); code != 409 {
		t.Errorf("again: %d", code)
	}
	var cm corev1.ConfigMap
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}, &cm); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(key))
	if v := cm.Data["laptop"]; !strings.HasPrefix(v, "sha256:"+hex.EncodeToString(sum[:])+" ") || strings.Contains(v, key) {
		t.Errorf("stored %q", v)
	}
	code, got = h.do("GET", "/v0/models/keys", "admin", nil)
	if list, _ := got.([]any); code != 200 || len(list) != 1 || field(list[0], "name") != "laptop" || field(list[0], "by") != "admin-user" || field(list[0], "key") != nil {
		t.Errorf("list: %d %v", code, got)
	}
	if code, _ := h.do("DELETE", "/v0/models/keys/laptop", "admin", nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/models/keys/laptop", "admin", nil); code != 404 {
		t.Errorf("remove again: %d", code)
	}
}
