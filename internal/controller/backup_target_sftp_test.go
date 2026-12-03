package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An SFTP target (a Storage Box): the operator reads the host keys once,
// the check Job and then the gateway trust only those, and no password
// reaches the status.
func TestBackupTargetSFTP(t *testing.T) {
	ctx := context.Background()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	known := []byte(knownhosts.Line([]string{"u1.your-storagebox.de:23"}, hostKey) + "\n")
	req := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupTargetRequest, UID: "req-1"},
		Data: map[string][]byte{"type": []byte("sftp"), "host": []byte("u1.your-storagebox.de"), "port": []byte("23"), "user": []byte("u1"),
			"password": []byte("pw-s3cr3t"), "requester": []byte("ann"), "requestedAt": []byte("2026-11-25T10:00:00Z")}}
	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupTargetSecret},
		Data: map[string][]byte{"password": []byte("pw"), "gatewayKey": []byte("gk"), "prefix": []byte("cell.test")}}
	gateway := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: backupGateway}}
	c := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(target, gateway, req).Build()
	scans := 0
	r := &BackupTargetReconciler{Client: c, Reader: c, RcloneImage: "rclone:test",
		ScanHostKeys: func(_ context.Context, host string, port int) ([]byte, error) {
			scans++
			if host != "u1.your-storagebox.de" || port != 23 {
				t.Errorf("scanned %s:%d", host, port)
			}
			return known, nil
		}}
	step := func() cell.BackupTarget {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		if err := c.Get(ctx, system(cell.BackupTargetStatus), &cm); err != nil {
			t.Fatal(err)
		}
		raw := cm.Data[cell.BackupTargetStatusKey]
		if strings.Contains(raw, "pw-s3cr3t") || strings.Contains(raw, cell.Obscure("pw-s3cr3t")) {
			t.Fatalf("the status holds the password: %s", raw)
		}
		var s cell.BackupTarget
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	if s := step(); s.Check.State != cell.CheckRunning || s.Check.Target != "sftp://u1.your-storagebox.de:23/cell.test" {
		t.Fatalf("checking: %+v", s.Check)
	}
	if err := c.Get(ctx, system(cell.BackupTargetRequest), req); err != nil {
		t.Fatal(err)
	}
	if conf := string(req.Data["rclone.conf"]); !strings.Contains(conf, "type = sftp\n") || !strings.Contains(conf, "known_hosts_file = "+cell.KnownHostsFile) ||
		!bytes.Equal(req.Data["knownHosts"], known) {
		t.Fatalf("request: %q", req.Data)
	}
	step()
	finishCheck(t, c, true, "")
	step()
	rollOut(t, c)
	s := step()
	if s.Check.State != cell.CheckPassed || s.Kind != "sftp" || s.Host != "u1.your-storagebox.de" || s.Port != 23 || s.User != "u1" ||
		s.Where != "sftp://u1.your-storagebox.de:23/cell.test" || len(s.HostKeys) != 1 || !strings.HasPrefix(s.HostKeys[0], "ssh-ed25519 SHA256:") {
		t.Fatalf("passed: %+v %+v", s, s.Check)
	}
	if scans != 1 {
		t.Errorf("scanned %d times, want once", scans)
	}
	if err := c.Get(ctx, system(cell.BackupTargetSecret), target); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(target.Data["knownHosts"], known) || target.Data["privateKey"] != nil || string(target.Data["root"]) != "cell.test" ||
		string(target.Data["password"]) != "pw" || !strings.Contains(string(target.Data["rclone.conf"]), "\npass = "+cell.Obscure("pw-s3cr3t")+"\n") {
		t.Errorf("target: %q", target.Data)
	}
	if err := c.Get(ctx, system(cell.BackupTargetRequest), req); !apierrors.IsNotFound(err) {
		t.Errorf("request left behind: %v", err)
	}

	// A server whose keys cannot be read fails the check before any Job.
	req = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupTargetRequest, UID: "req-2"},
		Data: map[string][]byte{"type": []byte("sftp"), "host": []byte("nas.example.com"), "user": []byte("u1"),
			"password": []byte("pw-s3cr3t"), "requester": []byte("ann"), "requestedAt": []byte("2026-11-25T11:00:00Z")}}
	if err := c.Create(ctx, req); err != nil {
		t.Fatal(err)
	}
	r.ScanHostKeys = func(context.Context, string, int) ([]byte, error) {
		return nil, errors.New("reading the SSH host keys: refused")
	}
	if s := step(); s.Check.State != cell.CheckFailed || s.Check.Message != "reading the SSH host keys: refused" || s.Kind != "sftp" {
		t.Errorf("failed scan: %+v %+v", s, s.Check)
	}
	if err := c.Get(ctx, system(checkJobName), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("a Job ran: %v", err)
	}
}

// scanHostKeys reads every kind of host key a server offers, in the form
// rclone's known_hosts_file takes, and never logs in.
func TestScanHostKeys(t *testing.T) {
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		t.Error("the scan tried to log in")
		return nil, errors.New("no")
	}}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, k := range []any{edKey, ecKey} {
		s, err := ssh.NewSignerFromKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AddHostKey(s)
		want = append(want, s.PublicKey().Type())
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _, _, _ = ssh.NewServerConn(conn, cfg)
				_ = conn.Close()
			}()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	// The guard refuses loopback, the cell's own: the test server lives there.
	if _, err := scanHostKeys(context.Background(), "127.0.0.1", port); err == nil || !strings.Contains(err.Error(), "of the cell itself") {
		t.Fatalf("loopback: %v", err)
	}
	for _, refused := range []string{"[::1]:22", "[::ffff:127.0.0.1]:22", "169.254.169.254:22", "[fe80::1]:22", "0.0.0.0:22", "224.0.0.1:22"} {
		if refuseOwnAddresses("tcp", refused, nil) == nil {
			t.Errorf("%s passed", refused)
		}
	}
	for _, open := range []string{"10.0.0.5:22", "192.168.1.5:23", "203.0.113.5:23", "[2001:db8::1]:22"} {
		if err := refuseOwnAddresses("tcp", open, nil); err != nil {
			t.Errorf("%s: %v", open, err)
		}
	}
	scanControl = nil
	defer func() { scanControl = refuseOwnAddresses }()
	out, err := scanHostKeys(context.Background(), "127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	host := "[127.0.0.1]:" + strconv.Itoa(port)
	if len(lines) != len(want) {
		t.Fatalf("lines: %q", lines)
	}
	for i, line := range lines {
		if f := strings.Fields(line); len(f) != 3 || f[0] != host || f[1] != want[i] {
			t.Errorf("line %q, want %s %s", line, host, want[i])
		}
	}

	// Nothing listens: no keys, and why.
	_ = l.Close()
	if _, err := scanHostKeys(context.Background(), "127.0.0.1", port); err == nil || !strings.Contains(err.Error(), "reading the SSH host keys") {
		t.Errorf("closed port: %v", err)
	}
}
