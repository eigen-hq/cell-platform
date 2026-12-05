package stalwart

import (
	"context"
	"net/http"
	"os"
	"slices"
	"testing"
)

// TestLiveAdminMail runs against a Stalwart started by hand, e.g.
// docker run -p 18081:8080 -e STALWART_RECOVERY_ADMIN=admin:testpw
// stalwartlabs/stalwart:v1.2.2, with STALWART_TEST_URL=http://localhost:18081
// and STALWART_TEST_PASSWORD=testpw.
func TestLiveAdminMail(t *testing.T) {
	url := os.Getenv("STALWART_TEST_URL")
	if url == "" {
		t.Skip("STALWART_TEST_URL is not set")
	}
	ctx := context.Background()
	c := &Client{URL: url, Password: os.Getenv("STALWART_TEST_PASSWORD"), Domain: "live.test", HTTP: http.DefaultClient}
	if id, err := c.domainID(ctx); err != nil {
		t.Fatal(err)
	} else if id == "" {
		manual := map[string]any{"@type": "Manual"}
		if _, err := c.create(ctx, "Domain", map[string]any{"name": c.Domain, "certificateManagement": manual, "dkimManagement": manual, "dnsManagement": manual}); err != nil {
			t.Fatal(err)
		}
	}
	for _, to := range [][]string{{"b@outside.test", "a@live.test"}, {"a@live.test"}, {}, {}} {
		if err := c.SetAdminMail(ctx, to); err != nil {
			t.Fatal(to, err)
		}
		got, err := c.AdminMail(ctx)
		slices.Sort(to)
		if err != nil || !slices.Equal(got, to) {
			t.Fatalf("set %v, got %v %v", to, got, err)
		}
	}
	d, err := c.domainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := c.adminMail(ctx, d); l != nil || err != nil {
		t.Fatalf("the list stays without recipients: %v %v", l, err)
	}
}
