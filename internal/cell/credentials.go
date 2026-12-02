package cell

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	// CredentialsNamespace holds what people enter for their apps (E-183):
	// the API writes there and never reads, the operator reads and copies
	// into the app's namespace.
	CredentialsNamespace = "cell-credentials"
	// AppCredentialsSecret is the copy in the app's namespace; the cell-
	// prefix keeps it apart from a Secret of the app's own.
	AppCredentialsSecret = "cell-credentials"
)

// CredentialStore names the Secret that holds app's credentials for owner
// ("" for a company app): an app of the same name for someone else never
// finds them.
func CredentialStore(app, owner string) string {
	h := sha256.Sum256([]byte(owner))
	return app + "." + hex.EncodeToString(h[:])[:12]
}
