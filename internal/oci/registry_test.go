package oci

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// A registry that comes back a moment after the first request, as after a
// cell update, still answers it.
func TestRegistryWaitsForRestart(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), ReadHeaderTimeout: time.Second}
	defer func() { _ = srv.Close() }()
	go func() {
		time.Sleep(1500 * time.Millisecond)
		if l, err := net.Listen("tcp", addr); err == nil {
			_ = srv.Serve(l)
		}
	}()
	ok, err := (&Registry{URL: "http://" + addr}).HasBlob(context.Background(), "sources/x", "sha256:00")
	if err != nil || !ok {
		t.Fatalf("HasBlob = %v, %v; want the blob after the restart", ok, err)
	}
}
