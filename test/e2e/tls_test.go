//go:build e2e

package e2e

import (
	"crypto/tls"
	"testing"
)

// Security: every https host of the cell agrees on the hybrid post-quantum
// key exchange with a client that offers it, as current browsers do (E-249).
// Traefik and our Go services get it from Go's default curves; a TLSOption
// with curvePreferences or an old Go build would quietly turn it off.
func TestPostQuantumKeyExchange(t *testing.T) {
	tc := newTestCell(t)
	for _, sub := range []string{"api", "auth", "console", "mcp", "mesh", "models"} {
		resp, err := tc.hc.Get("https://" + tc.cfg.Host(sub) + "/")
		if err != nil {
			t.Errorf("%s: %v", sub, err)
			continue
		}
		resp.Body.Close()
		if got := resp.TLS.CurveID; got != tls.X25519MLKEM768 {
			t.Errorf("%s: key exchange %s, want %s", sub, got, tls.X25519MLKEM768)
		}
	}
}
