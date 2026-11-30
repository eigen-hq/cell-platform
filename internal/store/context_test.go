package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

type contextIndex interface {
	ContextEntries(ctx context.Context, q ContextQuery) ([]ContextEntry, error)
	AddContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error)
	UpdateContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error)
	DeleteContextEntry(ctx context.Context, id int64, owner string) error
}

func TestMemoryContext(t *testing.T) { testContext(t, &Memory{}) }

func TestDBContext(t *testing.T) {
	uri := os.Getenv("CELL_TEST_DATABASE")
	if uri == "" {
		t.Skip("CELL_TEST_DATABASE is not set")
	}
	ctx := context.Background()
	db, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, "truncate context_entries"); err != nil {
		t.Fatal(err)
	}
	testContext(t, db)
	// The database ranks a title match first and cuts a snippet without markup.
	got, err := db.ContextEntries(ctx, ContextQuery{Text: "vpn", User: "alice", Limit: 10})
	if err != nil || len(got) != 2 || got[0].Title != "VPN setup" || !strings.HasPrefix(got[1].Snippet, "Backups run nightly; the VPN") {
		t.Fatalf("ranked: %+v, %v", got, err)
	}
	// A query of only punctuation finds nothing and fails nothing.
	if got, err := db.ContextEntries(ctx, ContextQuery{Text: "!!", User: "alice", Limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("punctuation: %+v, %v", got, err)
	}
}

func testContext(t *testing.T, s contextIndex) {
	ctx := context.Background()
	add := func(e ContextEntry) ContextEntry {
		t.Helper()
		out, err := s.AddContextEntry(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	titles := func(q ContextQuery) string {
		t.Helper()
		q.Limit = 10
		es, err := s.ContextEntries(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range es {
			out = append(out, e.Title)
		}
		return strings.Join(out, ",")
	}
	vpn := add(ContextEntry{Title: "VPN setup", Body: "Install the client, then sign in.", Owner: "alice", Readers: []string{Group("sales")}})
	add(ContextEntry{Title: "Backups", Body: "Backups run nightly; the VPN stays up.", Owner: "alice", Readers: []string{ReadersAll}})
	add(ContextEntry{Title: "Wiki theme", Body: "Blue.", App: "wiki", Owner: "bob", Readers: []string{User("carol")}})
	add(ContextEntry{Title: "Private", Body: "Mine.", Owner: "bob", Readers: []string{}})

	everyone := []string{ReadersAll, User("dave")}
	for _, c := range []struct {
		q    ContextQuery
		want string
	}{
		{ContextQuery{Principals: everyone, User: "dave"}, "Backups"},
		{ContextQuery{Principals: append(everyone, Group("sales")), User: "dave"}, "Backups,VPN setup"},
		{ContextQuery{Principals: []string{ReadersAll, User("carol")}, User: "carol"}, "Wiki theme,Backups"},
		{ContextQuery{Principals: everyone, User: "bob"}, "Private,Wiki theme,Backups"},
		// Words match as prefixes, every word must.
		{ContextQuery{Text: "backup", Principals: everyone, User: "dave"}, "Backups"},
		{ContextQuery{Text: "backup install", User: "alice"}, ""},
		{ContextQuery{Text: "install sign", User: "alice"}, "VPN setup"},
		// Scope by app.
		{ContextQuery{User: "bob", Apps: []string{""}}, "Private"},
		{ContextQuery{User: "bob", Apps: []string{"", "wiki"}}, "Private,Wiki theme"},
		{ContextQuery{User: "bob", App: "wiki"}, "Wiki theme"},
		{ContextQuery{User: "alice", ID: vpn.ID}, "VPN setup"},
		{ContextQuery{User: "dave", Principals: everyone, ID: vpn.ID}, ""},
	} {
		if got := titles(c.q); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.q, got, c.want)
		}
	}

	// Only the owner changes or deletes an entry.
	vpn.Owner, vpn.Readers, vpn.Body = "bob", []string{ReadersAll}, "Hijacked."
	if _, err := s.UpdateContextEntry(ctx, vpn); !errors.Is(err, ErrNoEntry) {
		t.Errorf("update by another: %v", err)
	}
	if err := s.DeleteContextEntry(ctx, vpn.ID, "bob"); !errors.Is(err, ErrNoEntry) {
		t.Errorf("delete by another: %v", err)
	}
	vpn.Owner = "alice"
	got, err := s.UpdateContextEntry(ctx, vpn)
	if err != nil || got.Body != "Hijacked." || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("update: %+v, %v", got, err)
	}
	if got := titles(ContextQuery{Principals: everyone, User: "dave"}); got != "Backups,VPN setup" {
		t.Errorf("after sharing with everyone: %q", got)
	}
	if got := titles(ContextQuery{Text: "hijack", User: "alice"}); got != "VPN setup" {
		t.Errorf("the search reads the new body: %q", got)
	}
	if err := s.DeleteContextEntry(ctx, vpn.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := titles(ContextQuery{User: "alice"}); got != "Backups" {
		t.Errorf("after the deletion: %q", got)
	}
	// Put back for the ranking check of the database.
	add(ContextEntry{Title: "VPN setup", Body: "Install the client.", Owner: "alice", Readers: []string{}})
}
