package api

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The model providers (E-80, E-280): an admin sets them, the API checks
// each key against its provider and writes it; the operator configures
// the gateway. The API never reads a key back.

func (s *Server) getModels(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	v, _, err := s.models(r.Context())
	if err != nil {
		return err
	}
	a := agentOf(r.Context())
	if a == nil {
		writeJSON(w, http.StatusOK, v)
		return nil
	}
	// Before a model call of a running task: is it still for its person?
	// A pending one's claim tells that (E-280).
	task := r.URL.Query().Get("task")
	var t cellv1.Task
	if task != "" {
		if err := s.Kube.Get(r.Context(), client.ObjectKey{Name: task}, &t); client.IgnoreNotFound(err) != nil {
			return err
		}
		if t.Status.Phase != cellv1.RunPending && t.Status.Phase != "" {
			if err := s.stillFor(r.Context(), task); err != nil {
				return err
			}
		}
	}
	m, err := s.modelFor(r.Context(), a, task)
	if err != nil {
		return err
	}
	// A long call goes to the model for long ones: it answers, or not,
	// and its budget counts (E-280).
	long := r.URL.Query().Get("long") != "" && v.LongContext != nil
	route := m
	if long {
		route = v.LongContext.Model
	}
	// An agent on a model the cell runs waits for that model, not for the
	// providers (E-230); the open model is a provider's.
	if strings.HasPrefix(route, cell.LocalModelPrefix) {
		name := strings.TrimPrefix(route, cell.LocalModelPrefix)
		var model cellv1.Model
		// A name no Model can have is one that does not run.
		var err error = apierrors.NewNotFound(cellv1.GroupVersion.WithResource("models").GroupResource(), name)
		if cell.LocalModelName.MatchString(name) {
			err = s.Kube.Get(r.Context(), client.ObjectKey{Name: name}, &model)
		}
		switch {
		// One that still downloads is pending: a running task waits for it.
		case err == nil:
			v.Configured = model.Status.Ready > 0
			v.Pending = !v.Configured && (model.Spec.Replicas == nil || *model.Spec.Replicas > 0)
		case !apierrors.IsNotFound(err):
			return err
		case route != cell.OpenModel || !slices.ContainsFunc(v.Providers, func(p cell.ProviderView) bool { return p.Provider == cell.ProviderCell }):
			v.Configured, v.Pending = false, false
		}
	}
	// A model of a provider no longer set reaches nothing.
	if strings.Contains(route, "/") && !v.Settings().Names(route) {
		v.Configured, v.Pending = false, false
	}
	// An agent asks before each model call whether it may (E-169).
	// Every model that may answer the call counts: its own, or the
	// providers' in turn for the cell's, and for a long conversation the
	// one for long ones (E-280).
	reached := ""
	if v.Configured || v.Pending {
		gated := []string{cell.ProviderModel(cmp.Or(m, v.Model))}
		if m == "" {
			for _, p := range v.Providers {
				gated = append(gated, p.Model)
			}
		}
		// A long call goes to the model for long ones alone.
		if long {
			gated = []string{cell.ProviderModel(v.LongContext.Model)}
		}
		// A person's task counts toward their departments (E-284).
		requester := ""
		if t.Spec.Requester.Kind == "Human" {
			requester = t.Spec.Requester.Name
		}
		if reached, err = s.budgetReached(r.Context(), a.Name, requester, gated...); err != nil {
			return err
		}
	}
	// Its model, asked for at each call (E-201): a change counts in running
	// tasks too, and no task asks for a model nobody names.
	writeJSON(w, http.StatusOK, struct {
		cell.ModelsView
		BudgetReached string `json:"budgetReached"`
		AgentModel    string `json:"agentModel,omitempty"`
	}{v, reached, m})
	return nil
}

// modelFor is the model agent a calls in task: the task's, its own, or ""
// for the cell's (E-280).
func (s *Server) modelFor(ctx context.Context, a *cellv1.Agent, task string) (string, error) {
	var t cellv1.Task
	if task != "" {
		// A task gone takes no more calls: its agent's model counts.
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: task}, &t); client.IgnoreNotFound(err) != nil {
			return "", err
		}
	}
	return cmp.Or(t.Spec.Model, modelOf(a, "")), nil
}

