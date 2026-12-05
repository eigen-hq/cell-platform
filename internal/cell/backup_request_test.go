package cell

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// rclone's own vectors (fs/config/obscure/obscure_test.go).
func TestObscure(t *testing.T) {
	for _, c := range []struct{ in, iv, want string }{
		{"", "aaaaaaaaaaaaaaaa", "YWFhYWFhYWFhYWFhYWFhYQ"},
		{"potato", "aaaaaaaaaaaaaaaa", "YWFhYWFhYWFhYWFhYWFhYXMaGgIlEQ"},
		{"potato", "bbbbbbbbbbbbbbbb", "YmJiYmJiYmJiYmJiYmJiYp3gcEWbAw"},
	} {
		if got := obscure(c.in, []byte(c.iv)); got != c.want {
			t.Errorf("obscure(%q, %q) = %q, want %q", c.in, c.iv, got, c.want)
		}
	}
	// The same password gives the same conf, so a target asked for again
	// is no switch.
	a, b := Obscure("pw"), Obscure("pw")
	if a != b || a == Obscure("px") {
		t.Error("Obscure is not a function of its input")
	}
	if Reveal(Obscure("potato")) != "potato" || Reveal("not base64!") != "" {
		t.Error("Reveal does not read back what Obscure wrote")
	}
}

func TestTargetRequestConf(t *testing.T) {
	key := testPrivateKey(t, nil)
	for _, c := range []struct {
		q           TargetRequest
		prefix      string
		conf        string
		root, where string
	}{{
		// Byte for byte what bootstrap writes.
		q:      TargetRequest{Endpoint: "https://fsn1.your-objectstorage.com/", Bucket: "bkt", AccessKey: "AKID", SecretKey: "s3cr3t/key+"},
		prefix: "cell.example",
		conf:   "[target]\ntype = s3\nprovider = Other\nendpoint = https://fsn1.your-objectstorage.com\naccess_key_id = AKID\nsecret_access_key = s3cr3t/key+\nregion = us-east-1\ndirectory_markers = true",
		root:   "bkt/cell.example", where: "https://fsn1.your-objectstorage.com/bkt/cell.example",
	}, {
		q:      TargetRequest{Type: TargetSFTP, Host: "u1.your-storagebox.de", Port: 23, User: "u1", Password: "a b'c\"#;%", PrivateKey: key},
		prefix: "backups/cell",
		conf: "[target]\ntype = sftp\nhost = u1.your-storagebox.de\nuser = u1\nport = 23\npass = " + Obscure("a b'c\"#;%") +
			"\nkey_file = /ssh/key\nknown_hosts_file = /ssh/known_hosts\nshell_type = none",
		root: "backups/cell", where: "sftp://u1.your-storagebox.de:23/backups/cell",
	}, {
		q:      TargetRequest{Type: TargetSFTP, Host: "2001:db8::1", User: "backup", PrivateKey: key},
		prefix: "cell",
		conf:   "[target]\ntype = sftp\nhost = 2001:db8::1\nuser = backup\nport = 22\nkey_file = /ssh/key\nknown_hosts_file = /ssh/known_hosts\nshell_type = none",
		root:   "cell", where: "sftp://[2001:db8::1]:22/cell",
	}, {
		q:      TargetRequest{Type: TargetWebDAV, Endpoint: "https://cloud.example.com/remote.php/dav/files/backup/", User: "backup", Password: "pw"},
		prefix: "cell",
		conf:   "[target]\ntype = webdav\nurl = https://cloud.example.com/remote.php/dav/files/backup/\nvendor = other\nuser = backup\npass = " + Obscure("pw"),
		root:   "cell", where: "https://cloud.example.com/remote.php/dav/files/backup/cell",
	}, {
		q:      TargetRequest{Type: TargetSMB, Host: "192.168.1.5", User: "backup", Password: "pw", Share: "backups", Domain: "WORKGROUP"},
		prefix: "cell",
		conf:   "[target]\ntype = smb\nhost = 192.168.1.5\nuser = backup\nport = 445\npass = " + Obscure("pw") + "\ndomain = WORKGROUP",
		root:   "backups/cell", where: "smb://192.168.1.5:445/backups/cell",
	}} {
		q := c.q
		if err := q.Check(); err != nil {
			t.Errorf("%+v: %v", c.q, err)
			continue
		}
		if got := q.Conf(); got != c.conf {
			t.Errorf("conf:\n%s\nwant:\n%s", got, c.conf)
		}
		if root := q.Root(c.prefix); root != c.root || q.Where(root) != c.where {
			t.Errorf("%s: root %q, where %q", q.Type, root, q.Where(root))
		}
		// Through the request Secret and back.
		data := map[string][]byte{}
		for k, v := range q.Data() {
			data[k] = []byte(v)
		}
		back := RequestFrom(data)
		if err := back.Check(); err != nil || !reflect.DeepEqual(back, q) {
			t.Errorf("round trip: %+v (%v), want %+v", back, err, q)
		}
	}
}

// A request that fails Check is still shown where it pointed, without the
// password a hand-written endpoint may carry.
func TestWhereLeavesOutUserInfo(t *testing.T) {
	q := TargetRequest{Endpoint: "https://AKID:pw@s3.example.com/?x=pw"}
	if err := q.Check(); err == nil {
		t.Fatal("an endpoint with user info passed Check")
	}
	if w := q.Where("bucket/cell"); w != "https://s3.example.com/bucket/cell" {
		t.Errorf("where: %q", w)
	}
}

