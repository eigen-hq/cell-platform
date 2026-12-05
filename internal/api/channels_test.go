package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/notify"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// A channel is saved only once its test message arrived and lists without
// its URL; security warnings reach it also without a mail server (E-267).
func TestChannels(t *testing.T) {
	h := newHarness(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"},
		Data: map[string]string{"domain": "example.org"}})
	var sent []string
	var fail error
	h.server.SendChannel = func(_ context.Context, u, title, _ string) error {
		if fail != nil {
			return fail
		}
		sent = append(sent, u+"|"+title)
		return nil
	}
	hook := map[string]any{"url": "https://hooks.slack.com/services/T1/B2/secret"}
	if code, _ := h.do("PUT", "/v0/channels/ops", "viewer", hook); code != 403 {
		t.Errorf("viewer adds: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/channels/Ops%20Room", "admin", hook); code != 400 {
		t.Errorf("bad name: %d", code)
	}
	fail = errors.New("404 Not Found")
	if code, body := h.do("PUT", "/v0/channels/ops", "admin", hook); code != 400 || !strings.Contains(fmt.Sprint(body), "404") {
		t.Errorf("failed test saved: %d %v", code, body)
	}
	fail = nil
	if code, body := h.do("PUT", "/v0/channels/ops", "admin", hook); code != 200 || field(body, "service") != "slack" ||
		len(sent) != 1 || sent[0] != "slack://hook:T1-B2-secret@webhook|Test from the cell example.org" {
		t.Fatalf("add: %d %v %q", code, body, sent)
	}
	if code, body := h.do("GET", "/v0/channels", "admin", nil); code != 200 || !strings.Contains(fmt.Sprint(body), "ops") ||
		strings.Contains(fmt.Sprint(body), "secret") {
		t.Errorf("list: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/channels/ops/test", "admin", nil); code != 204 || len(sent) != 2 {
		t.Errorf("test: %d %q", code, sent)
	}
	if code, _ := h.do("POST", "/v0/channels/none/test", "admin", nil); code != 404 {
		t.Errorf("test of none: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/channels/ops", "admin", nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
	if code, body := h.do("GET", "/v0/channels", "admin", nil); code != 200 || fmt.Sprint(body) != "[]" {
		t.Errorf("after remove: %d %v", code, body)
	}

	// A security event reaches a webhook although the cell has no mail
	// server.
	var got []map[string]string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m)
	}))
	defer srv.Close()
	defer func(c types.HTTPClient) { notify.HTTPClient = c }(notify.HTTPClient)
	notify.HTTPClient = srv.Client()
	ctx := context.Background()
	if err := h.server.setSecretKey(ctx, notify.Secret, "hook", []byte("generic+"+srv.URL+"/in?skiptlsverify=yes&template=json")); err != nil {
		t.Fatal(err)
	}
	mem := &store.Memory{}
	h.server.Actions = mem
	at := h.server.now().Add(-time.Minute)
	if _, err := mem.RecordAction(ctx, store.Action{Key: "a", ActorKind: store.ByPerson, Actor: "x", Action: "resetSecondFactor",
		Targets: []string{"user/bob"}, Outcome: store.Succeeded, StartedAt: at, EndedAt: &at}); err != nil {
		t.Fatal(err)
	}
	if err := h.server.warnSecurity(ctx); err != nil {
		t.Fatal(err)
	}
	marks, err := mem.Actions(ctx, store.ActionFilter{KeyPrefix: "warned/", Limit: 10})
	if len(got) != 1 || !strings.HasPrefix(got[0]["title"], "Security: Second factor of bob reset") ||
		err != nil || len(marks) != 1 || !strings.HasPrefix(marks[0].Detail, "sent to 1 channels: ") {
		t.Fatalf("%v %v %+v", got, err, marks)
	}
}
