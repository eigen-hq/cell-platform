package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The API tells what the operator wrote about the target, and an admin's
// new target becomes a request for the operator to check, one at a time.
func TestBackupTarget(t *testing.T) {
	h := newHarness(t)
	code, body := h.do("GET", "/v0/backup-target", "viewer", nil)
	if code != 200 || field(body, "configured") != false {
		t.Fatalf("before the operator wrote anything: %d %v", code, body)
	}

	status, _ := json.Marshal(cell.BackupTarget{Configured: true, Kind: "s3", Where: "https://s3.test/b/cell", Endpoint: "https://s3.test",
		Region: "us-east-1", Bucket: "b", Prefix: "cell", AccessKey: "AKID"})
	if err := h.kube.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupTargetStatus},
		Data:       map[string]string{cell.BackupTargetStatusKey: string(status)},
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/backup-target", "viewer", nil); code != 200 || field(body, "where") != "https://s3.test/b/cell" || field(body, "check") != nil {
		t.Errorf("get: %d %v", code, body)
	}

	// The key's ID reaches no agent: it goes to the model (E-202).
	if _, body := h.do("GET", "/v0/backup-target", "admin", nil); field(body, "accessKey") == nil {
		t.Errorf("admin reads no key ID: %v", body)
	}
	if code, body := h.do("GET", "/v0/backup-target", "agent", nil); code != 200 || field(body, "accessKey") != nil {
		t.Errorf("agent reads the key ID: %d %v", code, body)
	}
	good := map[string]any{"endpoint": "https://fsn1.your-objectstorage.com/", "bucket": "cell-backups", "accessKey": "AK", "secretKey": "s3cr3t/+="}
	if code, _ := h.do("PUT", "/v0/backup-target", "viewer", good); code != 403 {
		t.Errorf("viewer sets the target: %d", code)
	}
	// An agent only proposes it, without the secret key (E-202).
	if code, _ := h.do("PUT", "/v0/backup-target", "agent", good); code != 400 {
		t.Errorf("agent sends the secret key: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/backup-target", "agent", map[string]any{"endpoint": "https://fsn1.your-objectstorage.com/", "bucket": "cell-backups", "accessKey": "AK"}); code != 400 {
		t.Errorf("agent sends the key's ID: %d", code)
	}
	code, body = h.do("PUT", "/v0/backup-target", "agent", map[string]any{"endpoint": "https://fsn1.your-objectstorage.com/", "bucket": "cell-backups"})
	if code != 202 || jsonOf(field(body, "credentials")) != `["accessKey","secretKey"]` || field(body, "values", "accessKey") != nil || field(body, "values", "secretKey") != nil {
		t.Errorf("agent proposes the target: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/backup-target", "agent", map[string]any{"type": "sftp", "host": "u1.example.com", "user": "u1"}); code != 202 || jsonOf(field(body, "credentials")) != `["password","privateKey"]` {
		t.Errorf("agent proposes sftp: %d %v", code, body)
	}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for key, val := range good {
			m[key] = val
		}
		m[k] = v
		return m
	}
	for name, bad := range map[string]map[string]any{
		"ftp endpoint":    with("endpoint", "ftp://s3.test"),
		"endpoint path":   with("endpoint", "https://s3.test/bucket"),
		"endpoint query":  with("endpoint", "https://s3.test?x=1"),
		"user in url":     with("endpoint", "https://me@s3.test"),
		"bucket quote":    with("bucket", `b"x`),
		"bucket slash":    with("bucket", "b/x"),
		"newline in key":  with("secretKey", "k\nendpoint = https://evil"),
		"space in key":    with("accessKey", "a b"),
		"quoted key":      with("secretKey", `"""k"""`),
		"key reference":   with("secretKey", "%(access_key_id)s"),
		"backtick key":    with("accessKey", "`k`"),
		"prefix dots":     with("prefix", "a/../b"),
		"prefix slash":    with("prefix", "/a"),
		"prefix quote":    with("prefix", `a"`),
		"region capitals": with("region", "EU"),
		"plain http":      with("endpoint", "http://10.0.0.5:9000"),
		"http host name":  map[string]any{"endpoint": "http://minio.lan", "privateNetwork": true, "bucket": "b-1", "accessKey": "AK", "secretKey": "k"},
		"http public ip":  map[string]any{"endpoint": "http://203.0.113.5", "privateNetwork": true, "bucket": "b-1", "accessKey": "AK", "secretKey": "k"},
		"unknown type":    map[string]any{"type": "ftp", "host": "nas.lan", "user": "u", "password": "p"},
		"unknown field":   with("pasword", "p"),
		"sftp no secret":  map[string]any{"type": "sftp", "host": "nas.lan", "user": "u"},
		"smb public host": map[string]any{"type": "smb", "host": "203.0.113.5", "user": "u", "password": "p", "share": "s"},
	} {
		if code, _ := h.do("PUT", "/v0/backup-target", "admin", bad); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}

	code, body = h.do("PUT", "/v0/backup-target", "admin", good)
	if code != 202 || field(body, "check", "state") != "checking" || field(body, "check", "by") != "admin-user" ||
		field(body, "check", "at") != "2026-11-19T12:00:00Z" || field(body, "check", "target") != "https://fsn1.your-objectstorage.com/cell-backups/cell" ||
		field(body, "where") != "https://s3.test/b/cell" {
		t.Errorf("put: %d %v", code, body)
	}
	if strings.Contains(strings.ToLower(jsonOf(body)), "s3cr3t") {
		t.Errorf("the answer holds the secret key: %v", body)
	}
	var req corev1.Secret
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: cell.BackupTargetRequest}, &req); err != nil {
		t.Fatal(err)
	}
	d := req.StringData
	if d["endpoint"] != "https://fsn1.your-objectstorage.com" || d["region"] != "us-east-1" || d["bucket"] != "cell-backups" || d["prefix"] != "" ||
		d["secretKey"] != "s3cr3t/+=" || d["requester"] != "admin-user" || d["requestedAt"] != "2026-11-19T12:00:00Z" || d["privateNetwork"] != "false" {
		t.Errorf("request: %v", d)
	}
	if code, _ := h.do("PUT", "/v0/backup-target", "admin", good); code != 409 {
		t.Errorf("second check while one runs: %d", code)
	}

	// Plain http on a private network, asked for on purpose.
	if err := h.kube.Delete(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
	private := with("endpoint", "http://10.0.0.5:9000")
	private["privateNetwork"] = true
	if code, body := h.do("PUT", "/v0/backup-target", "admin", private); code != 202 {
		t.Fatalf("private http: %d %v", code, body)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: cell.BackupTargetRequest}, &req); err != nil {
		t.Fatal(err)
	}
	if req.StringData["privateNetwork"] != "true" || req.StringData["endpoint"] != "http://10.0.0.5:9000" {
		t.Errorf("private request: %v", req.StringData)
	}

	// A Storage Box over SFTP.
	if err := h.kube.Delete(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
	box := map[string]any{"type": "sftp", "host": "u1.your-storagebox.de", "port": 23, "user": "u1", "password": "pass word", "prefix": "cell"}
	code, body = h.do("PUT", "/v0/backup-target", "admin", box)
	if code != 202 || field(body, "check", "target") != "sftp://u1.your-storagebox.de:23/cell" || strings.Contains(jsonOf(body), "pass word") {
		t.Fatalf("sftp: %d %v", code, body)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: cell.BackupTargetRequest}, &req); err != nil {
		t.Fatal(err)
	}
	if d := req.StringData; d["type"] != "sftp" || d["host"] != "u1.your-storagebox.de" || d["port"] != "23" || d["user"] != "u1" || d["password"] != "pass word" {
		t.Errorf("sftp request: %v", d)
	}
}

