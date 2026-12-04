package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// A mail server setup that does not answer holds up no revocation (E-215).
func TestKeepMailDrainsDuringSetup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var drains atomic.Int32
	setup := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	drain := func(context.Context) error {
		drains.Add(1)
		return nil
	}
	go keepMail(ctx, slog.New(slog.DiscardHandler), setup, drain, 10*time.Millisecond)
	for end := time.Now().Add(5 * time.Second); drains.Load() < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("passes during a setup that does not answer: %d", drains.Load())
		}
	}
}

// The passes and the liveness start before the database and the identity: an
// identity that does not answer holds up no revocation (E-215), and the
// kubelet sees the API alive but not ready.
func TestServeBeforeIdentity(t *testing.T) {
	release := make(chan struct{})
	identity := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer identity.Close()
	defer close(release)
	mail := httptest.NewServer(http.NotFoundHandler())
	defer mail.Close()
	for k, v := range map[string]string{"CELL_PLATFORM_SECRET": "t", "KEYCLOAK_URL": identity.URL, "CELL_DOMAIN": "example.test",
		"CELL_DB_URI": "postgres://cell@127.0.0.1:1/cell", "MAIL_ADMIN_PASSWORD": "pw", "MAIL_URL": mail.URL,
		"CONSOLE_DIR": "", "CELL_JOIN_SERVER": "", "MESH_CLIENT_SECRET": ""} {
		t.Setenv(k, v)
	}
	read := make(chan struct{}, 1)
	kube := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == cell.MailRevoke {
				select {
				case read <- struct{}{}:
				default:
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, slog.New(slog.DiscardHandler), &rest.Config{}, kube, nil, ln) }()
	select {
	case <-read:
	case err := <-done:
		t.Fatalf("the API ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Error("no pass while the identity does not answer")
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/v0/apps": 503} {
		resp, err := hc.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Errorf("%s while the identity does not answer: %v", path, err)
			continue
		}
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
		if resp.StatusCode != want {
			t.Errorf("%s while the identity does not answer: %d, want %d", path, resp.StatusCode, want)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the API ended with %v, want it stopped", err)
	}
}
