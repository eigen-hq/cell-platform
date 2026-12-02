package api

import "testing"

func TestModelPrices(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("GET", "/v0/models/prices", "viewer", nil); code != 403 {
		t.Errorf("a viewer reads the price list: %d", code)
	}
	code, body := h.do("GET", "/v0/models/prices", "admin", nil)
	if code != 200 {
		t.Fatalf("get: %d %v", code, body)
	}
	if field(body, "commit") == nil || field(body, "prices", "anthropic", "claude-haiku-4-5", "input") == nil ||
		field(body, "prices", "openai") == nil {
		t.Errorf("list: %v", body)
	}
}
