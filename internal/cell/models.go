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
	ClientPrefix    = "client-"
	ModelsSubdomain = "models"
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

// ModelsView is what the cell tells about its model provider.
type ModelsView struct {
	Configured bool `json:"configured"`
	// Pending tells a provider is set that the gateway does not run yet
	// (E-211): agents take no task, and running tasks wait.
	Pending  bool   `json:"pending,omitempty"`
	Provider string `json:"provider,omitempty"`
	BaseURL  string `json:"baseUrl,omitempty"`
	Model    string `json:"model,omitempty"`
	// TokensPerHour limits each agent and app; 0 means no limit.
	TokensPerHour int64 `json:"tokensPerHour,omitempty"`
}

// ModelProvider is the provider in ModelSettings. Settings written before
// the gateway have only apiKey and model: they are Anthropic.
type ModelProvider struct {
	Provider, BaseURL, APIKey, Model string
	TokensPerHour                    int64
}

// ReadModelProvider reads Secret ModelSettings' data.
func ReadModelProvider(data map[string][]byte) ModelProvider {
	p := ModelProvider{Provider: string(data["provider"]), BaseURL: string(data["baseUrl"]), APIKey: string(data["apiKey"]), Model: string(data["model"])}
	// An unreadable limit is caught by Check.
	p.TokensPerHour, _ = strconv.ParseInt(string(data["tokensPerHour"]), 10, 64)
	if len(data["tokensPerHour"]) > 0 && p.TokensPerHour == 0 {
		p.TokensPerHour = -1
	}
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
	if p.TokensPerHour < 0 {
		return fmt.Errorf("tokensPerHour: a whole number above 0, or none")
	}
	if p.BaseURL != "" {
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("baseUrl: an http(s) address such as https://models.example.com/v1")
		}
	}
	return nil
}

// View is the provider without its key. The open model in the cell is
// configured once it runs, which the operator tells.
func (p ModelProvider) View() ModelsView {
	return ModelsView{Configured: p.APIKey != "" || p.Provider == ProviderOpenAI && p.BaseURL != "", Provider: p.Provider, BaseURL: p.BaseURL, Model: p.Model, TokensPerHour: p.TokensPerHour}
}
