// Package cell reads the cell configuration written by deploy/bootstrap.sh and
// provides clients that reach the cell the way a user does.
package cell

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

const (
	SystemNamespace = "cell-system"
	// HostPortsConfigMap holds, in "ports", what the cell's machine listens
	// on itself at the cell's address ("tcp/22 udp/5353"), as cmd/hostports
	// last saw it (E-214).
	HostPortsConfigMap = "cell-host-ports"
	// Issuer is the ClusterIssuer every cell certificate comes from.
	Issuer = "cell"
	// AgentGroup gives its members the agent role in the platform API.
	AgentGroup = "cell-agents"
	// AdminGroup gives its members the admin role in the platform API.
	AdminGroup = "cell-admins"
	// AgentPrefix and an Agent's name are the name of the agent's
	// credentials (a Secret) and its Deployment in SystemNamespace (E-97).
	AgentPrefix = "cell-agent-"
	// MetricsURL is the cell's metrics store (E-87); it answers the
	// Prometheus query API.
	MetricsURL = "http://cell-metrics.cell-system.svc.cluster.local:8428"
	// AppToolsPort is the MCP gateway's listener that only the platform
	// API reaches (E-143).
	AppToolsPort = 3001
	// SpeechURL is the speech model in the cell (E-162); only the platform
	// API reaches it. It speaks the OpenAI transcription API.
	SpeechURL = "http://cell-speech.cell-system.svc.cluster.local"
	// TTSAddr is the voice that reads answers aloud (E-210), a Wyoming
	// server; only the platform API reaches it.
	TTSAddr = "cell-tts.cell-system.svc.cluster.local:10200"
	// UserHeader names the person to an app behind the login proxy.
	UserHeader = "X-Auth-Request-Preferred-Username"
	// APIURL is the platform API inside the cell.
	APIURL = "http://cell-api.cell-system.svc.cluster.local"
	// AppContextSecret holds, in key AppContextKey, the key an app that
	// needs.context writes to the context index with (E-239), in the
	// app's namespace.
	AppContextSecret = "cell-context"
	AppContextKey    = "key"
	// TurnSecret in the system namespace holds the secret of each app that
	// needs.turn under the app's name, which the cell's TURN server takes
	// (E-252, E-257); the app gets its own as a copy of the name in its
	// namespace, in key TurnKey.
	TurnSecret = "cell-turn"
	TurnKey    = "secret"
	// TurnPort is the TURN server's port on the cell's address (UDP and
	// TCP), TurnRelayFirst to TurnRelayLast its relay ports (UDP);
	// MeshSTUNPort is the mesh relay's STUN (UDP, E-56).
	TurnPort       = 3478
	TurnRelayFirst = 49152
	TurnRelayLast  = 49407
	MeshSTUNPort   = 41478
)

// AppDocumentsURL is where the app name writes its documents (E-239).
func AppDocumentsURL(name string) string { return APIURL + "/v0/apps/" + name + "/documents" }

// AgentAccount is the account in the identity of the Agent name with UID
// uid (E-97). A later Agent of the name is another account, so nothing the
// earlier one held counts for it.
func AgentAccount(name, uid string) string { return AgentPrefix + name + "." + uid }

// NewsID names the platform's news of a change by its text (E-109): the
// operator records which news it told, the API which news a receipt
// answered.
func NewsID(text string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(text))
	return fmt.Sprintf("%08x", h.Sum32())
}

// AgentOf is the Agent name and UID of an agent's account; ok is false for
// every other username.
func AgentOf(account string) (name, uid string, ok bool) {
	name, uid, ok = strings.Cut(strings.TrimPrefix(account, AgentPrefix), ".")
	return name, uid, ok && name != "" && uid != "" && account == AgentAccount(name, uid)
}

// CannotGoOn says why no agent could go on in task t after a reply, or
// "": the task was not worked on by an agent, or its agent is
// gone, being deleted, made again (another UID) or no longer takes such
// tasks. A person's reply (E-99) and the platform's news (E-109) both
// need an agent that goes on.
func CannotGoOn(ctx context.Context, c client.Reader, t *cellv1.Task) (string, error) {
	name, uid, ok := AgentOf(t.Status.Assignee)
	if !ok {
		return fmt.Sprintf("task %s was not worked on by an agent", t.Name), nil
	}
	var a cellv1.Agent
	err := c.Get(ctx, client.ObjectKey{Name: name}, &a)
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if err != nil || string(a.UID) != uid || !a.DeletionTimestamp.IsZero() || !a.Spec.Takes(t.Spec.Kind, t.Spec.App) {
		return fmt.Sprintf("agent %s that worked on task %s is gone or no longer takes it", name, t.Name), nil
	}
	return "", nil
}

