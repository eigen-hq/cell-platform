// Command gen writes internal/modelprices/prices.json from LiteLLM's price
// list at a pinned commit (E-177): go run ./internal/modelprices/gen <commit>.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
)

const raw = "https://raw.githubusercontent.com/BerriAI/litellm/"

// Price is what a model costs per million tokens.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead,omitempty"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
}

type entry struct {
	Provider   string   `json:"litellm_provider"`
	Mode       string   `json:"mode"`
	Input      *float64 `json:"input_cost_per_token"`
	Output     *float64 `json:"output_cost_per_token"`
	CacheRead  *float64 `json:"cache_read_input_token_cost"`
	CacheWrite *float64 `json:"cache_creation_input_token_cost"`
}

// providers are the ones the platform runs (internal/cell/models.go).
var providers = map[string]bool{"anthropic": true, "openai": true}

// perMillion turns a price per token into one per million tokens, rounded so
// that float noise stays out of the file.
func perMillion(v *float64) float64 {
	if v == nil {
		return 0
	}
	return math.Round(*v*1e6*1e6) / 1e6
}

// Trim keeps the chat models of the providers with a price for input and
// output: provider, then model name, then price.
func Trim(list []byte) (map[string]map[string]Price, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(list, &all); err != nil {
		return nil, err
	}
	out := map[string]map[string]Price{}
	for name, r := range all {
		var e entry
		if json.Unmarshal(r, &e) != nil || !providers[e.Provider] || strings.Contains(name, "/") {
			continue // "sample_spec" and the like are not models
		}
		if (e.Mode != "chat" && e.Mode != "responses") || e.Input == nil || e.Output == nil {
			continue
		}
		if out[e.Provider] == nil {
			out[e.Provider] = map[string]Price{}
		}
		out[e.Provider][name] = Price{Input: perMillion(e.Input), Output: perMillion(e.Output),
			CacheRead: perMillion(e.CacheRead), CacheWrite: perMillion(e.CacheWrite)}
	}
	return out, nil
}

func get(url string) ([]byte, error) {
	res, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return io.ReadAll(res.Body)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gen <litellm commit>")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(commit string) error {
	list, err := get(raw + commit + "/model_prices_and_context_window.json")
	if err != nil {
		return err
	}
	licence, err := get(raw + commit + "/LICENSE")
	if err != nil {
		return err
	}
	prices, err := Trim(list)
	if err != nil {
		return err
	}
	if len(prices) != len(providers) {
		return fmt.Errorf("prices for %d of %d providers: the file format changed?", len(prices), len(providers))
	}
	// encoding/json sorts map keys, so the file is the same on every run.
	b, err := json.MarshalIndent(map[string]any{"source": "https://github.com/BerriAI/litellm", "commit": commit, "prices": prices}, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile("internal/modelprices/prices.json", append(b, '\n'), 0o644); err != nil {
		return err
	}
	notice := "The prices in prices.json come from LiteLLM (https://github.com/BerriAI/litellm), MIT licensed:\n\n" + string(licence)
	if err := os.WriteFile("internal/modelprices/LICENSE-LiteLLM", []byte(notice), 0o644); err != nil {
		return err
	}
	n := 0
	names := []string{}
	for p, m := range prices {
		n += len(m)
		names = append(names, p)
	}
	sort.Strings(names)
	fmt.Printf("%d models of %s at %s\n", n, strings.Join(names, ", "), commit)
	return nil
}
