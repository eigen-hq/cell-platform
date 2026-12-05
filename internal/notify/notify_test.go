package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nicholas-fedor/shoutrrr"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"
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
	for _, in := range []string{"", "http://hooks.example.com/x", "hooks.example.com/x", "generic+http://api.cell-system.svc:8080/x",
		"generic+https://hooks.example.com/x", "smtp://user:pw@10.0.0.1:25/?to=a@b.c", "mqtt://10.0.0.1:1883/t"} {
		if _, err := URL(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
	if s := Service("generic+https://x"); s != "generic" {
		t.Error(s)
	}
}

// shoutrrr takes the URLs real webhooks become, the port Teams' workflow
// URLs name included.
func TestURLsLocate(t *testing.T) {
	for in, service := range map[string]string{
		// Put together, so no scanner takes it for a real webhook.
		"https://hooks.slack.com/services/" + "T00000000/B00000000/" + strings.Repeat("X", 24):                                                                                                                "slack",
		"https://discord.com/api/webhooks/123456789012345678/abcDEF-ghi_jkl":                                                                                                                                  "discord",
		"https://chat.googleapis.com/v1/spaces/AAAA/messages?key=k&token=t":                                                                                                                                   "googlechat",
		"https://prod-00.westus.logic.azure.com:443/workflows/abc/triggers/manual/paths/invoke?api-version=2016-06-01&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=xyz":                                           "teams",
		"https://default1234.56.environment.api.powerplatform.com:443/powerautomate/automations/direct/workflows/abc/triggers/manual/paths/invoke?api-version=1&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=xyz": "teams",
		"https://ntfy.sh/alerts":           "ntfy",
		"https://hooks.example.com/in?k=v": "generic",
	} {
		u, err := URL(in)
		if err == nil {
			_, err = shoutrrr.CreateSenderWithOptions(types.SenderOptions{}, u)
		}
		if err != nil || Service(u) != service {
			t.Errorf("%s: %s %v", in, Service(u), err)
		}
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
	// The cell's client reaches no server on this machine (TestSendPublic).
	defer func(c types.HTTPClient) { HTTPClient = c }(HTTPClient)
	HTTPClient = srv.Client()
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

// A channel reaches no address inside the cell: not a host there, not a
// name that resolves there, not after a redirect.
func TestSendPublic(t *testing.T) {
	hit := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	for _, u := range []string{"generic+" + srv.URL + "/in?template=json", "generic+https://localhost" + port + "/in?template=json",
		"ntfy://127.0.0.1" + port + "/alerts", "gotify://[::1]" + port + "/Abcdefghijklmno"} {
		if err := Send(context.Background(), u, "t", "m"); err == nil || !strings.Contains(err.Error(), "no public address") {
			t.Errorf("%s: %v", u, err)
		}
	}
	if hit {
		t.Error("a request reached the server")
	}
	for addr, ok := range map[string]bool{"1.1.1.1:443": true, "[2606:4700::1111]:443": true, "10.43.0.1:443": false,
		"169.254.169.254:80": false, "100.64.0.1:443": false, "[fd00::1]:443": false, "[::ffff:127.0.0.1]:443": false, "0.0.0.0:443": false} {
		if err := public("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
}
