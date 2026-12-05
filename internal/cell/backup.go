package cell

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The backup target (E-47). Bootstrap or the operator writes it into Secret
// BackupTargetSecret, which only the backup gateway mounts. An admin asks
// for a new one through the API (Secret BackupTargetRequest); the operator
// checks it and tells what the target is, without its secrets, in
// ConfigMap BackupTargetStatus (key BackupTargetStatusKey), which the API
// serves. The API never reads BackupTargetSecret.
const (
	BackupTargetSecret    = "backup-target"
	BackupTargetRequest   = "backup-target-request"
	BackupTargetStatus    = "backup-target-status"
	BackupTargetStatusKey = "target.json"
	// The UID of the request the check in BackupTargetStatusKey answers:
	// whoever asked (the installer does) tells its own result by it.
	BackupTargetStatusRequestKey = "request"

	CheckRunning = "checking"
	CheckPassed  = "passed"
	CheckFailed  = "failed"
	// CheckSwitching starts the message of a running check whose target
	// passed and waits to switch: it fails no more.
	CheckSwitching = "the check passed; "

	// DefaultRegion is what bootstrap sets when none is given; S3 clients
	// want one, most providers take any.
	DefaultRegion = "us-east-1"
)

// How long backups are kept (E-174): ConfigMap BackupSettings, key
// RetentionKey, in days; the API writes it, the operator reads it. At
// least a week, the longest schedule, so a weekly app always has one; at
// most a year, which bounds the Backups an hourly app piles up.
const (
	BackupSettings   = "backup-settings"
	RetentionKey     = "retentionDays"
	RetentionDefault = 30
	RetentionMin     = 7
	RetentionMax     = 365
)

// How many of an app's newest completed backups stay however old (E-268):
// key KeepCopiesKey of ConfigMap BackupSettings. One at least: the newest
// completed backup may be all an app has while newer ones fail.
const (
	KeepCopiesKey     = "keepCopies"
	KeepCopiesDefault = 3
	KeepCopiesMin     = 1
	KeepCopiesMax     = 100
)

// RetentionDays is the cell's retention in days: RetentionDefault when
// none is set. A value out of bounds fails: pruning must not guess.
func RetentionDays(ctx context.Context, c client.Reader) (int, error) {
	return backupSetting(ctx, c, RetentionKey, RetentionDefault, RetentionMin, RetentionMax)
}

// KeepCopies is how many of each app's newest completed backups the cell
// keeps however old: KeepCopiesDefault when none is set.
func KeepCopies(ctx context.Context, c client.Reader) (int, error) {
	return backupSetting(ctx, c, KeepCopiesKey, KeepCopiesDefault, KeepCopiesMin, KeepCopiesMax)
}

func backupSetting(ctx context.Context, c client.Reader, key string, def, lo, hi int) (int, error) {
	var cm corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: BackupSettings}, &cm)
	if apierrors.IsNotFound(err) || err == nil && cm.Data[key] == "" {
		return def, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(cm.Data[key])
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("ConfigMap %s: %s is %q, not a number from %d to %d", BackupSettings, key, cm.Data[key], lo, hi)
	}
	return n, nil
}