// Config is the cell-system/cell-config ConfigMap.
type Config struct {
	Domain  string
	TLS     string // selfsigned | acme
	Storage string // local-path | longhorn
	// Address is the cell's address on its network, where app ports open
	// (E-214); empty on a local cell, whose apps are reached inside it only.
	Address string
	// PublicAddress is where devices reach Address: the same, or the
	// router's address in front of it (1:1 NAT).
	PublicAddress string
}

func LoadConfig(ctx context.Context, c client.Reader) (Config, error) {
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: "cell-config"}, &cm); err != nil {
		return Config{}, fmt.Errorf("read cell config: %w", err)
	}
	cfg := Config{Domain: cm.Data["domain"], TLS: cm.Data["tls"], Storage: cm.Data["storage"], Address: cm.Data["address"], PublicAddress: cm.Data["publicAddress"]}
	if cfg.PublicAddress == "" {
		cfg.PublicAddress = cfg.Address
	}
	if cfg.Domain == "" {
		return Config{}, fmt.Errorf("cell config has no domain")
	}
	return cfg, nil
}

// Host returns the full hostname of a subdomain in this cell.
func (c Config) Host(subdomain string) string { return subdomain + "." + c.Domain }

// DomainProblem says why this cell cannot serve name as an app's own
// domain (E-330); "" when it can. A name under the cell's domain is a
// subdomain, reserved like one; the cell's own apex is free. Only a cell
// with certificates from Let's Encrypt over HTTP gets one for any name
// (O-50).
func (c Config) DomainProblem(name string) string {
	switch {
	case strings.HasSuffix(name, "."+c.Domain):
		return name + " is a name of the cell's domain: give the app that subdomain instead"
	case c.TLS != "acme":
		return "own domains need a cell with certificates from Let's Encrypt; this one has " + map[string]string{"selfsigned": "self-signed ones", "names": "them through the naming service"}[c.TLS]
	case c.PublicAddress == "":
		return "own domains need a cell with a public address"
	}
	return ""
}

// DomainRecord is the record that points name at the cell: A or AAAA to
// its public address.
func (c Config) DomainRecord(name string) *cellv1.DNSRecord {
	r := &cellv1.DNSRecord{Type: "A", Name: name, Value: c.PublicAddress}
	if strings.Contains(c.PublicAddress, ":") {
		r.Type = "AAAA"
	}
	return r
}

// LoadCA returns the cell root CA (PEM) for self-signed cells, nil otherwise.
func LoadCA(ctx context.Context, c client.Reader, cfg Config) ([]byte, error) {
	if cfg.TLS != "selfsigned" {
		return nil, nil
	}
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cert-manager", Name: "cell-ca"}, &s); err != nil {
		return nil, fmt.Errorf("read cell CA: %w", err)
	}
	return s.Data["ca.crt"], nil
}

// HTTPClient trusts the system roots for every host and the cell CA only for
// hosts in domain. *.localhost goes to the loopback address (RFC 6761), so it
// works against a local cell without any DNS setup.
func HTTPClient(domain string, caPEM []byte) (*http.Client, error) {
	system, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("system cert pool: %w", err)
	}
	tlsCfg := &tls.Config{RootCAs: system, MinVersion: tls.VersionTLS12}
	if len(caPEM) > 0 {
		cellRoots := x509.NewCertPool()
		if !cellRoots.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("cell CA is not valid PEM")
		}
		// Standard verification is replaced, not skipped: VerifyConnection
		// checks the chain against the roots that belong to the host.
		tlsCfg.InsecureSkipVerify = true
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return fmt.Errorf("tls: no server certificate")
			}
			if cs.ServerName == "" {
				return fmt.Errorf("tls: refusing connection without server name (IP address?)")
			}
			roots := system
			if InDomain(cs.ServerName, domain) {
				roots = cellRoots
			}
			opts := x509.VerifyOptions{DNSName: cs.ServerName, Roots: roots, Intermediates: x509.NewCertPool()}
			for _, c := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		}
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && InDomain(host, "localhost") {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}, nil
}

// InDomain reports whether host is domain or one of its subdomains.
func InDomain(host, domain string) bool {
	host, domain = strings.ToLower(strings.TrimSuffix(host, ".")), strings.ToLower(domain)
	return host == domain || strings.HasSuffix(host, "."+domain)
}
