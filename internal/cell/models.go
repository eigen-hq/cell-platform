package cell

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// ModelKeysStopped is the annotation on ConfigMap ModelKeys with the keys
// from outside that reached their budget, space separated (E-232): the
// gateway refuses them. Only the API sets it.
var ModelKeysStopped = cellv1.GroupVersion.Group + "/stopped"

// ModelAppsStopped is the annotation on ConfigMap ModelKeys with the apps
// that reached their model budget, space separated (E-283): the gateway
// refuses their key. Only the API sets it.
var ModelAppsStopped = cellv1.GroupVersion.Group + "/stopped-apps"

// The model gateway (E-80). Every agent reaches its model through one
// gateway in the cell; the provider's key stays there. Bootstrap or the API
// writes the provider into Secret ModelSettings; the operator renders the
// gateway's configuration into Secret ModelsSecret, which only the gateway
// mounts, and tells what is set, without the key, in ConfigMap ModelsStatus.
// The API never reads ModelSettings back. Each agent proves itself to the
// gateway with its own key (Secret of its account, key AgentModelKey); the
// gateway holds only its hash.
const (
	ModelSettings = "cell-agent-llm"
	ModelsSecret  = "cell-models"
	ModelsStatus  = "cell-models-status"
	// ModelsStatusKey holds a ModelsView as JSON.
	ModelsStatusKey = "models.json"
	// ModelsVersionKey holds the resourceVersion of ModelSettings the status
	// was made from: a kept key is written only on top of that version.
	ModelsVersionKey = "settingsVersion"
	AgentModelKey    = "modelKey"
	// AppModelsSecret holds an app's key to the gateway (key AppModelsKey)
	// in the app's namespace (E-81).
	AppModelsSecret = "cell-models"
	AppModelsKey    = "apiKey"
	// Budget holds what agents may spend on models (E-169), as JSON in key
	// BudgetKey; only the API writes it.
	Budget    = "cell-budget"
	BudgetKey = "budget.json"
	// BudgetWarnedKey holds the warnings sent this month, space separated.
	BudgetWarnedKey = "warned"
	// ModelsMetricsURL is the gateway's Prometheus endpoint: tokens per
	// account since the gateway started.
	ModelsMetricsURL = "http://cell-models.cell-system.svc.cluster.local:15020/metrics"
	// ModelsURL is where agents reach the gateway; it speaks the Anthropic
	// Messages API and the OpenAI-compatible one.
	ModelsURL = "http://cell-models.cell-system.svc.cluster.local"
	// ModelKeys is the ConfigMap with the keys clients outside the cell
	// reach the gateway with, at ModelsSubdomain (E-231): per name the
	// key's sha256 hash, when it was made and by whom, space separated.
	// Only the API writes it; the key itself is shown once.
	ModelKeys = "cell-model-keys"
	// ClientPrefix starts the gateway account of a key from outside.
	ClientPrefix = "client-"
	// AppAccountPrefix starts the gateway account of an app (E-81).
	AppAccountPrefix = "app-"
	ModelsSubdomain  = "models"
	// ModelAlias is the model name agents ask for; the gateway sends the
	// configured model.
	ModelAlias = "default"

	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
	// ProviderCell is the open model the cell runs itself (E-211): model
	// OpenModel, served by Deployment OpenModelName at OpenModelURL.
	ProviderCell  = "cell"
	OpenModel     = "cell-qwen3-4b-instruct-2507"
	OpenModelName = "cell-llm"
	OpenModelURL  = "http://cell-llm.cell-system.svc.cluster.local/v1"
	// DefaultModel is the Anthropic model without one set (E-33).
	DefaultModel = "claude-opus-5-5"
)

// ModelPrefix and a Model's name name the StatefulSet and the Service of
// its copies in the system namespace (E-230).
const ModelPrefix = "cell-model-"

// LocalModelPrefix starts the gateway's name of every model the cell runs:
// cell- and a Model's name, and OpenModel. No such name reaches a hosted
// provider, even when no model of that name runs (E-230).
const LocalModelPrefix = "cell-"

// LocalModelName matches a Model's name, as its resource checks it.
var LocalModelName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ModelURL is where the gateway reaches a Model's copies.
func ModelURL(name string) string {
	return "http://" + ModelPrefix + name + "." + SystemNamespace + ".svc.cluster.local/v1"
}

