package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// ModelsReconciler writes the model gateway's configuration (E-80) from the
// provider in Secret cell.ModelSettings, each agent's key in its account's
// Secret (E-97) and the keys of the apps that need models (E-81), and tells
// what is set in ConfigMap cell.ModelsStatus. The
// configuration holds the provider's key, so it is a Secret too; the
// gateway reloads it when it changes. With the cell's own provider it runs
// the open model (E-211) from OpenModelImage.
type ModelsReconciler struct {
	client.Client
	OpenModelImage string
}

func (r *ModelsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	one := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: system(cell.ModelsSecret)}}
	})
	names := []string{cell.ModelSettings, cell.ModelsSecret}
	return ctrl.NewControllerManagedBy(mgr).
		Named("models").
		Watches(&corev1.Secret{}, one, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && (slices.Contains(names, o.GetName()) || strings.HasPrefix(o.GetName(), cell.AgentPrefix))
		}))).
		// By name: the reconcile writes another ConfigMap there.
		Watches(&corev1.ConfigMap{}, one, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && o.GetName() == cell.ModelKeys
		}))).
		Watches(&cellv1.App{}, one, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&cellv1.Agent{}, one).
		Watches(&cellv1.Model{}, one, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&appsv1.Deployment{}, one, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && (o.GetName() == cell.OpenModelName || o.GetName() == modelGateway)
		}))).
		Complete(r)
}

func (r *ModelsReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var settings corev1.Secret
	if err := r.Get(ctx, system(cell.ModelSettings), &settings); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	m := cell.ReadModels(settings.Data)
	if m.Check() != nil {
		m = cell.Models{}
	}
	view := m.View()
	// The open model runs while a provider names it (E-211).
	open := slices.ContainsFunc(m.Providers, func(p cell.ModelProvider) bool { return p.Provider == cell.ProviderCell })
	answers, err := r.openModel(ctx, open)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The gateway gets the open model's route at once; agents start once
	// the model answers and the gateway runs the route (E-211).
	routed := len(m.Providers) > 0
	var agents cellv1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		return ctrl.Result{}, err
	}
	slices.SortFunc(agents.Items, func(a, b cellv1.Agent) int { return strings.Compare(a.Name, b.Name) })
	var keys []modelsKey
	for _, a := range agents.Items {
		if a.DeletionTimestamp != nil {
			continue
		}
		var s corev1.Secret
		// The agent's reconcile makes it; the watch brings it.
		if err := r.Get(ctx, system(cell.AgentPrefix+a.Name), &s); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return ctrl.Result{}, err
		}
		// A Secret an earlier Agent of the name left for the garbage
		// collector holds that Agent's key, not this one's.
		if !metav1.IsControlledBy(&s, &a) {
			continue
		}
		keys = append(keys, modelsKey{account: cell.AgentPrefix + a.Name, key: s.Data[cell.AgentModelKey]})
	}
	var apps cellv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return ctrl.Result{}, err
	}
	// Sorted, so the same keys render the same configuration. The app's own
	// reconcile makes its key; until then it gets none. Secrets in app
	// namespaces are not watched (E-70): a replaced key is picked up by the
	// next resync.
	slices.SortFunc(apps.Items, func(a, b cellv1.App) int { return strings.Compare(a.Name, b.Name) })
	// Keys from outside (E-231): the API keeps only their hashes.
	var outside corev1.ConfigMap
	if err := r.Get(ctx, system(cell.ModelKeys), &outside); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	// An app at its budget is left out, so the gateway refuses it (E-283).
	stoppedApps := strings.Fields(outside.Annotations[cell.ModelAppsStopped])
	var wait ctrl.Result
	for _, app := range apps.Items {
		if app.Spec.Needs.Models == "" || app.DeletionTimestamp != nil || slices.Contains(stoppedApps, app.Name) {
			continue
		}
		var s corev1.Secret
		err := r.Get(ctx, client.ObjectKey{Namespace: Namespace(app.Name), Name: cell.AppModelsSecret}, &s)
		// Forbidden: the app's namespace or the operator's grant in it is not
		// there yet (a held subdomain, say); the others still get in.
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			wait.RequeueAfter = 10 * time.Second
			continue
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if wait.RequeueAfter == 0 {
			wait.RequeueAfter = time.Minute
		}
		keys = append(keys, modelsKey{account: Namespace(app.Name), key: s.Data[cell.AppModelsKey], model: app.Spec.Needs.Models})
	}
	// A key at its budget is left out, so the gateway refuses it (E-232).
	stopped := strings.Fields(outside.Annotations[cell.ModelKeysStopped])
	for _, name := range slices.Sorted(maps.Keys(outside.Data)) {
		if slices.Contains(stopped, name) {
			continue
		}
		hash, _, _ := strings.Cut(outside.Data[name], " ")
		keys = append(keys, modelsKey{account: cell.ClientPrefix + name, hash: hash})
	}
	var own cellv1.ModelList
	if err := r.List(ctx, &own); err != nil {
		return ctrl.Result{}, err
	}
	names := []string{}
	for _, m := range own.Items {
		if m.DeletionTimestamp == nil {
			names = append(names, m.Name)
		}
	}
	slices.Sort(names)
	conf, err := modelsConfig(m, keys, names, answers)
	if err != nil {
		return ctrl.Result{}, err
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsSecret}}
	err = r.Get(ctx, client.ObjectKeyFromObject(s), s)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	changed := string(s.Data["config.yaml"]) != string(conf)
	s.Data = map[string][]byte{"config.yaml": conf}
	switch {
	case apierrors.IsNotFound(err):
		s.Type = corev1.SecretTypeOpaque
		err = r.Create(ctx, s)
	case changed:
		err = r.Update(ctx, s)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	// The key is part of the route: a running gateway may hold the key
	// before, which the provider no longer takes after a rotation.
	var route []string
	for _, p := range m.Providers {
		route = append(route, p.Name, p.Provider, p.BaseURL, p.Model, p.APIKey)
	}
	rolled, err := r.rollGateway(ctx, strings.Join(route, " "))
	if err != nil {
		return ctrl.Result{}, err
	}
	// A provider counts once the gateway runs its route: no agent takes a
	// task before. The open model also once it answers.
	view.Configured = rolled && (view.Configured || answers)
	view.Pending = routed && !view.Configured
	raw, err := json.Marshal(view)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Nothing changes when the reload time is up: look again.
	if view.Pending && (wait.RequeueAfter == 0 || wait.RequeueAfter > 15*time.Second) {
		wait.RequeueAfter = 15 * time.Second
	}
	cm := corev1ac.ConfigMap(cell.ModelsStatus, cell.SystemNamespace).WithData(map[string]string{cell.ModelsStatusKey: string(raw), cell.ModelsVersionKey: settings.ResourceVersion})
	return wait, r.Apply(ctx, cm, client.FieldOwner(fieldOwner), client.ForceOwnership)
}

