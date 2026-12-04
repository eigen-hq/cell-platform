package deploy

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	admv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// loadNamed creates the objects of a manifest in base/ with the given names:
// the real policies and roles, not copies.
func loadNamed(t *testing.T, k client.Client, file string, names ...string) {
	t.Helper()
	raw, err := os.ReadFile("base/" + file)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	// The placeholders render.sh fills in do not matter here.
	rendered := os.Expand(string(raw), func(string) string { return "x" })
	for doc := range strings.SplitSeq(rendered, "\n---\n") {
		var meta struct {
			Kind     string
			Metadata struct{ Name string }
		}
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatal(err)
		}
		var o client.Object
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			o = &admv1.ValidatingAdmissionPolicy{}
		case "ValidatingAdmissionPolicyBinding":
			o = &admv1.ValidatingAdmissionPolicyBinding{}
		case "Role":
			o = &rbacv1.Role{}
		case "RoleBinding":
			o = &rbacv1.RoleBinding{}
		default:
			continue
		}
		for _, n := range names {
			if n == meta.Metadata.Name {
				if err := yaml.UnmarshalStrict([]byte(doc), o); err != nil {
					t.Fatal(err)
				}
				if err := k.Create(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				found++
			}
		}
	}
	if found == 0 {
		t.Fatalf("%s: none of %v", file, names)
	}
}

// apiServer starts a test API server; as is a client of a service account
// in cell-system.
func apiServer(t *testing.T) (admin client.Client, as func(sa string) client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set (make test-pkg PKG=./deploy runs this)")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	admin, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	return admin, func(sa string) client.Client {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:cell-system:" + sa,
			Groups: []string{"system:serviceaccounts", "system:authenticated"}}
		k, err := client.New(c, client.Options{Scheme: scheme.Scheme})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
}

