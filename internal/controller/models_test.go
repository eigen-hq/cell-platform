package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The gateway admits only the agent's key, by its hash, sends the alias to
// the first provider's model and, while it fails, to the next one's
// (E-280), and <provider>/<model> to that provider; a provider without a
// type is Anthropic.
func TestModelsConfig(t *testing.T) {
	ctx := context.Background()
	agentKey := strings.Repeat("a", 64)
	providerKey := "provider-" + strings.Repeat("x", 8)
	ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"}}
	c := fakeClient(k8s.Scheme(), ops,
		// Its Secret is still to come: it gets no key yet.
		&cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer"}},
		// Its Secret is an earlier Agent's of the name: neither gets in.
		&cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "again", UID: "again-2"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-again", OwnerReferences: ownedBy(&cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "again", UID: "again-1"}})},
			Data: map[string][]byte{"modelKey": []byte(strings.Repeat("o", 64))}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-ops", OwnerReferences: ownedBy(ops)}, Data: map[string][]byte{"modelKey": []byte(agentKey)}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-llm"}, Data: map[string][]byte{"order": []byte("anthropic"), "anthropic.apiKey": []byte(providerKey)}},
		// Keys from outside, as the API stores them (E-231); ci reached its
		// budget and stays out (E-232).
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.ModelKeys, Annotations: map[string]string{cell.ModelKeysStopped: "ci"}},
			Data: map[string]string{"laptop": "sha256:" + strings.Repeat("c", 64) + " 1764763200 admin-user", "ci": "sha256:" + strings.Repeat("d", 64) + " 1764763200 admin-user"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-models"},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 100, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}})
	r := &ModelsReconciler{Client: c}
	const one = `"providers":[{"name":"anthropic","provider":"anthropic","model":"claude-opus-5-5"}]`
	status := func() string {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models-status"}, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data["models.json"]
	}
	// The gateway restarts with the route: no agent takes a task before.
	if got := status(); got != `{"configured":false,"pending":true,"model":"anthropic/claude-opus-5-5",`+one+`}` {
		t.Errorf("restarting: %s", got)
	}
	if got := status(); got != `{"configured":true,"model":"anthropic/claude-opus-5-5",`+one+`}` {
		t.Errorf("rolled out: %s", got)
	}
	// A new key restarts the gateway too: a running one may hold the old
	// key, which the provider no longer takes.
	var llm corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-agent-llm"}, &llm); err != nil {
		t.Fatal(err)
	}
	providerKey = "provider-" + strings.Repeat("y", 8)
	llm.Data["anthropic.apiKey"] = []byte(providerKey)
	if err := c.Update(ctx, &llm); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != `{"configured":false,"pending":true,"model":"anthropic/claude-opus-5-5",`+one+`}` {
		t.Errorf("new key: %s", got)
	}
	status()
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models"}, &s); err != nil {
		t.Fatal(err)
	}
	var conf struct {
		LLM struct {
			Models []struct {
				Name, Provider, Visibility string
				Params                     map[string]string
				PromptCaching              *struct{}
				Authorization              struct{ Rules []struct{ Allow string } }
				Transformation             map[string]string
				Health                     *struct {
					Eviction struct {
						ConsecutiveFailures int `json:"consecutiveFailures"`
					}
				}
			}
			VirtualModels []struct {
				Name    string
				Routing struct {
					Failover struct {
						Targets []struct {
							Model    string
							Priority int
						}
					}
				}
			} `json:"virtualModels"`
			Policies struct {
				APIKey struct {
					Mode string
					Keys []struct {
						KeyHash string `json:"keyHash"`
					}
				} `json:"apiKey"`
			}
		} `json:"llm"`
	}
	if err := yaml.Unmarshal(s.Data["config.yaml"], &conf); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(agentKey))
	keys := conf.LLM.Policies.APIKey.Keys
	if conf.LLM.Policies.APIKey.Mode != "strict" || len(keys) != 2 || keys[0].KeyHash != "sha256:"+hex.EncodeToString(sum[:]) || keys[1].KeyHash != "sha256:"+strings.Repeat("c", 64) {
		t.Errorf("api key policy %+v", conf.LLM.Policies.APIKey)
	}
	if strings.Contains(string(s.Data["config.yaml"]), agentKey) {
		t.Error("the agent's key is in the gateway's configuration")
	}
	// The alias goes to the provider's model, an agent's own model by its
	// name, on an agent's key only (E-201). A name of the cell's own models stays in the cell, even with no
	// model of that name (E-230).
	m := conf.LLM.Models
	if len(m) != 4 || m[0].Name != cell.LocalModelPrefix+"*" || m[0].Provider != "openAI" || m[0].Params["baseUrl"] != nowhere || m[0].Params["model"] != "" ||
		len(m[0].Authorization.Rules) != 1 || m[0].Authorization.Rules[0].Allow != `request.method == "POST"` {
		t.Fatalf("models %+v", m)
	}
	m = m[1:]
	if m[0].Name != "default:anthropic" || m[0].Visibility != "internal" || m[1].Name != "anthropic/*" || m[2].Name != "*" {
		t.Fatalf("models %+v", m)
	}
	for i, want := range []string{cell.DefaultModel, "", ""} {
		if m[i].Provider != "anthropic" || m[i].Params["model"] != want || m[i].Params["apiKey"] != providerKey || m[i].PromptCaching == nil {
			t.Errorf("model %d: %+v", i, m[i])
		}
	}
	// The provider gets its own name of the model.
	if m[1].Transformation["model"] != `llmRequest.model.regexReplace("^anthropic/", "")` || m[0].Health != nil {
		t.Errorf("model %+v", m[1])
	}
	agents := `apiKey.account.startsWith("cell-agent-") || apiKey.account.startsWith("client-")`
	if r := m[1].Authorization.Rules; len(r) != 1 || r[0].Allow != agents || len(m[2].Authorization.Rules) != 1 || m[2].Authorization.Rules[0].Allow != agents || len(m[0].Authorization.Rules) != 0 {
		t.Errorf("authorization %+v", m)
	}
	if v := conf.LLM.VirtualModels; len(v) != 1 || v[0].Name != cell.ModelAlias || len(v[0].Routing.Failover.Targets) != 1 || v[0].Routing.Failover.Targets[0].Model != "default:anthropic" {
		t.Errorf("virtual models %+v", v)
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models-status"}, &cm); err != nil {
		t.Fatal(err)
	}
	if got := cm.Data["models.json"]; got != `{"configured":true,"model":"anthropic/claude-opus-5-5",`+one+`}` || strings.Contains(got, providerKey) {
		t.Errorf("status %s", got)
	}
	set := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-agent-llm"}, set); err != nil {
		t.Fatal(err)
	}
	if cm.Data["settingsVersion"] != set.ResourceVersion {
		t.Errorf("status of version %q, settings %q", cm.Data["settingsVersion"], set.ResourceVersion)
	}
	render := func(data map[string][]byte) map[string]string {
		t.Helper()
		set.Data = data
		if err := c.Update(ctx, set); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(&s), &s); err != nil {
			t.Fatal(err)
		}
		conf.LLM.Models = nil
		if err := yaml.Unmarshal(s.Data["config.yaml"], &conf); err != nil {
			t.Fatal(err)
		}
		if len(conf.LLM.Models) < 3 {
			t.Fatalf("models %+v", conf.LLM.Models)
		}
		return conf.LLM.Models[1].Params
	}
	// The gateway takes baseUrl as the whole prefix and adds /messages: the
	// Anthropic address gets the API's /v1, the one the check lists models at.
	if p := render(map[string][]byte{"order": []byte("anthropic"), "anthropic.baseUrl": []byte("https://anthropic.example.com"), "anthropic.apiKey": []byte(providerKey)}); p["baseUrl"] != "https://anthropic.example.com/v1" {
		t.Errorf("anthropic params %+v", p)
	}

	// An own model behind an OpenAI-compatible address needs no key; its
	// address already is the whole prefix.
	p := render(map[string][]byte{"order": []byte("own"), "own.provider": []byte("openai"), "own.baseUrl": []byte("http://llm.app-models.svc/v1"), "own.model": []byte("qwen3")})
	if conf.LLM.Models[1].Provider != "openAI" || p["baseUrl"] != "http://llm.app-models.svc/v1" || p["apiKey"] != "" {
		t.Errorf("models %+v", conf.LLM.Models)
	}

	// Two providers: the alias goes to the first one's model and, while it
	// fails, pauses it and goes to the second one's (E-280). A name of no
	// provider goes to the first one.
	render(map[string][]byte{"order": []byte("main spare"), "main.apiKey": []byte(providerKey),
		"spare.provider": []byte("openai"), "spare.baseUrl": []byte("https://spare.example.com/v1"), "spare.model": []byte("gpt-x")})
	m = conf.LLM.Models[1:]
	if len(m) != 5 || m[0].Name != "default:main" || m[2].Name != "default:spare" || m[2].Params["model"] != "gpt-x" || m[3].Name != "spare/*" || m[4].Name != "*" || m[4].Params["apiKey"] != providerKey {
		t.Fatalf("models %+v", m)
	}
	for _, e := range []int{0, 2} {
		if m[e].Health == nil || m[e].Health.Eviction.ConsecutiveFailures != failuresBeforePause {
			t.Errorf("model %+v pauses not", m[e])
		}
	}
	if tg := conf.LLM.VirtualModels[0].Routing.Failover.Targets; len(tg) != 2 || tg[0].Model != "default:main" || tg[1].Model != "default:spare" || tg[1].Priority <= tg[0].Priority {
		t.Errorf("failover %+v", tg)
	}

	// An app that needs models gets in with its own key, once its reconcile
	// made it; each account has its own token bucket.
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}}
	if err := c.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{})
	if err != nil || res.RequeueAfter == 0 {
		t.Errorf("without the app's key: %+v %v", res, err)
	}
	appKey := strings.Repeat("b", 64)
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wiki", Name: "cell-models"}, Data: map[string][]byte{"apiKey": []byte(appKey)}}); err != nil {
		t.Fatal(err)
	}
	render(map[string][]byte{"order": []byte("anthropic"), "anthropic.apiKey": []byte(providerKey), "tokensPerHour": []byte("1000")})
	var full struct {
		Config map[string]any `json:"config"`
		LLM    struct {
			Policies struct {
				APIKey struct {
					Keys []struct {
						KeyHash  string            `json:"keyHash"`
						Metadata map[string]string `json:"metadata"`
					}
				} `json:"apiKey"`
				LocalRateLimit []map[string]any `json:"localRateLimit"`
			}
		} `json:"llm"`
	}
	if err := yaml.Unmarshal(s.Data["config.yaml"], &full); err != nil {
		t.Fatal(err)
	}
	appSum := sha256.Sum256([]byte(appKey))
	ks := full.LLM.Policies.APIKey.Keys
	if len(ks) != 3 || ks[1].KeyHash != "sha256:"+hex.EncodeToString(appSum[:]) || ks[1].Metadata["account"] != "app-wiki" || ks[0].Metadata["account"] != "cell-agent-ops" ||
		ks[2].KeyHash != "sha256:"+strings.Repeat("c", 64) || ks[2].Metadata["account"] != "client-laptop" {
		t.Errorf("keys %+v", ks)
	}
	rl := full.LLM.Policies.LocalRateLimit
	if len(rl) != 1 || rl[0]["key"] != "apiKey.account" || rl[0]["maxTokens"] != float64(1000) || rl[0]["type"] != "tokens" {
		t.Errorf("rate limit %+v", rl)
	}
	if full.Config == nil {
		t.Error("no usage per account in the metrics")
	}

	// A replaced app key is taken at the next resync, the old one goes; the
	// order of the apps does not change the configuration.
	if err := c.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "atlas"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-atlas", Name: "cell-models"}, Data: map[string][]byte{"apiKey": []byte("atlas-key")}}); err != nil {
		t.Fatal(err)
	}
	var old corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "app-wiki", Name: "cell-models"}, &old); err != nil {
		t.Fatal(err)
	}
	newKey := strings.Repeat("c", 64)
	old.Data = map[string][]byte{"apiKey": []byte(newKey)}
	if err := c.Update(ctx, &old); err != nil {
		t.Fatal(err)
	}
	res, err = r.Reconcile(ctx, ctrl.Request{})
	if err != nil || res.RequeueAfter == 0 {
		t.Errorf("no resync: %+v %v", res, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(&s), &s); err != nil {
		t.Fatal(err)
	}
	newSum := sha256.Sum256([]byte(newKey))
	conf1 := string(s.Data["config.yaml"])
	if !strings.Contains(conf1, hex.EncodeToString(newSum[:])) || strings.Contains(conf1, hex.EncodeToString(appSum[:])) {
		t.Error("the replaced key is not taken")
	}
	if strings.Index(conf1, "app-atlas") > strings.Index(conf1, "app-wiki") {
		t.Error("apps not in order")
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(&s), &s); err != nil || string(s.Data["config.yaml"]) != conf1 {
		t.Errorf("configuration changed without a change: %v", err)
	}
}