// modelGateway is the model gateway's Deployment; annotationRoute on its
// pods is a hash of the route they were started with.
var (
	modelGateway    = cell.ModelsSecret
	annotationRoute = cellv1.GroupVersion.Group + "/route"
)

// rollGateway restarts the model gateway when its route changed: a mounted
// Secret reaches a running pod only within the kubelet's sync period, a new
// pod reads it at its start. It tells whether every pod runs the route.
func (r *ModelsReconciler) rollGateway(ctx context.Context, route string) (bool, error) {
	var gw appsv1.Deployment
	if err := r.Get(ctx, system(modelGateway), &gw); err != nil {
		return false, client.IgnoreNotFound(err) // not there yet: it reads the Secret at its start
	}
	h := sha256.Sum256([]byte(route))
	sum := hex.EncodeToString(h[:])[:16]
	if gw.Spec.Template.Annotations[annotationRoute] != sum {
		patch := client.MergeFrom(gw.DeepCopy())
		metav1.SetMetaDataAnnotation(&gw.Spec.Template.ObjectMeta, annotationRoute, sum)
		return false, r.Patch(ctx, &gw, patch)
	}
	return rolledOut(&gw), nil
}

// nowhere is an address nothing in the gateway's pod listens on: a request
// sent there fails at once.
const nowhere = "http://127.0.0.1:1/v1"

// modelsKey is a key to the gateway, the account it counts for and, for
// an app, the model it declared.
type modelsKey struct {
	account string
	key     []byte
	// hash stands in for key where only it is kept: sha256:<hex>.
	hash  string
	model string
}

// Failover between providers (E-280): a provider whose answers fail
// (5xx, 429 or no connection) this many times in a row pauses for
// pauseFor, and calls to the cell's model go to the next one. Two, so an
// agent's retries reach the next provider within one call.
const (
	failuresBeforePause = 2
	pauseFor            = "1m"
)

