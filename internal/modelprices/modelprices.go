// Package modelprices holds the price list of the models the platform runs,
// taken from LiteLLM (MIT, see LICENSE-LiteLLM) and fixed in each release
// (E-177). Regenerate it with make model-prices.
package modelprices

import (
	_ "embed"
	"encoding/json"
)

//go:embed prices.json
var file []byte

// List is the content of prices.json: prices per million tokens, by provider
// and model name.
type List struct {
	Source string                      `json:"source"`
	Commit string                      `json:"commit"`
	Prices map[string]map[string]Price `json:"prices"`
}

// Price is what a model costs per million tokens.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead,omitempty"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
}

// Get reads the embedded list.
func Get() (List, error) {
	var l List
	err := json.Unmarshal(file, &l)
	return l, err
}
