package main

import "testing"

func TestTrim(t *testing.T) {
	list := `{
 "sample_spec": {"litellm_provider": "one of https://docs.litellm.ai/docs/providers", "mode": "one of chat"},
 "claude-x": {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 3e-06, "output_cost_per_token": 1.5e-05,
  "cache_read_input_token_cost": 3e-07, "cache_creation_input_token_cost": 3.75e-06, "max_tokens": 8192},
 "gpt-y": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 2.5e-06, "output_cost_per_token": 1e-05},
 "text-embedding-z": {"litellm_provider": "openai", "mode": "embedding", "input_cost_per_token": 1e-07},
 "azure/gpt-y": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-06, "output_cost_per_token": 1e-06},
 "other-model": {"litellm_provider": "mistral", "mode": "chat", "input_cost_per_token": 1e-06, "output_cost_per_token": 1e-06},
 "unpriced": {"litellm_provider": "anthropic", "mode": "chat"}
}`
	got, err := Trim([]byte(list))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got["anthropic"]) != 1 || len(got["openai"]) != 1 {
		t.Fatalf("kept: %v", got)
	}
	if p := got["anthropic"]["claude-x"]; p != (Price{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}) {
		t.Errorf("claude-x: %+v", p)
	}
	if p := got["openai"]["gpt-y"]; p != (Price{Input: 2.5, Output: 10}) {
		t.Errorf("gpt-y: %+v", p)
	}
}
