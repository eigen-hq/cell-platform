package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The webhook URLs services give become their service URLs (E-267).
func TestURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://hooks.slack.com/services/T01/B02/abc":                   "slack://hook:T01-B02-abc@webhook",
		"https://discord.com/api/webhooks/123/tok":                       "discord://tok@123",
		"https://chat.googleapis.com/v1/spaces/S/messages?key=k&token=t": "googlechat://chat.googleapis.com/v1/spaces/S/messages?key=k&token=t",
		"https://x.environment.api.powerplatform.com/w?sig=s":            "teams://?host=https%3A%2F%2Fx.environment.api.powerplatform.com%2Fw%3Fsig%3Ds",
		"https://ntfy.sh/alerts":                                         "ntfy://ntfy.sh/alerts",
		"https://hooks.example.com/in?k=v":                               "generic+https://hooks.example.com/in?k=v&template=json",
		" https://hooks.example.com/in/abc ":                             "generic+https://hooks.example.com/in/abc?template=json",
		"telegram://tok@telegram?chats=@ops":                             "telegram://tok@telegram?chats=@ops",
	} {
		if got, err := URL(in); err != nil || got != want {
			t.Errorf("%s: %s, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "http://hooks.example.com/x", "hooks.example.com/x"} {
		if _, err := URL(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
	if s := Service("generic+https://x"); s != "generic" {
		t.Error(s)
	}
}

// A warning reaches a webhook with its title, and a channel that fails
// says so without its token.
func TestSend(t *testing.T) {
	var got map[string]string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail/secret-token" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	base := "generic+" + srv.URL
	sent, err := All(context.Background(), map[string]string{
		"ok":   base + "/ok?skiptlsverify=yes&template=json",
		"fail": base + "/fail/secret-token?skiptlsverify=yes&template=json",
		"down": "generic+https://127.0.0.1:1/secret-token?template=json",
	}, "Disk fills", "m1 passes 75 % in 40 hours")
	if sent != 1 || err == nil || !strings.Contains(err.Error(), "channel fail") || !strings.Contains(err.Error(), "channel down") ||
		strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("%d %v", sent, err)
	}
	if got["title"] != "Disk fills" || got["message"] != "m1 passes 75 % in 40 hours" {
		t.Errorf("%v", got)
	}
}
