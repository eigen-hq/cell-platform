package cell

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// The kinds of backup target an admin can set (E-121). Each is an rclone
// backend; the gateway serves it to the apps over S3 whatever it is.
const (
	TargetS3     = "s3"
	TargetSFTP   = "sftp"
	TargetWebDAV = "webdav"
	TargetSMB    = "smb"
)

// Where the gateway and the check Job see an SFTP target's files: the host
// keys the operator read and the private key. rclone.conf names them.
const (
	KnownHostsFile = "/ssh/known_hosts"
	SSHKeyFile     = "/ssh/key"
)

var defaultPort = map[string]int{TargetSFTP: 22, TargetSMB: 445}

// TargetRequest is a backup target an admin asks for. The API takes it as
// JSON; Secret BackupTargetRequest holds it, one key per field (Data,
// RequestFrom). The installer writes S3 fields only, without a type.
// Its values end up in rclone.conf, the gateway's auth proxy and a shell,
// so only plain ones pass Check; passwords go in obscured.
type TargetRequest struct {
	Type string `json:"type,omitempty"` // TargetS3 (default) | TargetSFTP | TargetWebDAV | TargetSMB
	// S3. Endpoint is also WebDAV's URL.
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	AccessKey string `json:"accessKey,omitempty"`
	SecretKey string `json:"secretKey,omitempty"`
	// SFTP and SMB.
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// SFTP, WebDAV and SMB.
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	// SFTP: an OpenSSH or PEM private key without a passphrase.
	PrivateKey string `json:"privateKey,omitempty"`
	// SMB.
	Share  string `json:"share,omitempty"`
	Domain string `json:"domain,omitempty"`
	// WebDAV: nextcloud, owncloud or other.
	Vendor string `json:"vendor,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	// PrivateNetwork lets plain http through, to an address of a private
	// network only (E-68).
	PrivateNetwork bool `json:"privateNetwork,omitempty"`
}

var (
	bucketName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	pathPart    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	credentials = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`) // printable, no spaces
	userName    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@+-]{0,63}$`)
	hostName    = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	domainName  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// configSyntax holds what rclone's config parser reads as more than the
// value itself: quotes it strips, %(name)s it fills in, comments.
const configSyntax = "\"'`%\\#;"

// Check refuses a request that is incomplete or holds what does not
// belong in rclone.conf, and fills in defaults (type, region, port,
// vendor). The API and the operator both run it.
func (q *TargetRequest) Check() error {
	if q.Type == "" {
		q.Type = TargetS3
	}
	if q.Port == 0 {
		q.Port = defaultPort[q.Type]
	}
	var err error
	switch q.Type {
	case TargetS3:
		err = q.checkS3()
	case TargetSFTP:
		err = q.checkSFTP()
	case TargetWebDAV:
		err = q.checkWebDAV()
	case TargetSMB:
		err = q.checkSMB()
	default:
		return fmt.Errorf("type: s3, sftp, webdav or smb")
	}
	if err != nil {
		return err
	}
	if q.Prefix != "" {
		if err := checkPath(q.Prefix); err != nil || len(q.Prefix) > 200 {
			return fmt.Errorf("prefix: at most 200 characters of letters, digits, . _ - and /, without empty parts or .. (such as backups/cell)")
		}
	}
	return nil
}

func (q *TargetRequest) checkS3() error {
	if err := checkURL(q.Endpoint, false, q.PrivateNetwork); err != nil {
		return err
	}
	q.Endpoint = strings.TrimSuffix(q.Endpoint, "/")
	if q.Region == "" {
		q.Region = DefaultRegion
	}
	if !regionName.MatchString(q.Region) {
		return fmt.Errorf("region: lowercase letters, digits and -, such as fsn1")
	}
	if !bucketName.MatchString(q.Bucket) || strings.Contains(q.Bucket, "..") {
		return fmt.Errorf("bucket: 3 to 63 lowercase letters, digits, . and -")
	}
	if !credentials.MatchString(q.AccessKey) || !credentials.MatchString(q.SecretKey) ||
		strings.ContainsAny(q.AccessKey+q.SecretKey, configSyntax) {
		return fmt.Errorf("accessKey and secretKey: 1 to 256 printable characters without spaces or any of %s", configSyntax)
	}
	return nil
}

func (q *TargetRequest) checkSFTP() error {
	if err := checkHost(q.Host); err != nil {
		return err
	}
	if err := q.checkLogin(); err != nil {
		return err
	}
	if q.Password == "" && q.PrivateKey == "" {
		return fmt.Errorf("password or privateKey: SFTP needs one of them")
	}
	if q.PrivateKey == "" {
		return nil
	}
	if len(q.PrivateKey) > 16<<10 {
		return fmt.Errorf("privateKey: at most 16 KiB")
	}
	_, err := ssh.ParsePrivateKey([]byte(q.PrivateKey))
	var protected *ssh.PassphraseMissingError
	switch {
	case errors.As(err, &protected):
		return fmt.Errorf("privateKey: a key without a passphrase; nobody is there to type it")
	case err != nil:
		return fmt.Errorf("privateKey: an OpenSSH or PEM private key (the whole file)")
	}
	return nil
}