// ModelsView is what the cell tells about its model providers (E-280).
type ModelsView struct {
	Configured bool `json:"configured"`
	// Pending tells a provider is set that the gateway does not run yet
	// (E-211): agents take no task, and running tasks wait.
	Pending bool `json:"pending,omitempty"`
	// Model is the cell's model, the one agents get as ModelAlias: the
	// first provider's, by its gateway name.
	Model string `json:"model,omitempty"`
	// Providers in their order: the first serves the cell's model, the
	// others take over in turn while the ones before fail.
	Providers []ProviderView `json:"providers"`
	// TokensPerHour limits each agent and app; 0 means no limit.
	TokensPerHour int64 `json:"tokensPerHour,omitempty"`
	// LongContext takes an agent's conversation once it outgrows the
	// window of the model it calls.
	LongContext *LongContext `json:"longContext,omitempty"`
}

// ProviderView is a provider without its key.
type ProviderView struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl,omitempty"`
	Model    string `json:"model"`
}

// LongContext is the model for long conversations and how many tokens it
// takes.
type LongContext struct {
	Model  string `json:"model"`
	Tokens int64  `json:"tokens"`
}

// ModelProvider is one provider in ModelSettings: its models are
// <Name>/<model> in the gateway (E-280).
type ModelProvider struct {
	Name, Provider, BaseURL, APIKey, Model string
}

// Models is what Secret ModelSettings holds: one data key per field, so
// the API changes a field by merge patch without reading the Secret. Key
// ModelsOrder names the providers in their order; a provider's fields are
// <name>.provider, .baseUrl, .model and .apiKey.
type Models struct {
	Providers     []ModelProvider
	TokensPerHour int64
	LongContext   LongContext
}

const (
	ModelsOrder             = "order"
	ModelsTokensPerHour     = "tokensPerHour"
	ModelsLongContextModel  = "longContext.model"
	ModelsLongContextTokens = "longContext.tokens"
)

