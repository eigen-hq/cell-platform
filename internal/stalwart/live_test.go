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
	d, err := c.domainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// postmaster@ once carried abuse@ as an alias: the abuse list takes
	// the address once postmaster lets go of it.
	if _, err := c.create(ctx, "MailingList", map[string]any{"name": Postmaster, "domainId": d, "recipients": map[string]bool{"a@live.test": true},
		"aliases": map[string]any{"0": map[string]any{"name": Abuse, "domainId": d, "enable": true}}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		to   []string
	}{
		{Postmaster, []string{"a@live.test"}},
		{Abuse, []string{"b@outside.test", "a@live.test"}},
		{Abuse, []string{"a@live.test"}},
		{Postmaster, []string{}},
		{Abuse, []string{}},
		{Abuse, []string{}},
	} {
		if err := c.SetAdminMail(ctx, step.name, step.to); err != nil {
			t.Fatal(step, err)
		}
		got, err := c.AdminMail(ctx, step.name)
		slices.Sort(step.to)
		if err != nil || !slices.Equal(got, step.to) {
			t.Fatalf("set %v, got %v %v", step, got, err)
		}
	}
	for _, name := range []string{Postmaster, Abuse} {
		if l, err := c.mailingList(ctx, d, name); l != nil || err != nil {
			t.Fatalf("%s stays without recipients: %v %v", name, l, err)
		}
	}
}