// checkModel checks a model an agent or a task names: empty for the
// cell's, a model the cell runs, or <provider>/<model> of a provider set
// (E-280).
func checkModel(name string, v cell.ModelsView) error {
	switch {
	case name == "":
		return nil
	case name == cell.ModelAlias:
		return errorf(http.StatusBadRequest, "model: %s is reserved; leave it empty for the cell's model", cell.ModelAlias)
	case strings.HasPrefix(name, cell.LocalModelPrefix) && !cell.LocalModelName.MatchString(strings.TrimPrefix(name, cell.LocalModelPrefix)):
		return errorf(http.StatusBadRequest, "model: %s<name> is a model the cell runs, its name lowercase letters, digits and dashes", cell.LocalModelPrefix)
	case v.Settings().Names(name):
		return nil
	}
	var names []string
	for _, p := range v.Providers {
		if p.Provider != cell.ProviderCell {
			names = append(names, p.Name)
		}
	}
	return errorf(http.StatusBadRequest, "model: <provider>/<model> of a provider set (%s), or a model the cell runs (%s<name>); empty for the cell's model", strings.Join(names, ", "), cell.LocalModelPrefix)
}

// models is the providers, and the version of the settings they are of:
// the ones an admin saved until the operator tells them or a later version
// (one bootstrap wrote, say), then what the operator tells.
func (s *Server) models(ctx context.Context) (cell.ModelsView, string, error) {
	v, version, err := s.told(ctx)
	if err != nil {
		return v, version, err
	}
	s.savedMu.Lock()
	defer s.savedMu.Unlock()
	if s.saved != nil {
		if c, cerr := resourceversion.CompareResourceVersion(version, s.saved.at); version != s.saved.at && (cerr != nil || c < 0) {
			return s.saved.view, s.saved.at, nil
		}
		s.saved = nil
	}
	return v, version, nil
}

// told reads what the operator tells about the providers, and the version
// of the settings it told it from; until it told anything, there is none.
func (s *Server) told(ctx context.Context) (cell.ModelsView, string, error) {
	v := cell.ModelsView{Providers: []cell.ProviderView{}}
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus}, &cm)
	if apierrors.IsNotFound(err) {
		return v, "", nil
	}
	if err != nil {
		return v, "", err
	}
	if err := json.Unmarshal([]byte(cm.Data[cell.ModelsStatusKey]), &v); err != nil {
		return v, "", fmt.Errorf("ConfigMap %s: %w", cell.ModelsStatus, err)
	}
	return v, cm.Data[cell.ModelsVersionKey], nil
}

type modelsRequest struct {
	// Name names the provider: its models are <name>/<model>. Empty: its
	// type, open for the cell's.
	Name     string `json:"name"`
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl"`
	Model    string `json:"model"`
	// APIKey empty keeps the key set before, for the same provider and
	// address.
	APIKey string `json:"apiKey"`
}

// provider is the request's provider, checked as far as it goes without
// the cell.
func (req modelsRequest) provider() (cell.ModelProvider, error) {
	req.BaseURL = strings.TrimSuffix(req.BaseURL, "/")
	if req.Provider == "" || req.Provider == cell.ProviderAnthropic {
		// The gateway adds the Anthropic API's /v1 itself.
		req.BaseURL = strings.TrimSuffix(req.BaseURL, "/v1")
	}
	p := cell.ModelProvider{Name: req.Name, Provider: req.Provider, BaseURL: req.BaseURL, Model: req.Model, APIKey: req.APIKey}.WithDefaults()
	if p.Name == "" {
		p.Name = p.Provider
		if p.Provider == cell.ProviderCell {
			p.Name = "open"
		}
	}
	if err := p.Check(); err != nil {
		return p, errorf(http.StatusBadRequest, "%v", err)
	}
	return p, nil
}

// anthropicAddress is a provider's address, Anthropic's own for none.
func anthropicAddress(kind, u string) string {
	if u == "" && kind == cell.ProviderAnthropic {
		return anthropicURL
	}
	return u
}