// gatewayProvider renders how the gateway reaches p: its provider type and
// params, without a model but for the cell's own. The one place that
// knows a provider's API (guardrail 9).
func gatewayProvider(p cell.ModelProvider, routes map[string]map[string]any) (string, map[string]any) {
	if p.Provider == cell.ProviderCell {
		if r := routes[p.Model]; r != nil {
			return "openAI", maps.Clone(r)
		}
		return "openAI", map[string]any{"model": cell.OpenModel, "baseUrl": cell.OpenModelURL}
	}
	params := map[string]any{}
	if p.APIKey != "" {
		params["apiKey"] = p.APIKey
	}
	// The gateway takes baseUrl as the whole prefix: the Anthropic API's
	// is /v1, which an OpenAI-compatible address already has.
	if p.Provider == cell.ProviderOpenAI {
		if p.BaseURL != "" {
			params["baseUrl"] = p.BaseURL
		}
		return "openAI", params
	}
	if p.BaseURL != "" {
		params["baseUrl"] = p.BaseURL + "/v1"
	}
	return "anthropic", params
}

// modelsConfig renders the gateway's configuration: the name of a model
// the cell runs goes to its copies (E-230), the alias to the first
// provider's model and, while that one fails, to the next one's (E-280),
// <provider>/<model> to that provider, every other name to the model an
// app declared or, for an agent or a key from outside, by itself to the
// first provider of the internet; only a known key gets through, and its
// tokens count for its account. Without a provider the gateway serves
// only the cell's models. They are not part of the route a change of which
// restarts the gateway: it reloads them, and agents go on.
func modelsConfig(m cell.Models, accounts []modelsKey, own []string, openAnswers bool) ([]byte, error) {
	keys := []any{}
	for _, a := range accounts {
		hash := a.hash
		if hash == "" {
			if len(a.key) == 0 {
				continue
			}
			sum := sha256.Sum256(a.key)
			hash = "sha256:" + hex.EncodeToString(sum[:])
		}
		keys = append(keys, map[string]any{"keyHash": hash, "metadata": map[string]string{"account": a.account}})
	}
	policies := map[string]any{"apiKey": map[string]any{
		// Bearer in Authorization, as the OpenAI SDKs send it and the
		// Anthropic ones with an auth token; the gateway removes it and
		// sends the provider's own key.
		"mode": "strict",
		"keys": keys,
	}}
	if m.TokensPerHour > 0 {
		// One bucket per account: a runaway agent or app stops at its own
		// limit, not at everyone's.
		policies["localRateLimit"] = []any{map[string]any{
			"type": "tokens", "key": "apiKey.account",
			"maxTokens": m.TokensPerHour, "tokensPerFill": m.TokensPerHour, "fillInterval": "1h",
		}}
	}
	models := []any{}
	// The params of each name of the cell's own that runs.
	routes := map[string]map[string]any{}
	for _, name := range own {
		route := cell.LocalModelPrefix + name
		routes[route] = map[string]any{"model": route, "baseUrl": cell.ModelURL(name)}
		models = append(models, map[string]any{"name": route, "provider": "openAI", "params": routes[route]})
	}
	// The open model by its name, only while a provider names it and once
	// it answers: until then the name fails, and an agent on it waits. A
	// Model of the same name comes first.
	for _, p := range m.Providers {
		if p.Provider == cell.ProviderCell && routes[cell.OpenModel] == nil && openAnswers {
			routes[cell.OpenModel] = map[string]any{"model": cell.OpenModel, "baseUrl": cell.OpenModelURL}
			models = append(models, map[string]any{"name": cell.OpenModel, "provider": "openAI", "params": routes[cell.OpenModel]})
		}
	}
	// Any other name of the cell's own fails in the gateway, so a model
	// removed or not yet there never sends its prompts to the provider, nor
	// gets an answer from another model. The gateway takes the most
	// specific name, before list order. Only a call takes it: the model
	// list (a GET) leaves out what nobody can use.
	models = append(models, map[string]any{"name": cell.LocalModelPrefix + "*", "provider": "openAI", "params": map[string]any{"baseUrl": nowhere},
		"authorization": map[string]any{"rules": []any{map[string]any{"allow": `request.method == "POST"`}}}})
	// hosted is the first provider of the internet: names of no provider
	// go there.
	var hosted *cell.ModelProvider
	agents := map[string]any{"rules": []any{map[string]any{"allow": fmt.Sprintf("apiKey.account.startsWith(%q) || apiKey.account.startsWith(%q)", cell.AgentPrefix, cell.ClientPrefix)}}}
	var targets []any
	for i, p := range m.Providers {
		kind, params := gatewayProvider(p, routes)
		// The defaults cache system prompt and messages where the provider
		// needs it asked (Anthropic, Bedrock); the agent sends none of it (E-94).
		pinned := maps.Clone(params)
		pinned["model"] = p.Model
		target := map[string]any{"name": "default:" + p.Name, "visibility": "internal", "provider": kind, "params": pinned, "promptCaching": map[string]any{}}
		if len(m.Providers) > 1 {
			target["health"] = map[string]any{"unhealthyExpression": "response.code == 429 || response.code >= 500",
				"eviction": map[string]any{"consecutiveFailures": failuresBeforePause, "duration": pauseFor}}
		}
		models = append(models, target)
		targets = append(targets, map[string]any{"model": "default:" + p.Name, "priority": i})
		if p.Provider == cell.ProviderCell {
			continue
		}
		if hosted == nil {
			hosted = &m.Providers[i]
		}
		// An agent's own model (E-201) and any model a key from outside
		// asks for (E-231) go by name, so a new one needs no new
		// configuration and no reload; the provider gets its own name.
		models = append(models, map[string]any{"name": p.Name + "/*", "provider": kind, "params": params, "promptCaching": map[string]any{},
			"transformation": map[string]any{"model": fmt.Sprintf("llmRequest.model.regexReplace(%q, \"\")", "^"+p.Name+"/")},
			"authorization":  agents})
	}
	// An app gets the model it declared for any other name it asks for:
	// software that sends a name of its own still works, and its key
	// reaches no other hosted model (E-230). The gateway takes the first
	// entry of a name the key may use.
	for _, a := range accounts {
		if a.model == "" || len(a.key) == 0 {
			continue
		}
		var kind string
		var params map[string]any
		provider, model, qualified := strings.Cut(a.model, "/")
		switch {
		case strings.HasPrefix(a.model, cell.LocalModelPrefix):
			kind, params = "openAI", routes[a.model]
			if params == nil {
				params = map[string]any{"baseUrl": nowhere}
			}
		case a.model == cell.ModelAlias && len(m.Providers) > 0:
			kind, params = gatewayProvider(m.Providers[0], routes)
			params["model"] = m.Providers[0].Model
		case qualified && m.Provider(provider) != nil && m.Provider(provider).Provider != cell.ProviderCell:
			kind, params = gatewayProvider(*m.Provider(provider), routes)
			params["model"] = model
		case !qualified && a.model != cell.ModelAlias && hosted != nil:
			kind, params = gatewayProvider(*hosted, routes)
			params["model"] = a.model
		default:
			continue
		}
		e := map[string]any{"name": "*", "provider": kind, "params": params,
			"authorization": map[string]any{"rules": []any{map[string]any{"allow": fmt.Sprintf("apiKey.account == %q", a.account)}}}}
		if !strings.HasPrefix(a.model, cell.LocalModelPrefix) {
			e["promptCaching"] = map[string]any{}
		}
		models = append(models, e)
	}
	if hosted != nil {
		kind, params := gatewayProvider(*hosted, routes)
		models = append(models, map[string]any{"name": "*", "provider": kind, "params": params, "promptCaching": map[string]any{}, "authorization": agents})
	}
	llm := map[string]any{
		"port":     3000,
		"models":   models,
		"policies": policies,
	}
	// The cell's model, failing over in the providers' order; one
	// provider alone is never paused.
	if len(targets) > 0 {
		llm["virtualModels"] = []any{map[string]any{"name": cell.ModelAlias, "routing": map[string]any{"failover": map[string]any{"targets": targets}}}}
	}
	return yaml.Marshal(map[string]any{
		// Token usage per account, read by the API (GET /v0/models/usage).
		"config": map[string]any{"metrics": map[string]any{"fields": map[string]any{"add": map[string]any{"account": "apiKey.account"}}}},
		// Agent conversations grow, and a task's files go along on each call
		// (up to 13 MiB, E-209); the default buffer is too small for them.
		"frontendPolicies": map[string]any{"http": map[string]any{"maxBufferSize": 32 << 20}},
		"llm":              llm,
	})
}