func (q *TargetRequest) checkWebDAV() error {
	if err := checkURL(q.Endpoint, true, q.PrivateNetwork); err != nil {
		return err
	}
	if q.Vendor == "" {
		q.Vendor = "other"
	}
	if q.Vendor != "nextcloud" && q.Vendor != "owncloud" && q.Vendor != "other" {
		return fmt.Errorf("vendor: nextcloud, owncloud or other")
	}
	if q.Password == "" {
		return fmt.Errorf("password: WebDAV needs one")
	}
	return q.checkLogin()
}

// SMB carries the files in the clear unless both sides turn on encryption,
// and its port is no place for the internet: a private address only, as
// plain http (E-68).
func (q *TargetRequest) checkSMB() error {
	ip, err := netip.ParseAddr(q.Host)
	if err != nil || !privateAddr(ip) {
		return fmt.Errorf("host: SMB only to an IP address of a private network (10/8, 172.16/12, 192.168/16, loopback, link-local, 100.64/10, fc00::/7)")
	}
	if q.Password == "" {
		return fmt.Errorf("password: SMB needs one")
	}
	if err := q.checkLogin(); err != nil {
		return err
	}
	if q.Domain != "" && !domainName.MatchString(q.Domain) {
		return fmt.Errorf("domain: letters, digits, . _ and -, such as WORKGROUP")
	}
	if len(q.Share) > 80 || !pathPart.MatchString(q.Share) || q.Share == "." || q.Share == ".." {
		return fmt.Errorf("share: the name of the share, letters, digits, . _ and -")
	}
	return nil
}

// checkLogin checks the user and the password of a login, and the port
// where there is one. rclone.conf holds the password obscured, so any
// character but control characters may be in it.
func (q *TargetRequest) checkLogin() error {
	if q.Type != TargetWebDAV && (q.Port < 1 || q.Port > 65535) {
		return fmt.Errorf("port: 1 to 65535")
	}
	if !userName.MatchString(q.User) {
		return fmt.Errorf("user: up to 64 letters, digits, . _ @ + and -")
	}
	if q.Password != "" && (utf8.RuneCountInString(q.Password) > 256 || !utf8.ValidString(q.Password) ||
		strings.ContainsFunc(q.Password, func(r rune) bool { return r < ' ' || r == 0x7f })) {
		return fmt.Errorf("password: at most 256 characters, without control characters")
	}
	return nil
}

// checkURL lets an http or https URL through without user, query or
// fragment, and with a path only if path is set; plain http only as
// CheckBackupEndpoint allows it.
func checkURL(raw string, path, privateNetwork bool) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (!path && u.Path != "" && u.Path != "/") ||
		len(raw) > 256 || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r >= 0x7f }) || strings.ContainsAny(raw, configSyntax) {
		if path {
			return fmt.Errorf("endpoint: an https URL without user or query, such as https://cloud.example.com/remote.php/dav/files/backup/")
		}
		return fmt.Errorf("endpoint: an http or https URL with a host only, such as https://fsn1.your-objectstorage.com")
	}
	return CheckBackupEndpoint(raw, privateNetwork)
}

func checkHost(h string) error {
	if ip, err := netip.ParseAddr(h); err == nil && ip.Zone() == "" {
		return nil
	}
	if len(h) > 253 || !hostName.MatchString(h) {
		return fmt.Errorf("host: a host name or IP address, such as u123456.your-storagebox.de")
	}
	return nil
}

func checkPath(p string) error {
	for _, part := range strings.Split(p, "/") {
		if !pathPart.MatchString(part) || part == "." || part == ".." {
			return fmt.Errorf("bad path part %q", part)
		}
	}
	return nil
}

// Root is where in the target the cell's backups go, below prefix.
func (q TargetRequest) Root(prefix string) string {
	base := ""
	switch q.Type {
	case TargetS3, "":
		base = q.Bucket
	case TargetSMB:
		base = q.Share
	}
	return strings.Trim(base+"/"+prefix, "/")
}

// Where tells people where root of the target is, without user or secret.
func (q TargetRequest) Where(root string) string {
	switch q.Type {
	case TargetSFTP, TargetSMB:
		return q.Type + "://" + net.JoinHostPort(q.Host, strconv.Itoa(q.Port)) + "/" + root
	}
	// The operator shows it also for a request that failed Check.
	return strings.TrimSuffix(publicURL(q.Endpoint), "/") + "/" + root
}

