package cell

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Plain http only to a private address, asked for on purpose; the
// installer runs the same cases (deploy/lib_test.sh).
func TestCheckBackupEndpoint(t *testing.T) {
	raw, err := os.ReadFile("testdata/endpoints.txt")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		n++
		err := CheckBackupEndpoint(f[0], f[1] == "true")
		if got := map[bool]string{true: "ok", false: "refused"}[err == nil]; got != f[2] {
			t.Errorf("%s private=%s: %s (%v), want %s", f[0], f[1], got, err, f[2])
		}
	}
	if n < 20 {
		t.Fatalf("only %d cases read", n)
	}
	// The endpoint goes into rclone.conf: a line break must not pass.
	if CheckBackupEndpoint("https://s3.example.com\nendpoint = http://203.0.113.5", false) == nil {
		t.Error("an endpoint with a line break passed")
	}
}

// What the cell tells about each kind of target, as bootstrap or the
// operator wrote it, and never a secret.
func TestDescribeBackupTarget(t *testing.T) {
	data := func(kv ...string) map[string][]byte {
		m := map[string][]byte{"password": []byte("pw"), "gatewayKey": []byte("gk")}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = []byte(kv[i+1])
		}
		return m
	}
	s3 := TargetRequest{Endpoint: "https://fsn1.your-objectstorage.com", Region: "fsn1", Bucket: "bucket", AccessKey: "AKID", SecretKey: "s3cr3t/key+"}
	if err := s3.Check(); err != nil {
		t.Fatal(err)
	}
	got := DescribeBackupTarget(data("rclone.conf", s3.Conf(), "root", "bucket/cell.example", "prefix", "cell.example"))
	want := BackupTarget{Configured: true, Kind: "s3", Where: "https://fsn1.your-objectstorage.com/bucket/cell.example",
		Endpoint: "https://fsn1.your-objectstorage.com", Region: "fsn1", Bucket: "bucket", Prefix: "cell.example", AccessKey: "AKID"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("s3: %+v", got)
	}
	if none := DescribeBackupTarget(data("rclone.conf", "", "root", "", "prefix", "cell.example")); !reflect.DeepEqual(none, BackupTarget{Prefix: "cell.example"}) {
		t.Errorf("none: %+v", none)
	}
	local := DescribeBackupTarget(data("rclone.conf", "[target]\ntype = local\n", "root", "/backup/cell.example",
		"localVolume", `hostPath: {path: "/mnt/nas", type: DirectoryOrCreate}`))
	if local.Kind != "local" || local.Where != "/mnt/nas/cell.example on the first machine" {
		t.Errorf("local: %+v", local)
	}
	other := DescribeBackupTarget(data("rclone.conf", "[other]\ntype = s3\n# type = s3\n[target]\ntype = ftp\nhost = nas\npass = x\n", "root", "backups/cell.example"))
	if other.Kind != "other" || other.Where != "ftp remote, backups/cell.example" || other.Endpoint != "" {
		t.Errorf("other: %+v", other)
	}

	key := testHostKey(t)
	sftp := TargetRequest{Type: TargetSFTP, Host: "u1.your-storagebox.de", Port: 23, User: "u1", Password: "pw secret"}
	got = DescribeBackupTarget(data("rclone.conf", sftp.Conf(), "root", "cell.example", "prefix", "cell.example",
		"knownHosts", knownhosts.Line([]string{"u1.your-storagebox.de:23"}, key)+"\n"))
	want = BackupTarget{Configured: true, Kind: "sftp", Where: "sftp://u1.your-storagebox.de:23/cell.example", Host: "u1.your-storagebox.de", Port: 23,
		User: "u1", Prefix: "cell.example", HostKeys: []string{"ssh-ed25519 " + ssh.FingerprintSHA256(key)}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sftp: %+v", got)
	}
	dav := TargetRequest{Type: TargetWebDAV, Endpoint: "https://cloud.example.com/remote.php/dav/files/backup/", Vendor: "nextcloud", User: "backup", Password: "pw"}
	got = DescribeBackupTarget(data("rclone.conf", dav.Conf(), "root", "cell.example"))
	if got.Kind != "webdav" || got.Where != "https://cloud.example.com/remote.php/dav/files/backup/cell.example" || got.Vendor != "nextcloud" || got.User != "backup" {
		t.Errorf("webdav: %+v", got)
	}
	smb := TargetRequest{Type: TargetSMB, Host: "192.168.1.5", Port: 445, User: "backup", Password: "pw", Share: "backups", Domain: "WORKGROUP"}
	got = DescribeBackupTarget(data("rclone.conf", smb.Conf(), "root", "backups/cell.example"))
	if got.Kind != "smb" || got.Where != "smb://192.168.1.5:445/backups/cell.example" || got.Share != "backups" || got.Domain != "WORKGROUP" {
		t.Errorf("smb: %+v", got)
	}
	// A conf the installer wrote by hand may carry a password in its URL.
	byHand := DescribeBackupTarget(data("rclone.conf", "[target]\ntype = webdav\nurl = https://backup:pw@cloud.example.com/dav/?token=pw#pw\n", "root", "cell.example"))
	if byHand.Endpoint != "https://cloud.example.com/dav/" || byHand.Where != "https://cloud.example.com/dav/cell.example" {
		t.Errorf("webdav by hand: %+v", byHand)
	}
	s3ByHand := DescribeBackupTarget(data("rclone.conf", "[target]\ntype = s3\nendpoint = https://AKID:pw@s3.example.com\n", "root", "bucket"))
	if s3ByHand.Endpoint != "https://s3.example.com" || s3ByHand.Where != "https://s3.example.com/bucket" {
		t.Errorf("s3 by hand: %+v", s3ByHand)
	}
	for _, d := range []BackupTarget{got, DescribeBackupTarget(data("rclone.conf", sftp.Conf())), byHand, s3ByHand} {
		if raw, _ := json.Marshal(d); strings.Contains(string(raw), "pw") || strings.Contains(string(raw), Obscure("pw")) {
			t.Errorf("a password in %s", raw)
		}
	}
}

func testHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