// ownedBy is the owner of what an Agent's reconcile makes.
func ownedBy(a *cellv1.Agent) []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(a, cellv1.GroupVersion.WithKind("Agent"))}
}

// An app whose namespace has no grant for the operator yet (a held
// subdomain, say) waits; the other accounts still get their configuration.
func TestModelsAppWithoutGrant(t *testing.T) {
	ctx := context.Background()
	// The operator's real rights answer so (TestRightsStayOutOfOtherNamespaces).
	forbidden := apierrors.NewForbidden(corev1.Resource("secrets"), "cell-models", nil)
	ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"}}
	base := fakeClient(k8s.Scheme(), ops,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-ops", OwnerReferences: ownedBy(ops)}, Data: map[string][]byte{"modelKey": []byte("agent")}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "held"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wiki", Name: "cell-models"}, Data: map[string][]byte{"apiKey": []byte("wiki")}})
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if key.Namespace == "app-held" {
			return forbidden
		}
		return c.Get(ctx, key, o, opts...)
	}})
	res, err := (&ModelsReconciler{Client: c}).Reconcile(ctx, ctrl.Request{})
	if err != nil || res.RequeueAfter != 10*time.Second {
		t.Fatalf("reconcile: %+v %v", res, err)
	}
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models"}, &s); err != nil || !strings.Contains(string(s.Data["config.yaml"]), "app-wiki") {
		t.Errorf("the other app is not in: %v", err)
	}
}