// Conf is the target's rclone.conf, for a request that passed Check. The
// same request gives the same bytes, so a repeated reconcile changes
// nothing.
func (q TargetRequest) Conf() string {
	opts := []string{"type = " + q.Type}
	switch q.Type {
	case TargetSFTP:
		opts = append(opts, "host = "+q.Host, "user = "+q.User, "port = "+strconv.Itoa(q.Port))
		if q.Password != "" {
			opts = append(opts, "pass = "+Obscure(q.Password))
		}
		if q.PrivateKey != "" {
			opts = append(opts, "key_file = "+SSHKeyFile)
		}
		// Only the host keys the operator read. No remote shell: rclone
		// would probe for one and for checksum commands and keep what it
		// found in its (read-only) conf, so the check and the gateway could
		// differ.
		opts = append(opts, "known_hosts_file = "+KnownHostsFile, "shell_type = none")
	case TargetWebDAV:
		opts = append(opts, "url = "+q.Endpoint, "vendor = "+q.Vendor, "user = "+q.User, "pass = "+Obscure(q.Password))
	case TargetSMB:
		opts = append(opts, "host = "+q.Host, "user = "+q.User, "port = "+strconv.Itoa(q.Port), "pass = "+Obscure(q.Password))
		if q.Domain != "" {
			opts = append(opts, "domain = "+q.Domain)
		}
	default:
		// Byte for byte bootstrap's (no final line break), so that a rerun
		// of it changes nothing.
		opts = append(opts, "provider = Other", "endpoint = "+q.Endpoint, "access_key_id = "+q.AccessKey,
			"secret_access_key = "+q.SecretKey, "region = "+q.Region, "directory_markers = true")
	}
	return "[target]\n" + strings.Join(opts, "\n")
}

// Data is the request as Secret BackupTargetRequest holds it.
func (q TargetRequest) Data() map[string]string {
	port := ""
	if q.Port != 0 {
		port = strconv.Itoa(q.Port)
	}
	return map[string]string{
		"type": q.Type, "endpoint": q.Endpoint, "region": q.Region, "bucket": q.Bucket, "accessKey": q.AccessKey, "secretKey": q.SecretKey,
		"host": q.Host, "port": port, "user": q.User, "password": q.Password, "privateKey": q.PrivateKey,
		"share": q.Share, "domain": q.Domain, "vendor": q.Vendor, "prefix": q.Prefix, "privateNetwork": strconv.FormatBool(q.PrivateNetwork),
	}
}

// RequestFrom reads a request from Secret BackupTargetRequest, whoever
// wrote it; Check comes next.
func RequestFrom(data map[string][]byte) TargetRequest {
	d := func(k string) string { return string(data[k]) }
	q := TargetRequest{
		Type: d("type"), Endpoint: d("endpoint"), Region: d("region"), Bucket: d("bucket"), AccessKey: d("accessKey"), SecretKey: d("secretKey"),
		Host: d("host"), User: d("user"), Password: d("password"), PrivateKey: d("privateKey"),
		Share: d("share"), Domain: d("domain"), Vendor: d("vendor"), Prefix: d("prefix"), PrivateNetwork: d("privateNetwork") == "true",
	}
	if p := d("port"); p != "" {
		var err error
		if q.Port, err = strconv.Atoi(p); err != nil {
			q.Port = -1 // Check refuses it
		}
	}
	return q
}

// obscureKey is rclone's (fs/config/obscure, rclone 1.76.0).
var obscureKey = []byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d, 0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb, 0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

// Obscure is rclone's obscure, the form rclone.conf holds passwords in.
// Anyone with rclone reads them back, so it hides nothing: the conf stays
// a Secret. The IV comes from the value instead of chance, so the same
// request always gives the same conf; rclone takes any IV.
func Obscure(s string) string {
	h := sha256.Sum256([]byte("cell-obscure:" + s))
	return obscure(s, h[:aes.BlockSize])
}

func obscure(s string, iv []byte) string {
	block, err := aes.NewCipher(obscureKey)
	if err != nil {
		panic(err) // a fixed key of a valid size
	}
	out := make([]byte, aes.BlockSize+len(s))
	copy(out, iv)
	cipher.NewCTR(block, iv).XORKeyStream(out[aes.BlockSize:], []byte(s))
	return base64.RawURLEncoding.EncodeToString(out)
}

// Reveal reads back what Obscure wrote; "" for what it did not.
func Reveal(s string) string {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) < aes.BlockSize {
		return ""
	}
	block, err := aes.NewCipher(obscureKey)
	if err != nil {
		panic(err) // a fixed key of a valid size
	}
	out := make([]byte, len(raw)-aes.BlockSize)
	cipher.NewCTR(block, raw[:aes.BlockSize]).XORKeyStream(out, raw[aes.BlockSize:])
	return string(out)
}

// hostKeys tells the SSH host keys in a known_hosts file as type and
// SHA256 fingerprint, the form providers publish them in.
func hostKeys(raw []byte) []string {
	var out []string
	for len(raw) > 0 {
		_, _, key, _, rest, err := ssh.ParseKnownHosts(raw)
		if err != nil {
			break // io.EOF past the last key
		}
		out = append(out, key.Type()+" "+ssh.FingerprintSHA256(key))
		raw = rest
	}
	return out
}
