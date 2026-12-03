package cell

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The own mail server opens to mail apps only when the read says that
// nobody waits for their mail passwords to be revoked (E-215).
func TestMailClosed(t *testing.T) {
	held := func(names string) *corev1.Secret {
		return &corev1.Secret{Data: map[string][]byte{MailRevokeNames: []byte(names)}}
	}
	for _, c := range []struct {
		what   string
		sec    *corev1.Secret
		err    error
		closed bool
		fails  bool
	}{
		{"gone", &corev1.Secret{}, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, MailRevoke), false, false},
		{"emptied", &corev1.Secret{}, nil, false, false},
		{"nobody", held("[]"), nil, false, false},
		{"one", held(`["bob"]`), nil, true, false},
		{"a name with a space", held(`["eve carol"]`), nil, true, false},
		{"not JSON", held("bob\ncarol"), nil, true, true},
		{"null", held("null"), nil, true, true},
		{"empty value", held(""), nil, true, true},
		{"not an array", held(`"bob"`), nil, true, true},
		{"an object", held(`{"bob":true}`), nil, true, true},
		{"not strings", held(`[1]`), nil, true, true},
		{"a null name", held(`["bob",null]`), nil, true, true},
		{"an empty name", held(`[""]`), nil, true, true},
		{"unreadable", &corev1.Secret{}, errors.New("connection refused"), true, true},
		{"forbidden", &corev1.Secret{}, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, MailRevoke, errors.New("no")), true, true},
	} {
		closed, err := MailClosed(c.sec, c.err)
		if closed != c.closed || (err != nil) != c.fails {
			t.Errorf("%s: closed %v, error %v", c.what, closed, err)
		}
	}
	if names, err := MailRevokeHeld(held(`["eve carol","bob"]`)); err != nil || len(names) != 2 || names[0] != "eve carol" {
		t.Errorf("held: %q %v", names, err)
	}
}

// TestMailGreeting: the client greets with the sender's domain.
func TestMailGreeting(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	got := make(chan string, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			got <- err.Error()
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("220 test\r\n"))
		line, _ := bufio.NewReader(conn).ReadString('\n')
		got <- strings.TrimSpace(line)
		_, _ = conn.Write([]byte("250 test\r\n"))
	}()
	port := l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m := Mail{Host: "127.0.0.1", Port: port, From: "cell@cell.example.com"}
	if _, err := m.Dial(ctx); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("Dial without STARTTLS: %v, want its error", err)
	}
	if line := <-got; line != "EHLO cell.example.com" {
		t.Errorf("greeting %q, want EHLO cell.example.com", line)
	}
}