// The API creates and changes in cell-system only the Secrets it names,
// among them the mail passwords to revoke (E-215).
func TestAPISecretPolicy(t *testing.T) {
	admin, as := apiServer(t)
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cell-system"}}); err != nil {
		t.Fatal(err)
	}
	loadNamed(t, admin, "api.yaml", "cell-api-backup-target", "cell-api-models")
	api := as("cell-api")
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cell-system"}, Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{cell.MailRevokeNames: []byte(`["bob"]`)}}
	}
	deadline := time.Now().Add(30 * time.Second)
	for err := api.Create(ctx, secret("cell-mail-other"), client.DryRunAll); err == nil || !strings.Contains(err.Error(), "cell-api-backup-target"); err = api.Create(ctx, secret("cell-mail-other"), client.DryRunAll) {
		if time.Now().After(deadline) {
			t.Fatalf("the API creates another secret in cell-system: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	revoke := secret("cell-mail-revoke")
	if err := api.Create(ctx, revoke); err != nil {
		t.Fatalf("the API creates the mail passwords to revoke: %v", err)
	}
	revoke.Data = nil
	if err := api.Update(ctx, revoke); err != nil {
		t.Errorf("the API empties the mail passwords to revoke: %v", err)
	}
	other := secret("cell-mail-admin")
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	other.Data = nil
	if err := api.Update(ctx, other); err == nil {
		t.Error("the API changes the mail server's admin")
	}
}

// The own mail server's gate reads the mail passwords to revoke and no
// other Secret, and changes nothing (E-215). A Secret that is gone is
// NotFound, not forbidden: only that opens the server.
func TestMailGatePolicy(t *testing.T) {
	admin, as := apiServer(t)
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cell-system"}}); err != nil {
		t.Fatal(err)
	}
	loadNamed(t, admin, "mail.yaml", "mail-gate")
	revoke := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cell.MailRevoke, Namespace: "cell-system"},
		Data: map[string][]byte{cell.MailRevokeNames: []byte(`["bob"]`)}}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cell-mail-admin", Namespace: "cell-system"},
		Data: map[string][]byte{"password": []byte("x")}}
	for _, s := range []client.Object{revoke, other} {
		if err := admin.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	mail := as("mail")
	read := func(name string) (*corev1.Secret, error) {
		var s corev1.Secret
		return &s, mail.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: name}, &s)
	}
	deadline := time.Now().Add(30 * time.Second)
	for _, err := read(cell.MailRevoke); err != nil; _, err = read(cell.MailRevoke) {
		if time.Now().After(deadline) {
			t.Fatalf("the gate does not read the mail passwords to revoke: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if closed, err := cell.MailClosed(read(cell.MailRevoke)); !closed || err != nil {
		t.Errorf("held names: closed %v, %v", closed, err)
	}
	if _, err := read("cell-mail-admin"); !apierrors.IsForbidden(err) {
		t.Errorf("the gate reads the mail server's admin: %v", err)
	}
	if err := mail.List(ctx, &corev1.SecretList{}, client.InNamespace("cell-system")); !apierrors.IsForbidden(err) {
		t.Errorf("the gate lists Secrets: %v", err)
	}
	revoke.Data = nil
	if err := mail.Update(ctx, revoke); !apierrors.IsForbidden(err) {
		t.Errorf("the gate empties the mail passwords to revoke: %v", err)
	}
	if err := admin.Delete(ctx, revoke); err != nil {
		t.Fatal(err)
	}
	if closed, err := cell.MailClosed(read(cell.MailRevoke)); closed || err != nil {
		t.Errorf("no Secret: closed %v, %v", closed, err)
	}
}

// The policies on join keys (E-64): the API creates only join keys that
// expire within an hour, the operator deletes only join keys.
func TestJoinKeyPolicies(t *testing.T) {
	admin, as := apiServer(t)
	loadNamed(t, admin, "api.yaml", "cell-api-join-keys")
	loadNamed(t, admin, "operator.yaml", "cell-operator-join-keys")
	api, operator := as("cell-api"), as("cell-operator")
	ctx := context.Background()

	key := func(name, group, expiration string) *corev1.Secret {
		d := map[string]string{"token-id": "abc123", "token-secret": strings.Repeat("x", 16), "auth-extra-groups": group}
		if expiration != "" {
			d["expiration"] = expiration
		}
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"},
			Type: corev1.SecretTypeBootstrapToken, StringData: d}
	}
	const group = "system:bootstrappers:k3s:default-node-token"
	at := func(d time.Duration) string {
		return time.Now().Add(d).UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	create := func(s *corev1.Secret) error { return api.Create(ctx, s, client.DryRunAll) }
	// The policy takes a moment to apply.
	deadline := time.Now().Add(30 * time.Second)
	for err := create(key("bootstrap-token-abc123", group, at(2*time.Hour))); err == nil; err = create(key("bootstrap-token-abc123", group, at(2*time.Hour))) {
		if time.Now().After(deadline) {
			t.Fatal("a join key valid for two hours is accepted")
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, c := range []struct {
		name string
		key  *corev1.Secret
		deny string
	}{
		{"an hour", key("bootstrap-token-abc123", group, at(time.Hour)), ""},
		{"a minute", key("bootstrap-token-abc123", group, at(time.Minute)), ""},
		{"two hours", key("bootstrap-token-abc123", group, at(2*time.Hour)), "expires within an hour"},
		{"a year", key("bootstrap-token-abc123", group, at(365*24*time.Hour)), "expires within an hour"},
		{"no expiry", key("bootstrap-token-abc123", group, ""), "expires within an hour"},
		{"another zone", key("bootstrap-token-abc123", group, time.Now().Add(time.Hour).Format("2006-01-02T15:04:05-07:00")), "expires within an hour"},
		{"not a time", key("bootstrap-token-abc123", group, "tomorrow at noon, UTC"), "expires within an hour"},
		{"another group", key("bootstrap-token-abc123", "system:masters", at(time.Hour)), "only creates join keys"},
		{"another name", key("k3s-serving", group, at(time.Hour)), "only creates join keys"},
	} {
		err := create(c.key)
		if c.deny == "" && err != nil || c.deny != "" && (err == nil || !strings.Contains(err.Error(), "cell-api-join-keys") || !strings.Contains(err.Error(), c.deny)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	join, other := key("bootstrap-token-def456", group, at(time.Hour)), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "k3s-serving", Namespace: "kube-system"}, StringData: map[string]string{"tls.crt": "x"}}
	for _, s := range []client.Object{join, other} {
		if err := admin.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	deadline = time.Now().Add(30 * time.Second)
	for err := operator.Delete(ctx, other, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "cell-operator-join-keys"); err = operator.Delete(ctx, other, client.DryRunAll) {
		if time.Now().After(deadline) {
			t.Fatalf("the operator deletes another secret in kube-system: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var keys corev1.SecretList
	if err := operator.List(ctx, &keys, client.InNamespace("kube-system"), client.MatchingFields{"type": string(corev1.SecretTypeBootstrapToken)}); err != nil || len(keys.Items) != 1 {
		t.Errorf("the operator lists the join keys: %v %d", err, len(keys.Items))
	}
	if err := operator.Delete(ctx, join); err != nil {
		t.Errorf("the operator deletes a join key: %v", err)
	}
}

// The rules on decisions by policy (E-190, E-192) and on who writes a
// deploy (E-186): only the API and the operator record a change decided by
// policy:personal, only the operator one by policy:expiry and only to
// remove; only the API writes a deploy's spec.
func TestChangeAndDeployPolicies(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set (make test-pkg PKG=./deploy runs this)")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"crd"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := cellv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	// Cluster admins as each account: RBAC lets them, only the policies decide.
	as := func(user string) client.Client {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
		k, err := client.New(c, client.Options{Scheme: s})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	loadNamed(t, admin, "change-approval.yaml", "cell-change-approval", "cell-deploy-spec")
	api, operator, person := as("system:serviceaccount:cell-system:cell-api"), as("system:serviceaccount:cell-system:cell-operator"), as("ada")
	ctx := context.Background()

	change := func(action, by string) *cellv1.ChangeRequest {
		a := cellv1.Approval{Required: true}
		if by != "" {
			a.Decision, a.By = "Approved", by
		}
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "c"}, Spec: cellv1.ChangeRequestSpec{
			App: "notes", Action: action, Requester: cellv1.Requester{Kind: "Human", Name: "ada"}, Approval: a}}
	}
	// An agent's change, decided by policy:autonomy (E-205).
	auto := func(action string, edit func(*cellv1.ChangeRequestSpec)) *cellv1.ChangeRequest {
		cr := change(action, cellv1.PolicyAutonomy)
		cr.Spec.Requester = cellv1.Requester{Kind: "Agent", Name: "ops"}
		if action == "update" || action == "install" {
			cr.Spec.Patch = &apiextensionsv1.JSON{Raw: []byte(`{"version":"2"}`)}
		}
		if edit != nil {
			edit(&cr.Spec)
		}
		return cr
	}
	create := func(k client.Client, o client.Object) error { return k.Create(ctx, o, client.DryRunAll) }
	// The policy takes a moment to apply.
	deadline := time.Now().Add(30 * time.Second)
	for create(person, change("remove", "bob")) == nil {
		if time.Now().After(deadline) {
			t.Fatal("a change recorded with a person's decision is accepted")
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, c := range []struct {
		name string
		k    client.Client
		cr   *cellv1.ChangeRequest
		deny bool
	}{
		{"undecided by a person", person, change("remove", ""), false},
		{"decided by a person", person, change("remove", "bob"), true},
		{"personal by the API", api, change("restart", cellv1.PolicyPersonal), false},
		{"personal by the operator", operator, change("remove", cellv1.PolicyPersonal), false},
		{"personal by a person", person, change("remove", cellv1.PolicyPersonal), true},
		{"another decider by the operator", operator, change("remove", "bob"), true},
		{"expiry removes", operator, change("remove", cellv1.PolicyExpiry), false},
		{"expiry restarts", operator, change("restart", cellv1.PolicyExpiry), true},
		{"expiry by the API", api, change("remove", cellv1.PolicyExpiry), true},
		{"autonomy updates", api, auto("update", nil), false},
		{"autonomy restarts", api, auto("restart", nil), false},
		{"autonomy removes", api, auto("remove", nil), true},
		{"autonomy installs", api, auto("install", nil), false},
		{"autonomy for a person", api, auto("update", func(s *cellv1.ChangeRequestSpec) { s.Requester.Kind = "Human" }), true},
		{"autonomy replaces", api, auto("update", func(s *cellv1.ChangeRequestSpec) { s.Replace = s.Patch }), true},
		{"autonomy by the operator", operator, auto("update", nil), true},
	} {
		err := create(c.k, c.cr)
		if c.deny != (err != nil) || err != nil && !strings.Contains(err.Error(), "cell-change-approval") {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "d"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/notes:1"}, Requester: cellv1.Requester{Kind: "Human", Name: "ada"}}}
	for _, k := range []client.Client{operator, person} {
		if err := create(k, d.DeepCopy()); err == nil || !strings.Contains(err.Error(), "cell-deploy-spec") {
			t.Errorf("a deploy written past the API: %v", err)
		}
	}
	if err := api.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	started := d.DeepCopy()
	started.Spec.Start = &cellv1.DeployStart{By: "ada", At: metav1.Now(), Name: "notes", Mode: "personal", Owner: "ada"}
	if err := operator.Update(ctx, started, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "cell-deploy-spec") {
		t.Errorf("the operator starts a deploy: %v", err)
	}
	labelled := d.DeepCopy()
	labelled.Labels = map[string]string{"x": "y"}
	if err := operator.Update(ctx, labelled, client.DryRunAll); err != nil {
		t.Errorf("the operator labels a deploy: %v", err)
	}
	d.Status.Stage = cellv1.DeployReading
	if err := operator.Status().Update(ctx, d); err != nil {
		t.Errorf("the operator writes a deploy's status: %v", err)
	}

	// The API only checks an app's change (a dry run); the operator
	// applies it after approval.
	loadNamed(t, admin, "api.yaml", "cell-api-dry-run")
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{Version: "1",
		Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/notes"}},
		Access: cellv1.Access{Subdomain: "notes", Port: 80, Auth: cellv1.Auth{Mode: "none"}}}}
	if err := admin.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	// bump reads the app and changes its version, as the API would.
	bump := func(opts ...client.UpdateOption) error {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
			return err
		}
		app.Spec.Version += "1"
		return api.Update(ctx, app, opts...)
	}
	deadline = time.Now().Add(30 * time.Second)
	for err := bump(); err == nil || !strings.Contains(err.Error(), "cell-api-dry-run"); err = bump() {
		if time.Now().After(deadline) {
			t.Fatalf("the API changes an app past approval: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := bump(client.DryRunAll); err != nil {
		t.Errorf("the API checks an app's change: %v", err)
	}
}

// Only the operator gives a Service in an app's namespace an outside
// address (E-214): an app's own chart could take any port of the machine.
func TestExternalIPPolicy(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set (make test-pkg PKG=./deploy runs this)")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	as := func(user string) client.Client {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}}
		k, err := client.New(c, client.Options{Scheme: scheme.Scheme})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	loadNamed(t, admin, "operator.yaml", "cell-external-ips")
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-x"}}); err != nil {
		t.Fatal(err)
	}
	svc := func(ns string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ssh", Namespace: ns}, Spec: corev1.ServiceSpec{
			ExternalIPs: []string{"10.0.0.5"}, Ports: []corev1.ServicePort{{Port: 22}}}}
	}
	chart := as("system:serviceaccount:app-x:helm-deployer")
	deadline := time.Now().Add(30 * time.Second)
	for err := chart.Create(ctx, svc("app-x"), client.DryRunAll); err == nil || !strings.Contains(err.Error(), "cell-external-ips"); err = chart.Create(ctx, svc("app-x"), client.DryRunAll) {
		if time.Now().After(deadline) {
			t.Fatalf("an app's chart takes a port of the machine: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := as("system:serviceaccount:cell-system:cell-operator").Create(ctx, svc("app-x"), client.DryRunAll); err != nil {
		t.Errorf("the operator opens a port: %v", err)
	}
	if err := chart.Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-x"},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}, client.DryRunAll); err != nil {
		t.Errorf("an app's chart makes a plain service: %v", err)
	}
	if err := chart.Create(ctx, svc("kube-system"), client.DryRunAll); err != nil {
		t.Errorf("the cell's own services outside the apps: %v", err)
	}
}