// An app at its model budget stays out of the gateway, which refuses its
// key; the others still get in (E-283).
func TestModelsAppStopped(t *testing.T) {
	ctx := context.Background()
	ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"}}
	c := fakeClient(k8s.Scheme(), ops,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-ops", OwnerReferences: ownedBy(ops)}, Data: map[string][]byte{"modelKey": []byte("agent")}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: cell.ModelAlias}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-notes", Name: "cell-models"}, Data: map[string][]byte{"apiKey": []byte("notes")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wiki", Name: "cell-models"}, Data: map[string][]byte{"apiKey": []byte("wiki")}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.ModelKeys, Annotations: map[string]string{cell.ModelAppsStopped: "notes"}}})
	if _, err := (&ModelsReconciler{Client: c}).Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models"}, &s); err != nil {
		t.Fatal(err)
	}
	if conf := string(s.Data["config.yaml"]); !strings.Contains(conf, "app-wiki") || strings.Contains(conf, "app-notes") {
		t.Errorf("config:\n%s", conf)
	}
}

// A provider of type cell runs the open model (E-211): the operator starts
// it, agents get it once it runs, and it stops when no provider names it.
func TestOpenModel(t *testing.T) {
	ctx := context.Background()
	set := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-llm"}, Data: map[string][]byte{"order": []byte("own"), "own.provider": []byte("cell")}}
	gw := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-models"}}
	c := fakeClient(k8s.Scheme(), set, gw)
	r := &ModelsReconciler{Client: c, OpenModelImage: "llama:1"}
	open := true
	reconcile := func() (string, int) {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		var s corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models-status"}, &cm); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models"}, &s); err != nil {
			t.Fatal(err)
		}
		var conf struct {
			LLM struct {
				Models []struct {
					Provider string
					Params   map[string]string
				}
			}
		}
		if err := yaml.Unmarshal(s.Data["config.yaml"], &conf); err != nil {
			t.Fatal(err)
		}
		if m := conf.LLM.Models; open && len(m) > 2 && (m[0].Provider != "openAI" || m[0].Params["baseUrl"] != cell.OpenModelURL || m[0].Params["model"] != cell.OpenModel ||
			m[2].Params["baseUrl"] != cell.OpenModelURL) {
			t.Errorf("models %+v", m)
		}
		return cm.Data["models.json"], len(conf.LLM.Models)
	}
	// Starting: agents wait; the gateway sends the cell's model there
	// already, the open model's name once it answers.
	const own = `"model":"cell-qwen3-4b-instruct-2507","providers":[{"name":"own","provider":"cell","model":"cell-qwen3-4b-instruct-2507"}]`
	if got, n := reconcile(); got != `{"configured":false,"pending":true,`+own+`}` || n != 2 {
		t.Errorf("starting: %s, %d models", got, n)
	}
	var d appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-llm"}, &d); err != nil {
		t.Fatal(err)
	}
	if img := d.Spec.Template.Spec.Containers[0].Image; img != "llama:1" {
		t.Errorf("image %s", img)
	}
	d.Status.AvailableReplicas = 1
	if err := c.Status().Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	// Answering, but the gateway still runs the route before.
	if got, _ := reconcile(); got != `{"configured":false,"pending":true,`+own+`}` {
		t.Errorf("rolling: %s", got)
	}
	route := func() string {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(gw), gw); err != nil {
			t.Fatal(err)
		}
		return gw.Spec.Template.Annotations[annotationRoute]
	}
	toCell := route()
	if toCell == "" {
		t.Fatal("the gateway was not restarted")
	}
	gw.Status = appsv1.DeploymentStatus{ObservedGeneration: gw.Generation, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, gw); err != nil {
		t.Fatal(err)
	}
	if got, n := reconcile(); got != `{"configured":true,`+own+`}` || n != 3 {
		t.Errorf("running: %s, %d models", got, n)
	}
	// Another provider alone stops it.
	open = false
	set.Data = map[string][]byte{"order": []byte("anthropic"), "anthropic.apiKey": []byte("k")}
	if err := c.Update(ctx, set); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, client.ObjectKeyFromObject(&d), &d); !apierrors.IsNotFound(err) {
		t.Errorf("still there: %v", err)
	}
	if route() == toCell {
		t.Error("the gateway was not restarted for the new route")
	}
}

