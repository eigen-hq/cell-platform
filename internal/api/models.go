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

// The model provider (E-80): an admin sets it, the API checks the key
// against the provider and writes it; the operator configures the gateway.
// The API never reads the key back.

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
	if name := r.URL.Query().Get("task"); name != "" {
		if err := s.stillFor(r.Context(), name); err != nil {
			return err
		}
	}
	// An agent on a model the cell runs waits for that model, not for the
	// provider (E-230); the open model is the provider's.
	if m := modelOf(a, ""); strings.HasPrefix(m, cell.LocalModelPrefix) {
		name := strings.TrimPrefix(m, cell.LocalModelPrefix)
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
		case m != cell.OpenModel || v.Provider != cell.ProviderCell:
			v.Configured, v.Pending = false, false
		}
	}
	// An agent asks before each model call whether it may (E-169).
	reached := ""
	if v.Configured || v.Pending {
		if reached, err = s.budgetReached(r.Context(), a.Name, modelOf(a, v.Model)); err != nil {
			return err
		}
	}
	// Its model of its own, asked for at each call (E-201): a change counts
	// in running tasks too, and no task asks for a model nobody names.
	writeJSON(w, http.StatusOK, struct {
		cell.ModelsView
		BudgetReached string `json:"budgetReached"`
		AgentModel    string `json:"agentModel,omitempty"`
	}{v, reached, modelOf(a, "")})
	return nil
}

// models is the provider, and the version of the settings it is of: the
// one an admin saved until the operator tells it or a later version (one
// bootstrap wrote, say), then what the operator tells.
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

// told reads what the operator tells about the provider, and the version
// of the settings it told it from; until it told anything, there is none.
func (s *Server) told(ctx context.Context) (cell.ModelsView, string, error) {
	var v cell.ModelsView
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
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl"`
	Model    string `json:"model"`
	// APIKey empty keeps the key set before, for the same provider and
	// address.
	APIKey string `json:"apiKey"`
	// TokensPerHour limits each agent and app; 0 means no limit.
	TokensPerHour int64 `json:"tokensPerHour"`
}

// provider is the request's provider, checked as far as it goes without
// the cell.
func (req modelsRequest) provider() (cell.ModelProvider, error) {
	req.BaseURL = strings.TrimSuffix(req.BaseURL, "/")
	if req.Provider == "" || req.Provider == cell.ProviderAnthropic {
		// The gateway adds the Anthropic API's /v1 itself.
		req.BaseURL = strings.TrimSuffix(req.BaseURL, "/v1")
	}
	limit := []byte(nil)
	if req.TokensPerHour != 0 {
		limit = []byte(strconv.FormatInt(req.TokensPerHour, 10))
	}
	p := cell.ReadModelProvider(map[string][]byte{"provider": []byte(req.Provider), "baseUrl": []byte(req.BaseURL), "model": []byte(req.Model), "apiKey": []byte(req.APIKey), "tokensPerHour": limit})
	if err := p.Check(); err != nil {
		return p, errorf(http.StatusBadRequest, "%v", err)
	}
	if p.Provider == cell.ProviderOpenAI && p.BaseURL == "" {
		return p, errorf(http.StatusBadRequest, "baseUrl: the address of the OpenAI-compatible API, such as https://api.openai.com/v1")
	}
	return p, nil
}

func (s *Server) setModels(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req modelsRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	p, err := req.provider()
	if err != nil {
		return err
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
	if err := b.checkFor(agents.Items, p.Model); err != nil {
		return errorf(http.StatusBadRequest, "budget: %v; set its price under Budget first", err)
	}
	// A saved provider counts before the operator tells it: an admin sees it
	// and keeps its key.
	before, version, err := s.models(r.Context())
	if err != nil {
		return err
	}
	// A provider is set once the gateway runs it, and while it starts.
	set := before.Configured || before.Pending
	// No address is Anthropic's own.
	address := func(u string) string {
		if u == "" && p.Provider == cell.ProviderAnthropic {
			return anthropicURL
		}
		return u
	}
	// An agent's own model is one of the provider's (E-201): another
	// provider, or another server behind the same API, may not know it. The
	// open model in the cell serves only itself, also on a first setup.
	// The open model has its route only while it is the provider, unless a
	// Model of that name runs it (E-230).
	if p.Provider == cell.ProviderCell || set && (before.Provider != p.Provider || address(before.BaseURL) != address(p.BaseURL)) {
		open := p.Provider != cell.ProviderCell
		if open {
			err := s.Kube.Get(r.Context(), client.ObjectKey{Name: strings.TrimPrefix(cell.OpenModel, cell.LocalModelPrefix)}, &cellv1.Model{})
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			open = err != nil
		}
		var own []string
		for i := range agents.Items {
			if m := modelOf(&agents.Items[i], ""); m != "" && (!strings.HasPrefix(m, cell.LocalModelPrefix) || open && m == cell.OpenModel) {
				own = append(own, agents.Items[i].Name)
			}
		}
		if len(own) > 0 {
			return errorf(http.StatusBadRequest, "provider: agents %s use models of their own; give them the cell's model under Agents first", strings.Join(own, ", "))
		}
	}
	// A key stays only with its provider and address: a key that follows a
	// new address would go wherever an admin points it. The status may lag
	// behind the settings, so the key is kept only on top of the version the
	// status was made from.
	keep := p.APIKey == "" && before.Provider == p.Provider && address(before.BaseURL) == address(p.BaseURL) && version != ""
	if p.APIKey == "" && p.Provider == cell.ProviderAnthropic && (!keep || !set) {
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
	data := map[string]any{"provider": []byte(p.Provider), "model": []byte(p.Model), "baseUrl": nil, "tokensPerHour": nil}
	if p.BaseURL != "" {
		data["baseUrl"] = []byte(p.BaseURL)
	}
	if p.TokensPerHour != 0 {
		data["tokensPerHour"] = []byte(strconv.FormatInt(p.TokensPerHour, 10))
	}
	switch {
	case p.APIKey != "":
		data["apiKey"] = []byte(p.APIKey)
	case !keep:
		// Another provider's or address's key must not go to this one.
		data["apiKey"] = nil
	}
	body := map[string]any{"data": data}
	if keep {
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
	if keep && (apierrors.IsConflict(err) || apierrors.IsNotFound(err)) {
		return errorf(http.StatusConflict, "the provider changed meanwhile: give the key again")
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
	// Unchanged settings run as the operator tells. Changed ones are pending
	// until the operator tells them (E-211): agents take no task and running
	// tasks wait, also when another save got to the gateway in between.
	v := before
	if secret.ResourceVersion != version {
		v = p.View()
		v.Configured, v.Pending = false, true
		s.saved = &savedModels{at: secret.ResourceVersion, view: v}
	}
	writeJSON(w, http.StatusOK, v)
	return nil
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