// setModels adds a provider or changes one, by its name (E-280).
func (s *Server) setModels(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req modelsRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	p, err := req.provider()
	if err != nil {
		return err
	}
	before, version, err := s.models(r.Context())
	if err != nil {
		return err
	}
	next := before.Settings()
	var old *cell.ProviderView
	if i := slices.IndexFunc(before.Providers, func(x cell.ProviderView) bool { return x.Name == p.Name }); i >= 0 {
		old = &before.Providers[i]
		next.Providers[i] = p
	} else {
		next.Providers = append(next.Providers, p)
	}
	if err := next.Check(); err != nil {
		return errorf(http.StatusBadRequest, "%v", err)
	}
	// While a budget applies, agents wait on a model without a price (E-169).
	b, err := s.budget(r.Context())
	if err != nil {
		return err
	}
	var agents cellv1.AgentList
	if err := s.Kube.List(r.Context(), &agents); err != nil {
		return err
	}
	if err := b.checkFor(agents.Items, next.View()); err != nil {
		return errorf(http.StatusBadRequest, "budget: %v; set its price under Budget first", err)
	}
	// An agent's own model is one of its provider's (E-201): another
	// provider, or another server behind the same API, may not know it.
	moved := old != nil && (old.Provider != p.Provider || anthropicAddress(old.Provider, old.BaseURL) != anthropicAddress(p.Provider, p.BaseURL))
	if moved {
		if err := s.unused(r.Context(), agents.Items, *old); err != nil {
			return err
		}
	}
	// A key stays only with its provider and address: a key that follows a
	// new address would go wherever an admin points it. The status may lag
	// behind the settings, so the key is kept only on top of the version the
	// status was made from.
	keep := p.APIKey == "" && old != nil && !moved && version != ""
	if p.APIKey == "" && p.Provider == cell.ProviderAnthropic && !keep {
		return errorf(http.StatusBadRequest, "apiKey: the provider's key")
	}
	// A kept key was checked when it was set; a new one is checked now. The
	// open model in the cell has none and starts once it is set.
	if !keep && p.Provider != cell.ProviderCell {
		check := s.CheckModels
		if check == nil {
			check = checkModels
		}
		if err := check(r.Context(), p); err != nil {
			return errorf(http.StatusBadRequest, "model provider check failed: %v", err)
		}
	}
	f := p.Name + "."
	data := map[string]any{f + "provider": []byte(p.Provider), f + "model": []byte(p.Model), f + "baseUrl": nil}
	if p.BaseURL != "" {
		data[f+"baseUrl"] = []byte(p.BaseURL)
	}
	switch {
	case p.APIKey != "":
		data[f+"apiKey"] = []byte(p.APIKey)
	case !keep:
		// Another provider's or address's key must not go to this one.
		data[f+"apiKey"] = nil
	}
	if old == nil {
		data[cell.ModelsOrder] = []byte(order(next))
	}
	return s.writeModels(w, r, data, version, before, next)
}

// order is the providers' names in their order, as key ModelsOrder holds
// them.
func order(m cell.Models) string {
	var names []string
	for _, p := range m.Providers {
		names = append(names, p.Name)
	}
	return strings.Join(names, " ")
}