// ProviderName matches a provider's name: no slash, so a gateway name
// splits at its first one, and nothing a name of the cell's own starts
// with.
var ProviderName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,22}[a-z0-9])?$`)

// ReadModels reads Secret ModelSettings' data.
func ReadModels(data map[string][]byte) Models {
	var m Models
	for _, name := range strings.Fields(string(data[ModelsOrder])) {
		f := func(k string) string { return string(data[name+"."+k]) }
		p := ModelProvider{Name: name, Provider: f("provider"), BaseURL: f("baseUrl"), APIKey: f("apiKey"), Model: f("model")}
		m.Providers = append(m.Providers, p.WithDefaults())
	}
	// An unreadable number is caught by Check.
	number := func(k string) int64 {
		n, _ := strconv.ParseInt(string(data[k]), 10, 64)
		if len(data[k]) > 0 && n <= 0 {
			n = -1
		}
		return n
	}
	m.TokensPerHour = number(ModelsTokensPerHour)
	m.LongContext = LongContext{Model: string(data[ModelsLongContextModel]), Tokens: number(ModelsLongContextTokens)}
	return m
}

// WithDefaults fills in what a provider without it gets: Anthropic, and
// its type's model.
func (p ModelProvider) WithDefaults() ModelProvider {
	if p.Provider == "" {
		p.Provider = ProviderAnthropic
	}
	if p.Model == "" && p.Provider == ProviderAnthropic {
		p.Model = DefaultModel
	}
	if p.Model == "" && p.Provider == ProviderCell {
		p.Model = OpenModel
	}
	return p
}

// Check tells what is wrong with the provider, or nil.
func (p ModelProvider) Check() error {
	if !ProviderName.MatchString(p.Name) || p.Name == ModelAlias || strings.HasPrefix(p.Name, "cell") {
		return fmt.Errorf("name: lowercase letters, digits and dashes, up to 24, not %s and not starting with cell", ModelAlias)
	}
	switch p.Provider {
	case ProviderAnthropic, ProviderOpenAI:
		if strings.HasPrefix(p.Model, LocalModelPrefix) {
			return fmt.Errorf("model: names starting with %s are the cell's own models", LocalModelPrefix)
		}
	case ProviderCell:
		if p.Model != OpenModel || p.BaseURL != "" || p.APIKey != "" {
			return fmt.Errorf("provider %s: runs %s in the cell, without address or key", ProviderCell, OpenModel)
		}
	default:
		return fmt.Errorf("provider: %s, %s or %s", ProviderAnthropic, ProviderOpenAI, ProviderCell)
	}
	if p.Model == "" {
		return fmt.Errorf("model: the provider's model name")
	}
	if p.Provider == ProviderOpenAI && p.BaseURL == "" {
		return fmt.Errorf("baseUrl: the address of the OpenAI-compatible API, such as https://api.openai.com/v1")
	}
	if p.BaseURL != "" {
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("baseUrl: an http(s) address such as https://models.example.com/v1")
		}
	}
	return nil
}

// Check tells what is wrong with the settings, or nil.
func (m Models) Check() error {
	seen := map[string]bool{}
	open := false
	for _, p := range m.Providers {
		if err := p.Check(); err != nil {
			return fmt.Errorf("provider %s: %w", p.Name, err)
		}
		if seen[p.Name] {
			return fmt.Errorf("provider %s: named twice", p.Name)
		}
		if p.Provider == ProviderCell && open {
			return fmt.Errorf("provider %s: the open model runs once", p.Name)
		}
		seen[p.Name], open = true, open || p.Provider == ProviderCell
	}
	if m.TokensPerHour < 0 {
		return fmt.Errorf("tokensPerHour: a whole number above 0, or none")
	}
	lc := m.LongContext
	if lc.Tokens < 0 || (lc.Model == "") != (lc.Tokens == 0) {
		return fmt.Errorf("longContext: a model and the tokens it takes, above 0, or neither")
	}
	if lc.Model != "" && !m.Names(lc.Model) {
		return fmt.Errorf("longContext.model: <provider>/<model> of a provider set, or a model the cell runs (%s<name>)", LocalModelPrefix)
	}
	return nil
}

// Names tells whether name is a model the settings reach by name: one of a
// provider set (<provider>/<model>) or of the cell's own (cell-<name>).
func (m Models) Names(name string) bool {
	if strings.HasPrefix(name, LocalModelPrefix) {
		return LocalModelName.MatchString(strings.TrimPrefix(name, LocalModelPrefix))
	}
	p, model, ok := strings.Cut(name, "/")
	return ok && model != "" && m.Provider(p) != nil && m.Provider(p).Provider != ProviderCell
}

// Provider is the provider of that name, or nil.
func (m Models) Provider(name string) *ModelProvider {
	for i := range m.Providers {
		if m.Providers[i].Name == name {
			return &m.Providers[i]
		}
	}
	return nil
}

// Gateway is the gateway's name of the provider's model.
func (p ModelProvider) Gateway() string {
	if p.Provider == ProviderCell {
		return p.Model
	}
	return p.Name + "/" + p.Model
}

// Hosted tells a provider of the internet is set: it has a key, or an
// OpenAI-compatible address that may need none.
func (p ModelProvider) Hosted() bool {
	return p.Provider != ProviderCell && (p.APIKey != "" || p.Provider == ProviderOpenAI && p.BaseURL != "")
}

// ProviderModel is the provider's own name of a model the gateway names
// <provider>/<model>, which its prices go by; other names are their own.
// Only for names that start with a provider: some providers' model names
// hold a slash.
func ProviderModel(name string) string {
	if _, m, ok := strings.Cut(name, "/"); ok {
		return m
	}
	return name
}

// Chain is the gateway names of the providers' models in their order: the
// cell's model, then the ones that take over.
func (m Models) Chain() []string {
	out := make([]string, 0, len(m.Providers))
	for _, p := range m.Providers {
		out = append(out, p.Gateway())
	}
	return out
}

// View is the settings without keys. A hosted provider is configured once
// set, the open model in the cell once it runs, which the operator tells.
func (m Models) View() ModelsView {
	v := ModelsView{Providers: []ProviderView{}, TokensPerHour: max(m.TokensPerHour, 0)}
	for i, p := range m.Providers {
		if i == 0 {
			v.Model = p.Gateway()
		}
		v.Configured = v.Configured || p.Hosted()
		v.Providers = append(v.Providers, ProviderView{Name: p.Name, Provider: p.Provider, BaseURL: p.BaseURL, Model: p.Model})
	}
	if m.LongContext.Model != "" {
		lc := m.LongContext
		v.LongContext = &lc
	}
	return v
}

// Settings are the settings v tells, without keys.
func (v ModelsView) Settings() Models {
	m := Models{TokensPerHour: v.TokensPerHour}
	for _, p := range v.Providers {
		m.Providers = append(m.Providers, ModelProvider{Name: p.Name, Provider: p.Provider, BaseURL: p.BaseURL, Model: p.Model})
	}
	if v.LongContext != nil {
		m.LongContext = *v.LongContext
	}
	return m
}

// ModelsRoom is the ConfigMap in the system namespace where the operator
// tells what memory each machine has for new copies of a model (E-281),
// under ModelsRoomKey.
const (
	ModelsRoom    = "cell-models-room"
	ModelsRoomKey = "room.json"
)

// MachineRoom is the memory a machine offers pods and the memory the pods
// on it ask for: the scheduler places a copy where the difference holds
// it.
type MachineRoom struct {
	Name string `json:"name"`
	// Memory is what the machine offers pods, in bytes.
	Memory int64 `json:"memory"`
	// Requested is what the pods on it ask for, in bytes.
	Requested int64 `json:"requested"`
	// Open: ready and taking new pods.
	Open bool `json:"open"`
	// Models are the bytes the copies of each model the cell runs ask for
	// there, by the name clients ask for (cell- and its name).
	Models map[string]int64 `json:"models,omitempty"`
}
