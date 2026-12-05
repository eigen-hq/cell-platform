package mailcheck

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"
)

type fakeDNS map[string][]string

func (f fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) { return f[name], nil }
func (f fakeDNS) LookupAddr(_ context.Context, addr string) ([]string, error) {
	return f["ptr:"+addr], nil
}
func (f fakeDNS) LookupHost(_ context.Context, host string) ([]string, error) {
	v, ok := f["host:"+host]
	switch {
	case !ok:
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	case len(v) == 0:
		return nil, &net.DNSError{Err: "timeout", Name: host, IsTimeout: true}
	}
	return v, nil
}
func (f fakeDNS) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	var mxs []*net.MX
	for _, h := range f["mx:"+name] {
		mxs = append(mxs, &net.MX{Host: h})
	}
	return mxs, nil
}

var srv = Server{Domain: "example.com", Host: "mail.cell.example.org", Address: "192.0.2.1", Selector: "mail", DKIM: "KEY"}

// A list's answer is a listing, a refusal of the resolver is unknown, no
// answer is clear; IPv6 addresses are asked nibble by nibble.
func TestBlocklists(t *testing.T) {
	dns := fakeDNS{
		"host:1.2.0.192.zen.spamhaus.org":   {"127.0.0.4"},
		"host:1.2.0.192.bl.spamcop.net":     {},
		"host:example.com.dbl.spamhaus.org": {"127.255.255.254"},
	}
	got := map[string]string{}
	for _, l := range Blocklists(context.Background(), dns, srv) {
		got[l.Zone+" "+l.Of] = l.State + " " + l.Code
	}
	want := map[string]string{
		"zen.spamhaus.org 192.0.2.1":   "listed 127.0.0.4",
		"bl.spamcop.net 192.0.2.1":     "unknown ",
		"dbl.spamhaus.org example.com": "unknown 127.255.255.254",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if r, _ := reversed("2001:db8::1"); r != "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.8.b.d.0.1.0.0.2" {
		t.Errorf("IPv6: %s", r)
	}
	clear := Blocklists(context.Background(), fakeDNS{}, srv)
	if len(clear) != 3 || slices.ContainsFunc(clear, func(l Listing) bool { return l.State != Clear }) {
		t.Errorf("nothing listed: %v", clear)
	}
}

// A policy that names the server, by name or one-label wildcard, is fine;
// one that names only other servers sends senders elsewhere.
func TestMTASTS(t *testing.T) {
	dns := fakeDNS{"_mta-sts.example.com": {"v=STSv1; id=1"}}
	policy := func(body string, err error) Fetch {
		return func(_ context.Context, url string) ([]byte, error) {
			if url != "https://mta-sts.example.com/.well-known/mta-sts.txt" {
				t.Errorf("url %s", url)
			}
			return []byte(body), err
		}
	}
	for _, c := range []struct {
		dns   Resolver
		fetch Fetch
		want  string
	}{
		{fakeDNS{}, nil, None},
		{dns, policy("version: STSv1\nmode: enforce\nmx: *.cell.example.org\nmax_age: 86400\n", nil), OK},
		{dns, policy("version: STSv1\r\nmode: testing\r\nmx: MAIL.cell.example.org.\r\n", nil), OK},
		{dns, policy("version: STSv1\nmode: enforce\nmx: aspmx.l.google.com\nmx: *.google.com\n", nil), Elsewhere},
		{dns, policy("version: STSv1\nmode: enforce\nmx: *.example.org\n", nil), Elsewhere},
		{dns, policy("version: STSv1\nmode: none\nmx: aspmx.l.google.com\n", nil), OK},
		{dns, policy("", errors.New("404")), Unreadable},
		{dns, policy("<html>", nil), Unreadable},
	} {
		if p := MTASTS(context.Background(), c.dns, c.fetch, srv); p.State != c.want {
			t.Errorf("%v: %s, want %s", p, p.State, c.want)
		}
	}
}

// A record seen once and gone later is a change; one never set is not,
// and a new domain starts over.
func TestCheckSeen(t *testing.T) {
	dns := fakeDNS{"mail._domainkey.example.com": {"v=DKIM1; k=rsa; p=KEY"}, "mx:example.com": {"mail.cell.example.org."}}
	now := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	first := Check(context.Background(), dns, nil, srv, Report{}, now)
	if !first.Receives || len(first.Gone()) != 0 || !slices.Equal(first.Seen, []string{"MX example.com", "TXT mail._domainkey.example.com"}) {
		t.Fatalf("first: %+v", first)
	}
	delete(dns, "mail._domainkey.example.com")
	second := Check(context.Background(), dns, nil, srv, first, now.Add(24*time.Hour))
	if g := second.Gone(); len(g) != 1 || g[0].Name != "mail._domainkey.example.com" {
		t.Errorf("gone: %v", g)
	}
	other := srv
	other.Domain = "example.net"
	if r := Check(context.Background(), dns, nil, other, second, now); len(r.Gone()) != 0 {
		t.Errorf("another domain: %v", r.Gone())
	}
}