// unused refuses a change of provider p while an agent's own model is one
// of p's: its calls would go where its model may not be.
func (s *Server) unused(ctx context.Context, agents []cellv1.Agent, p cell.ProviderView) error {
	uses := func(m string) bool { return strings.HasPrefix(m, p.Name+"/") }
	if p.Provider == cell.ProviderCell {
		// A Model of the open model's name runs it without a provider (E-230).
		err := s.Kube.Get(ctx, client.ObjectKey{Name: strings.TrimPrefix(cell.OpenModel, cell.LocalModelPrefix)}, &cellv1.Model{})
		if err == nil {
			return nil
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		uses = func(m string) bool { return m == cell.OpenModel }
	}
	var own []string
	for i := range agents {
		if uses(agents[i].Spec.Model) {
			own = append(own, agents[i].Name)
		}
	}
	if len(own) > 0 {
		return errorf(http.StatusBadRequest, "provider %s: agents %s use its models; give them another model under Agents first", p.Name, strings.Join(own, ", "))
	}
	return nil
}

// writeModels writes data into the settings by merge patch, on top of the
// version the providers were read at: the order and a kept key are of it.
func (s *Server) writeModels(w http.ResponseWriter, r *http.Request, data map[string]any, version string, before cell.ModelsView, next cell.Models) error {
	body := map[string]any{"data": data}
	if version != "" {
		body["metadata"] = map[string]any{"resourceVersion": version}
	}
	patch, err := json.Marshal(body)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelSettings}}
	// One save at a time: the saved view is of the last write.
	s.savedMu.Lock()
	defer s.savedMu.Unlock()
	err = s.Kube.Patch(r.Context(), secret, client.RawPatch(types.MergePatchType, patch))
	if version != "" && (apierrors.IsConflict(err) || apierrors.IsNotFound(err)) {
		return errorf(http.StatusConflict, "the model providers changed meanwhile: open them again, and give a key again")
	}
	if apierrors.IsNotFound(err) {
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{}
		for k, v := range data {
			if b, ok := v.([]byte); ok {
				secret.Data[k] = b
			}
		}
		err = s.Kube.Create(r.Context(), secret)
	}
	if err != nil {
		return err
	}
	// Unchanged settings run as the operator tells. Changed ones are
	// pending until the operator tells them (E-211): agents take no task
	// and running tasks wait, also when another save got to the gateway in
	// between.
	v := before
	if secret.ResourceVersion != version {
		v = next.View()
		v.Configured, v.Pending = false, len(next.Providers) > 0
		s.saved = &savedModels{at: secret.ResourceVersion, view: v}
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// removeModelProvider takes a provider out (E-280); calls to the cell's
// model go to the next one.
func (s *Server) removeModelProvider(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	before, version, err := s.models(r.Context())
	if err != nil {
		return err
	}
	i := slices.IndexFunc(before.Providers, func(x cell.ProviderView) bool { return x.Name == name })
	if i < 0 {
		return errorf(http.StatusNotFound, "there is no provider %s", name)
	}
	next := before.Settings()
	next.Providers = slices.Delete(next.Providers, i, i+1)
	if err := next.Check(); err != nil {
		return errorf(http.StatusBadRequest, "%v; change it first", err)
	}
	var agents cellv1.AgentList
	if err := s.Kube.List(r.Context(), &agents); err != nil {
		return err
	}
	if err := s.unused(r.Context(), agents.Items, before.Providers[i]); err != nil {
		return err
	}
	data := map[string]any{cell.ModelsOrder: []byte(order(next))}
	if len(next.Providers) == 0 {
		data[cell.ModelsOrder] = nil
	}
	for _, f := range []string{"provider", "baseUrl", "model", "apiKey"} {
		data[name+"."+f] = nil
	}
	return s.writeModels(w, r, data, version, before, next)
}

type routingRequest struct {
	// Order names every provider once: the first serves the cell's model.
	Order []string `json:"order"`
	// TokensPerHour limits each agent and app; 0 means no limit.
	TokensPerHour int64             `json:"tokensPerHour"`
	LongContext   *cell.LongContext `json:"longContext"`
}

// setModelRouting sets how calls go to the providers (E-280): their order,
// the model for long conversations and the tokens per hour.
func (s *Server) setModelRouting(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req routingRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	before, version, err := s.models(r.Context())
	if err != nil {
		return err
	}
	next := before.Settings()
	if req.Order != nil {
		var sorted []cell.ModelProvider
		for _, name := range req.Order {
			if p := next.Provider(name); p != nil && !slices.ContainsFunc(sorted, func(x cell.ModelProvider) bool { return x.Name == name }) {
				sorted = append(sorted, *p)
			}
		}
		if len(sorted) != len(req.Order) || len(sorted) != len(next.Providers) {
			return errorf(http.StatusBadRequest, "order: name each provider once: %s", order(next))
		}
		next.Providers = sorted
	}
	next.TokensPerHour, next.LongContext = req.TokensPerHour, cell.LongContext{}
	if req.LongContext != nil {
		next.LongContext = *req.LongContext
	}
	if err := next.Check(); err != nil {
		return errorf(http.StatusBadRequest, "%v", err)
	}
	b, err := s.budget(r.Context())
	if err != nil {
		return err
	}
	var agents cellv1.AgentList
	if err := s.Kube.List(r.Context(), &agents); err != nil {
		return err
	}
	if err := b.checkFor(agents.Items, next.View()); err != nil {
		return errorf(http.StatusBadRequest, "budget: %v; set its price under Budget first", err)
	}
	data := map[string]any{cell.ModelsTokensPerHour: nil, cell.ModelsLongContextModel: nil, cell.ModelsLongContextTokens: nil}
	if len(next.Providers) > 0 {
		data[cell.ModelsOrder] = []byte(order(next))
	}
	if next.TokensPerHour > 0 {
		data[cell.ModelsTokensPerHour] = []byte(strconv.FormatInt(next.TokensPerHour, 10))
	}
	if lc := next.LongContext; lc.Model != "" {
		data[cell.ModelsLongContextModel], data[cell.ModelsLongContextTokens] = []byte(lc.Model), []byte(strconv.FormatInt(lc.Tokens, 10))
	}
	return s.writeModels(w, r, data, version, before, next)
}

// modelsUsage tells the tokens each account used, from the gateway's
// metrics: they count since the gateway last started.
func (s *Server) modelsUsage(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ts, err := s.gatewayTokens(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": perAccount(ts)})
	return nil
}

// gatewayTokens reads the gateway's token sums by account and model.
func (s *Server) gatewayTokens(ctx context.Context) (map[series]sums, error) {
	u := s.ModelsMetrics
	if u == "" {
		u = cell.ModelsMetricsURL
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errorf(http.StatusServiceUnavailable, "the model gateway does not answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, errorf(http.StatusServiceUnavailable, "the model gateway answered %d", res.StatusCode)
	}
	ts, err := tokenSeries(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("model gateway metrics: %w", err)
	}
	return ts, nil
}

// AccountUsage is the tokens one account used.
type AccountUsage struct {
	Account      string `json:"account"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
}

// series is one account's calls to one model; sums are its input and
// output tokens.
type (
	series struct{ account, model string }
	sums   struct{ input, output int64 }
)

var metricLabel = regexp.MustCompile(`(\w+)="((?:[^"\\]|\\.)*)"`)

// tokenSeries sums the gateway's token histogram per account and model,
// over routes. The model is the one that answered, else the one asked for.
func tokenSeries(in io.Reader) (map[series]sums, error) {
	const name = "agentgateway_gen_ai_client_token_usage_sum{"
	out := map[series]sums{}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), name)
		if !ok {
			continue
		}
		i := strings.LastIndex(line, "} ")
		if i < 0 {
			return nil, fmt.Errorf("unreadable line %q", sc.Text())
		}
		f := strings.Fields(line[i+2:])
		if len(f) == 0 {
			return nil, fmt.Errorf("unreadable line %q", sc.Text())
		}
		v, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			return nil, fmt.Errorf("unreadable line %q", sc.Text())
		}
		labels := map[string]string{}
		for _, m := range metricLabel.FindAllStringSubmatch(line[:i], -1) {
			labels[m[1]] = m[2]
		}
		// Requests without a known key are refused before they reach a model.
		if labels["account"] == "" {
			continue
		}
		k := series{labels["account"], cmp.Or(labels["gen_ai_response_model"], labels["gen_ai_request_model"])}
		t := out[k]
		switch labels["gen_ai_token_type"] {
		case "input":
			t.input += int64(v)
		case "output":
			t.output += int64(v)
		}
		out[k] = t
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// perAccount sums the series per account, over models, sorted by account.
func perAccount(ts map[series]sums) []AccountUsage {
	by := map[string]*AccountUsage{}
	for k, t := range ts {
		a := by[k.account]
		if a == nil {
			a = &AccountUsage{Account: k.account}
			by[k.account] = a
		}
		a.InputTokens += t.input
		a.OutputTokens += t.output
	}
	out := make([]AccountUsage, 0, len(by))
	for _, a := range by {
		out = append(out, *a)
	}
	slices.SortFunc(out, func(a, b AccountUsage) int { return strings.Compare(a.Account, b.Account) })
	return out
}