func TestTargetRequestCheck(t *testing.T) {
	s3 := TargetRequest{Endpoint: "https://s3.test", Bucket: "bkt", AccessKey: "AKID", SecretKey: "k"}
	sftp := TargetRequest{Type: TargetSFTP, Host: "nas.example.com", User: "backup", Password: "pw"}
	dav := TargetRequest{Type: TargetWebDAV, Endpoint: "https://dav.example.com/backup", User: "backup", Password: "pw"}
	smb := TargetRequest{Type: TargetSMB, Host: "10.0.0.5", User: "backup", Password: "pw", Share: "backups"}
	for _, ok := range []TargetRequest{s3, sftp, dav, smb,
		with(sftp, func(q *TargetRequest) { q.Password, q.PrivateKey = "", testPrivateKey(t, nil) }),
		with(sftp, func(q *TargetRequest) { q.Host = "203.0.113.5" }),
		with(dav, func(q *TargetRequest) { q.Endpoint, q.PrivateNetwork = "http://192.168.1.5:8080/dav/", true }),
		with(s3, func(q *TargetRequest) { q.Prefix = "backups/cell.example" }),
	} {
		if err := ok.Check(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for name, bad := range map[string]TargetRequest{
		"type":                {Type: "ftp"},
		"s3 secret":           with(s3, func(q *TargetRequest) { q.SecretKey = "k\nendpoint = https://evil" }),
		"s3 secret quote":     with(s3, func(q *TargetRequest) { q.SecretKey = `"k"` }),
		"s3 secret comment":   with(s3, func(q *TargetRequest) { q.SecretKey = "k#x" }),
		"s3 interpolation":    with(s3, func(q *TargetRequest) { q.SecretKey = "%(access_key_id)s" }),
		"s3 path":             with(s3, func(q *TargetRequest) { q.Endpoint = "https://s3.test/bucket" }),
		"s3 http":             with(s3, func(q *TargetRequest) { q.Endpoint = "http://10.0.0.5" }),
		"s3 bucket":           with(s3, func(q *TargetRequest) { q.Bucket = "Bucket" }),
		"prefix":              with(s3, func(q *TargetRequest) { q.Prefix = "a/../b" }),
		"prefix empty part":   with(s3, func(q *TargetRequest) { q.Prefix = "a//b" }),
		"sftp no secret":      with(sftp, func(q *TargetRequest) { q.Password = "" }),
		"sftp host":           with(sftp, func(q *TargetRequest) { q.Host = "nas example" }),
		"sftp host option":    with(sftp, func(q *TargetRequest) { q.Host = "nas\nshell_type = unix" }),
		"sftp port":           with(sftp, func(q *TargetRequest) { q.Port = 70000 }),
		"sftp bad port":       with(sftp, func(q *TargetRequest) { q.Port = -1 }),
		"sftp user":           with(sftp, func(q *TargetRequest) { q.User = "back up" }),
		"sftp password ctl":   with(sftp, func(q *TargetRequest) { q.Password = "pw\nkey_file = /etc/x" }),
		"sftp key":            with(sftp, func(q *TargetRequest) { q.PrivateKey = "not a key" }),
		"sftp key passphrase": with(sftp, func(q *TargetRequest) { q.PrivateKey = testPrivateKey(t, []byte("secret")) }),
		"webdav no password":  with(dav, func(q *TargetRequest) { q.Password = "" }),
		"webdav http":         with(dav, func(q *TargetRequest) { q.Endpoint = "http://dav.example.com/" }),
		"webdav http name":    with(dav, func(q *TargetRequest) { q.Endpoint, q.PrivateNetwork = "http://nas.local/", true }),
		"webdav userinfo":     with(dav, func(q *TargetRequest) { q.Endpoint = "https://u:p@dav.example.com/" }),
		"webdav query":        with(dav, func(q *TargetRequest) { q.Endpoint = "https://dav.example.com/?a=b" }),
		"webdav comment":      with(dav, func(q *TargetRequest) { q.Endpoint = "https://dav.example.com/a;b" }),
		"webdav vendor":       with(dav, func(q *TargetRequest) { q.Vendor = "sharepoint" }),
		"smb public":          with(smb, func(q *TargetRequest) { q.Host = "203.0.113.5" }),
		"smb name":            with(smb, func(q *TargetRequest) { q.Host = "nas.local" }),
		"smb share":           with(smb, func(q *TargetRequest) { q.Share = "a/b" }),
		"smb no share":        with(smb, func(q *TargetRequest) { q.Share = "" }),
		"smb domain":          with(smb, func(q *TargetRequest) { q.Domain = "WORK GROUP" }),
		"smb no password":     with(smb, func(q *TargetRequest) { q.Password = "" }),
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("%s: %+v passed", name, bad)
		}
	}
}

func with(q TargetRequest, f func(*TargetRequest)) TargetRequest {
	f(&q)
	return q
}

func testPrivateKey(t *testing.T, passphrase []byte) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase != nil {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", passphrase)
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(pem.EncodeToMemory(block)))
}
