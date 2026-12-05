package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/notify"
)

// A warning goes out on a channel without a mail server, a failed channel
// does not repeat a mail, and with nowhere to go nothing is marked (E-267).
func TestTell(t *testing.T) {
	hits, failing := 0, false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		if failing {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	channels := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: notify.Secret},
		Data: map[string][]byte{"hook": []byte("generic+" + srv.URL + "/in?skiptlsverify=yes&template=json")}}
	mail := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings},
		Data: cell.Mail{Host: "smtp.example.org", Port: 587, From: "cell@example.org"}.Data()}
	ctx, now := context.Background(), time.Now()
	admins := func(context.Context) ([]string, error) { return []string{"ann@example.org"}, nil }
	mails := 0
	send := func(context.Context, cell.Mail, []string, string, string) error { mails++; return nil }

	rd := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	if warned, err := tell(ctx, rd, send, admins, "s", "b", now); warned != "" || err != nil {
		t.Errorf("nowhere: %q %v", warned, err)
	}
	rd = fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(channels).Build()
	if warned, err := tell(ctx, rd, send, admins, "s", "b", now); warned == "" || warned == nobody || err != nil || hits != 1 || mails != 0 {
		t.Errorf("channel only: %q %v %d", warned, err, hits)
	}
	failing = true
	if warned, err := tell(ctx, rd, send, admins, "s", "b", now); warned != "" || err == nil {
		t.Errorf("channel failed, nothing went out: %q %v", warned, err)
	}
	rd = fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(channels, mail).Build()
	if warned, err := tell(ctx, rd, send, admins, "s", "b", now); warned == "" || err != nil || mails != 1 {
		t.Errorf("mailed, channel failed: %q %v", warned, err)
	}
	failMail := func(context.Context, cell.Mail, []string, string, string) error { return errors.New("refused") }
	before := hits
	if _, err := tell(ctx, rd, failMail, admins, "s", "b", now); err == nil || hits != before {
		t.Errorf("a failed mail went on to the channels: %v", err)
	}
}