// An admin sets how long backups are kept, within bounds (E-174).
func TestBackupRetention(t *testing.T) {
	settings := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupSettings}}
	h := newHarness(t, settings)
	if code, body := h.do("GET", "/v0/backup-settings", "viewer", nil); code != 200 || field(body, "retentionDays") != 30.0 {
		t.Errorf("default: %d %v", code, body)
	}
	for _, days := range []int{6, 366} {
		if code, _ := h.do("PUT", "/v0/backup-settings", "admin", map[string]any{"retentionDays": days}); code != 400 {
			t.Errorf("%d days: %d", days, code)
		}
	}
	if code, _ := h.do("PUT", "/v0/backup-settings", "agent", map[string]any{"retentionDays": 14, "keepCopies": 3}); code != 403 {
		t.Errorf("agent sets retention: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/backup-settings", "admin", map[string]any{"retentionDays": 14, "keepCopies": 0}); code != 400 {
		t.Errorf("no copy kept: %d", code)
	}
	if code, body := h.do("PUT", "/v0/backup-settings", "admin", map[string]any{"retentionDays": 14, "keepCopies": 5}); code != 200 || field(body, "retentionDays") != 14.0 || field(body, "keepCopies") != 5.0 {
		t.Errorf("set: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/backup-settings", "viewer", nil); code != 200 || field(body, "retentionDays") != 14.0 || field(body, "keepCopies") != 5.0 {
		t.Errorf("after set: %d %v", code, body)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