// BackupTarget is what the cell tells about its backup target.
type BackupTarget struct {
	Configured bool   `json:"configured"`
	Kind       string `json:"kind,omitempty"`     // s3 | sftp | webdav | smb
	Where      string `json:"where,omitempty"`    // for people
	Endpoint   string `json:"endpoint,omitempty"` // S3, or WebDAV's URL
	Region     string `json:"region,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Host       string `json:"host,omitempty"` // SFTP, SMB
	Port       int    `json:"port,omitempty"`
	User       string `json:"user,omitempty"` // SFTP, WebDAV, SMB
	Share      string `json:"share,omitempty"`
	Domain     string `json:"domain,omitempty"`
	Vendor     string `json:"vendor,omitempty"`
	// HostKeys are the SSH host keys the cell trusts, as type and SHA256
	// fingerprint: the ones it read at the check (E-121).
	HostKeys []string `json:"hostKeys,omitempty"`
	// Prefix is the path in the target, also without one (the default for
	// the next).
	Prefix    string       `json:"prefix,omitempty"`
	AccessKey string       `json:"accessKey,omitempty"`
	Check     *BackupCheck `json:"check,omitempty"`
	// Recheck is the last check of the target in use, every hour and after
	// a new one passed (E-262); while one runs, the one before.
	Recheck *BackupCheck `json:"recheck,omitempty"`
}

// BackupCheck is the last check of a target an admin asked for.
type BackupCheck struct {
	State   string `json:"state"` // CheckRunning | CheckPassed | CheckFailed
	Message string `json:"message,omitempty"`
	// Target is where the checked target points, also when it failed.
	Target string `json:"target"`
	// At: asked at while checking, ended at afterwards.
	At time.Time `json:"at"`
	By string    `json:"by"`
}

// DescribeBackupTarget tells what Secret BackupTargetSecret holds. A target
// is configured iff its rclone.conf is not empty. Secrets stay out.
func DescribeBackupTarget(data map[string][]byte) BackupTarget {
	raw := string(data["rclone.conf"])
	root := string(data["root"])
	t := BackupTarget{Prefix: string(data["prefix"])}
	if strings.TrimSpace(raw) == "" {
		return t
	}
	conf := rcloneSection(raw, "target")
	t.Configured = true
	switch typ := conf["type"]; typ {
	case TargetS3:
		t.Kind, t.Endpoint, t.Region, t.AccessKey = typ, publicURL(conf["endpoint"]), conf["region"], conf["access_key_id"]
		t.Bucket, _, _ = strings.Cut(root, "/")
		t.Where = strings.TrimSuffix(t.Endpoint, "/") + "/" + root
	case TargetSFTP, TargetWebDAV, TargetSMB:
		t.Kind, t.Endpoint, t.Host, t.User, t.Domain, t.Vendor = typ, publicURL(conf["url"]), conf["host"], conf["user"], conf["domain"], conf["vendor"]
		t.Port, _ = strconv.Atoi(conf["port"])
		if typ == TargetSMB {
			t.Share, _, _ = strings.Cut(root, "/")
		}
		t.Where = TargetRequest{Type: typ, Endpoint: t.Endpoint, Host: t.Host, Port: t.Port}.Where(root)
		t.HostKeys = hostKeys(data["knownHosts"])
	}
	return t
}

// publicURL is a target's URL without user info, query or fragment: a
// conf the installer wrote may hold a password there, and viewers read the
// status. A URL that does not parse is left out.
func publicURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// privateNetworks are the only places a backup target may be reached over
// plain HTTP, and only when asked for on purpose (E-68): RFC 1918,
// loopback, link-local, CGNAT and IPv6 unique local addresses.
var privateNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("fc00::/7"),
}

// CheckBackupEndpoint lets an S3 endpoint through if it is https, or http
// with privateNetwork set and an address of a private network as its host.
// A host name never passes over http: what it resolves to is not known
// here and can change. The installer has the same rule (deploy/lib.sh,
// backup_endpoint_ok); both test testdata/endpoints.txt.
func CheckBackupEndpoint(endpoint string, privateNetwork bool) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("endpoint: not a URL")
	}
	switch {
	case u.Scheme == "https":
		return nil
	case u.Scheme != "http":
		return fmt.Errorf("endpoint: an https URL")
	case !privateNetwork:
		return fmt.Errorf("endpoint: https only; plain http only on a private network, asked for on purpose")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err == nil && privateAddr(ip) {
		return nil
	}
	return fmt.Errorf("endpoint: plain http only to an address of a private network (10/8, 172.16/12, 192.168/16, loopback, link-local, 100.64/10, fc00::/7), not to a host name")
}

// privateAddr tells whether ip, without a zone, is in privateNetworks.
func privateAddr(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	for _, n := range privateNetworks {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// rcloneSection reads the options of one section of an rclone.conf.
func rcloneSection(conf, name string) map[string]string {
	out := map[string]string{}
	in := false
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#"), strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			in = line == "["+name+"]"
		case in:
			if k, v, ok := strings.Cut(line, "="); ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return out
}
