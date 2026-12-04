package api

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An own app writes its documents with its key; its word names author and
// readers, in the cell's accounts and groups (E-239).
func TestAppDocuments(t *testing.T) {
	app := func(name string, context bool, mode string, groups ...string) *cellv1.App {
		return &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.AppSpec{Needs: cellv1.Needs{Context: context}, Access: cellv1.Access{Groups: groups, Auth: cellv1.Auth{Mode: mode}}}}
	}
	key := func(app, k string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-" + app, Name: cell.AppContextSecret}, Data: map[string][]byte{cell.AppContextKey: []byte(k)}}
	}
	h := newHarness(t, app("wiki", true, "oidc", "sales"), key("wiki", "wiki-key"), app("plain", false, "oidc"), key("plain", "plain-key"),
		app("local", true, "none"), key("local", "local-key"))
	ix := &store.Memory{}
	h.server.ContextIndex = ix
	id := h.server.Identity.(*fakeIdentity)
	id.users["viewer-user"] = keycloak.User{UID: "uid-viewer-user", Username: "viewer-user", Active: true}
	id.groups["sales"] = []string{}
	doc := func(id, kind, title, author string, readers ...string) map[string]any {
		return map[string]any{"id": id, "kind": kind, "title": title, "body": title + " text.", "author": author, "readers": readers}
	}
	put := func(app, k string, body map[string]any) (int, any) {
		t.Helper()
		return h.do("POST", "/v0/apps/"+app+"/documents", k, body)
	}

	one := map[string]any{"documents": []any{doc("1", "document", "Onboarding", "viewer-user", "*")}}
	for _, c := range []struct{ app, key string }{{"wiki", ""}, {"wiki", "plain-key"}, {"plain", "plain-key"}, {"gone", "wiki-key"}} {
		if code, _ := put(c.app, c.key, one); code != 401 {
			t.Errorf("app %s with key %q: %d", c.app, c.key, code)
		}
	}
	if code, body := put("wiki", "wiki-key", map[string]any{"documents": []any{doc("1", "page", "Onboarding", "")}}); code != 400 {
		t.Errorf("an unknown kind: %d %v", code, body)
	}
	code, body := put("wiki", "wiki-key", map[string]any{"documents": []any{
		doc("1", "document", "Onboarding", "viewer-user", "*"),
		doc("2", "ticket", "Payroll", "ghost", "user:ghost", "group:nope"),
		doc("3", "person", "Bob", "admin-user", "user:viewer-user", "group:sales"),
	}})
	if code != 200 || field(body, "written") != float64(3) {
		t.Fatalf("write: %d %v", code, body)
	}
	es, _ := ix.ContextEntries(context.Background(), store.ContextQuery{Apps: []string{"wiki"}, Principals: []string{"*", "group:sales", "user:uid-viewer-user"}, User: "app:wiki", Limit: 10})
	got := map[string]store.ContextEntry{}
	for _, e := range es {
		got[e.ExternalID] = e
	}
	if e := got["1"]; e.OwnerID != "uid-viewer-user" || !slices.Equal(e.Readers, []string{"group:sales"}) || e.Kind != "document" {
		t.Errorf("everyone in an app of sales: %+v", e)
	}
	if e := got["2"]; e.Owner != "app:wiki" || e.OwnerID != "app:wiki" || len(e.Readers) != 0 {
		t.Errorf("an unknown author and readers: %+v", e)
	}
	if e := got["3"]; e.OwnerID != "uid-admin-user" || !slices.Equal(e.Readers, []string{"group:sales", "user:uid-viewer-user"}) {
		t.Errorf("a person and a group: %+v", e)
	}
	// An app with accounts of its own names no one of the cell.
	if code, body := put("local", "local-key", map[string]any{"documents": []any{doc("1", "document", "Notes", "admin-user", "*", "user:viewer-user", "group:sales")}}); code != 200 {
		t.Fatalf("local write: %d %v", code, body)
	}
	if es, _ := ix.ContextEntries(context.Background(), store.ContextQuery{Apps: []string{"local"}, Principals: []string{"*"}, User: "app:local", Limit: 10}); len(es) != 1 ||
		es[0].OwnerID != "app:local" || !slices.Equal(es[0].Readers, []string{"*"}) {
		t.Errorf("an app's own names: %+v", es)
	}
	if code, body := put("local", "local-key", map[string]any{"deleted": []string{"1"}}); code != 200 || field(body, "deleted") != float64(1) {
		t.Errorf("local delete: %d %v", code, body)
	}
	// Its author reads it and changes nothing of it.
	code, body = h.do("GET", "/v0/context", "viewer", nil)
	if code != 200 || len(body.([]any)) != 2 || field(body.([]any)[0], "mine") != false || field(body.([]any)[0], "externalId") == nil {
		t.Fatalf("the author's search: %d %v", code, body)
	}
	if code, _ := h.do("DELETE", "/v0/context/"+field(body.([]any)[1], "id").(string), "viewer", nil); code != 404 {
		t.Errorf("the author deleted the app's entry: %d", code)
	}
	if code, body := put("wiki", "wiki-key", map[string]any{"deleted": []string{"1", "9"}}); code != 200 || field(body, "deleted") != float64(1) {
		t.Errorf("delete: %d %v", code, body)
	}
	// An app that no longer writes takes its entries along.
	var w cellv1.App
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "wiki"}, &w); err != nil {
		t.Fatal(err)
	}
	w.Spec.Needs.Context = false
	if err := h.kube.Update(context.Background(), &w); err != nil {
		t.Fatal(err)
	}
	if err := h.server.sweepAppEntries(context.Background()); err != nil {
		t.Fatal(err)
	}
	if es, _ := ix.ContextEntries(context.Background(), store.ContextQuery{User: "app:wiki", Principals: []string{"*", "group:sales"}, Limit: 10}); len(es) != 0 {
		t.Errorf("left after the sweep: %+v", es)
	}
}