// An app gets the model it declared for any name past the alias and the
// cell's own: software that sends a name of its own still works, and its
// key reaches no other hosted model (E-230).
func TestModelsConfigPinsApps(t *testing.T) {
	p := cell.Models{Providers: []cell.ModelProvider{{Name: "main", Provider: cell.ProviderAnthropic, Model: "m-default", APIKey: "pk"},
		{Name: "spare", Provider: cell.ProviderOpenAI, BaseURL: "https://spare.example.com/v1", Model: "m-spare"}}}
	keys := []modelsKey{
		{account: "cell-agent-ops", key: []byte("a")},
		{account: "app-wiki", key: []byte("w"), model: cell.ModelAlias},
		{account: "app-chat", key: []byte("c"), model: "m-small"},
		{account: "app-spare", key: []byte("s"), model: "spare/vendor/m"},
		{account: "app-unknown", key: []byte("u"), model: "nobody/m"},
		{account: "app-local", key: []byte("l"), model: "cell-qwen"},
		{account: "app-gone", key: []byte("g"), model: "cell-gone"},
		{account: "app-nokey", model: "m-small"},
		{account: "client-laptop", hash: "sha256:abc"},
	}
	raw, err := modelsConfig(p, keys, []string{"qwen"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		LLM struct {
			Models []struct {
				Name          string            `json:"name"`
				Params        map[string]string `json:"params"`
				Authorization struct {
					Rules []struct{ Allow string } `json:"rules"`
				} `json:"authorization"`
			} `json:"models"`
		} `json:"llm"`
	}
	if err := yaml.Unmarshal(raw, &conf); err != nil {
		t.Fatal(err)
	}
	type entry struct{ name, model, baseURL, allow string }
	const agents = `apiKey.account.startsWith("cell-agent-") || apiKey.account.startsWith("client-")`
	got := []entry{}
	for _, m := range conf.LLM.Models {
		e := entry{m.Name, m.Params["model"], m.Params["baseUrl"], ""}
		if len(m.Authorization.Rules) == 1 {
			e.allow = m.Authorization.Rules[0].Allow
		}
		got = append(got, e)
	}
	want := []entry{
		{"cell-qwen", "cell-qwen", cell.ModelURL("qwen"), ""},
		{"cell-*", "", nowhere, `request.method == "POST"`},
		{"default:main", "m-default", "", ""},
		{"main/*", "", "", agents},
		{"default:spare", "m-spare", "https://spare.example.com/v1", ""},
		{"spare/*", "", "https://spare.example.com/v1", agents},
		{"*", "m-default", "", `apiKey.account == "app-wiki"`},
		{"*", "m-small", "", `apiKey.account == "app-chat"`},
		{"*", "vendor/m", "https://spare.example.com/v1", `apiKey.account == "app-spare"`},
		{"*", "cell-qwen", cell.ModelURL("qwen"), `apiKey.account == "app-local"`},
		{"*", "", nowhere, `apiKey.account == "app-gone"`},
		{"*", "", "", agents},
	}
	if !slices.Equal(got, want) {
		t.Errorf("models\n got %v\nwant %v", got, want)
	}
	// A key from outside counts by its hash alone (E-231).
	if !strings.Contains(string(raw), "keyHash: sha256:abc") {
		t.Errorf("no hash of the outside key:\n%s", raw)
	}
	// Without a provider an app on a model of the cell still gets it.
	raw, err = modelsConfig(cell.Models{}, keys, []string{"qwen"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "name: '*'"); n != 2 {
		t.Errorf("without a provider %d pinned entries:\n%s", n, raw)
	}
}
