package deploy

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// docs returns the documents of a manifest in base/ of the given kind, with
// placeholders filled in.
func docs(t *testing.T, file, kind string) []string {
	t.Helper()
	rendered := os.Expand(read(t, "base/"+file), func(string) string { return "x" })
	var out []string
	for doc := range strings.SplitSeq(rendered, "\n---\n") {
		var meta struct{ Kind string }
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if meta.Kind == kind {
			out = append(out, doc)
		}
	}
	return out
}

func deployments(t *testing.T, file string) []appsv1.Deployment {
	t.Helper()
	var out []appsv1.Deployment
	for _, doc := range docs(t, file, "Deployment") {
		var d appsv1.Deployment
		if err := yaml.UnmarshalStrict([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		t.Fatalf("%s: no Deployment", file)
	}
	return out
}

func platformToken(t *testing.T, where string, env []corev1.EnvVar, name string) {
	t.Helper()
	for _, e := range env {
		if e.Name != name {
			continue
		}
		if r := e.ValueFrom; r == nil || r.SecretKeyRef == nil || r.SecretKeyRef.Name != "identity-platform" || r.SecretKeyRef.Key != "token" {
			t.Errorf("%s: %s is not identity-platform/token: %+v", where, name, e)
		}
		return
	}
	t.Errorf("%s: no %s", where, name)
}

// Operator and API sign in to Keycloak as client cell-platform with the
// secret the installer creates; Keycloak's realm import sets that client's
// secret from the same Secret (E-235).
func TestPlatformClientSecret(t *testing.T) {
	for _, f := range []string{"api.yaml", "operator.yaml"} {
		for _, d := range deployments(t, f) {
			for _, c := range d.Spec.Template.Spec.Containers {
				platformToken(t, f+" "+c.Name, c.Env, "CELL_PLATFORM_SECRET")
			}
		}
	}
	for _, d := range deployments(t, "identity.yaml") {
		platformToken(t, "keycloak", d.Spec.Template.Spec.Containers[0].Env, "cell_platform_token")
	}
	if !strings.Contains(read(t, "bootstrap.sh"), "\nensure_secret cell-system identity-platform Opaque token=\"$(rand)\"\n") {
		t.Error("bootstrap.sh does not create Secret identity-platform")
	}
}

// The realm the cell starts with: the platform's client takes its secret
// from the pod, and the first admin must replace the password the installer
// shows once.
func TestRealm(t *testing.T) {
	var realm struct {
		Realm   string
		Clients []struct {
			ClientID               string
			Secret                 string
			ServiceAccountsEnabled bool
		}
		Users []struct {
			Username    string
			Credentials []struct {
				Value     string
				Temporary bool
			}
		}
	}
	for _, doc := range docs(t, "identity.yaml", "ConfigMap") {
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
			t.Fatal(err)
		}
		if cm.Name == "identity-realm" {
			// docs() filled ${...} with "x"; read the raw file for the values.
			if err := json.Unmarshal([]byte(cm.Data["cell.json"]), &realm); err != nil {
				t.Fatal(err)
			}
		}
	}
	if realm.Realm != "cell" {
		t.Fatalf("realm %q", realm.Realm)
	}
	raw := read(t, "base/identity.yaml")
	found := false
	for _, c := range realm.Clients {
		if c.ClientID == "cell-platform" {
			found = c.ServiceAccountsEnabled && strings.Contains(raw, `"secret": "${cell_platform_token}"`)
		}
	}
	if !found {
		t.Error("no service-account client cell-platform with the secret from the pod")
	}
	for _, u := range realm.Users {
		if u.Username == "admin" {
			if len(u.Credentials) != 1 || !u.Credentials[0].Temporary || !strings.Contains(raw, `"value": "${cell_admin_password}"`) {
				t.Errorf("admin credentials %+v", u.Credentials)
			}
			return
		}
	}
	t.Error("no admin in the realm")
}

// Headscale signs in at the cell's Keycloak realm: with another issuer its
// OIDC discovery fails and the mesh does not start (E-56, E-235).
func TestMeshIssuer(t *testing.T) {
	for _, doc := range docs(t, "mesh.yaml", "ConfigMap") {
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
			t.Fatal(err)
		}
		if cm.Name != "cell-mesh" {
			continue
		}
		var cfg struct{ OIDC struct{ Issuer string } }
		if err := yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &cfg); err != nil {
			t.Fatal(err)
		}
		// docs() filled ${CELL_DOMAIN} with "x".
		if want := keycloak.Issuer("https://auth.x"); cfg.OIDC.Issuer != want {
			t.Errorf("mesh issuer %q, want %q", cfg.OIDC.Issuer, want)
		}
		return
	}
	t.Fatal("no ConfigMap cell-mesh")
}