// checkModels lists the provider's models with the key. Only the status
// goes back: the provider's answer could hold the key.
const anthropicURL = "https://api.anthropic.com"

func checkModels(ctx context.Context, p cell.ModelProvider) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	base := p.BaseURL
	if base == "" {
		base = anthropicURL
	}
	path := "/models"
	if p.Provider == cell.ProviderAnthropic {
		path = "/v1/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	switch {
	case p.Provider == cell.ProviderAnthropic:
		req.Header.Set("x-api-key", p.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	case p.APIKey != "":
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%s refused the key (%d)", req.URL.Host, res.StatusCode)
	case res.StatusCode/100 != 2:
		return fmt.Errorf("%s answered %d", req.URL.Host, res.StatusCode)
	}
	return nil
}

// checkTaskModel checks the model a task asks for: one the cell reaches
// and, while a budget bounds agents, with a price (E-169), whichever agent
// takes the task.
func (s *Server) checkTaskModel(ctx context.Context, model string) error {
	v, _, err := s.models(ctx)
	if err != nil {
		return err
	}
	if err := checkModel(model, v); err != nil {
		return err
	}
	b, err := s.budget(ctx)
	if err != nil {
		return err
	}
	if _, ok := b.price(cell.ProviderModel(model)); !ok && (b.Monthly > 0 || len(b.Agents) > 0) {
		return errorf(http.StatusBadRequest, "model: no price for %s while a budget bounds the agents; an admin sets one under Budget first", cell.ProviderModel(model))
	}
	return nil
}
