package store

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type contextIndex interface {
	ContextEntries(ctx context.Context, q ContextQuery) ([]ContextEntry, error)
	AddContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error)
	UpdateContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error)
	DeleteContextEntry(ctx context.Context, id int64, owner string) error
}

func TestMemoryContext(t *testing.T) {
	m := &Memory{}
	testContext(t, m)
	testClockBack(t, m, func(id int64) {
		m.entries[slices.IndexFunc(m.entries, func(e ContextEntry) bool { return e.ID == id })].UpdatedAt = time.Now().Add(time.Hour)
	})
}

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
	// From version 5, whose entries name their owner by username only.
	for _, sql := range append(append([]string{"drop table if exists attachments, model_usage, context_entries, actions, notes, task_items, schema_version"}, migrations[:5]...),
		"create table schema_version (version integer not null); insert into schema_version values (5)",
		"insert into context_entries (title, body, owner, readers) values ('Old', 'x', 'alice', '{*}')") {
		if _, err := db.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	old, err := db.ContextEntries(ctx, ContextQuery{Principals: []string{ReadersAll}, User: "a1", Limit: 10})
	if err != nil || len(old) != 1 || old[0].OwnerID != "" {
		t.Fatalf("an entry from version 5: %+v, %v", old, err)
	}
	old[0].OwnerID = "a1"
	if _, err := db.UpdateContextEntry(ctx, old[0]); !errors.Is(err, ErrNoEntry) {
		t.Errorf("an entry from version 5 changed: %v", err)
	}
	if _, err := db.AddContextEntry(ctx, ContextEntry{Title: "No id", Body: "x", Owner: "alice", Readers: []string{}}); err == nil {
		t.Error("an entry without an owner id was added")
	}
	if _, err := db.pool.Exec(ctx, "truncate context_entries"); err != nil {
		t.Fatal(err)
	}
	testContext(t, db)
	// The database ranks a title match first and cuts a snippet without markup.
	got, err := db.ContextEntries(ctx, ContextQuery{Text: "vpn", User: "a1", Limit: 10})
	if err != nil || len(got) != 2 || got[0].Title != "VPN setup" || !strings.HasPrefix(got[1].Snippet, "Backups run nightly; the VPN") {
		t.Fatalf("ranked: %+v, %v", got, err)
	}
	// A query of only punctuation finds nothing and fails nothing.
	if got, err := db.ContextEntries(ctx, ContextQuery{Text: "!!", User: "a1", Limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("punctuation: %+v, %v", got, err)
	}
	testClockBack(t, db, func(id int64) {
		if _, err := db.pool.Exec(ctx, "update context_entries set updated_at = now() + interval '1 hour' where id = $1", id); err != nil {
			t.Fatal(err)
		}
	})
}

// A change moves the version on even when the clock repeats or went back
// (ahead puts an entry's last change in the future), so a stale change
// made on the same version is refused.
func testClockBack(t *testing.T, s contextIndex, ahead func(id int64)) {
	ctx := context.Background()
	e, err := s.AddContextEntry(ctx, ContextEntry{Title: "Clock", Body: "x", Owner: "alice", OwnerID: "a1", Readers: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	ahead(e.ID)
	read, err := s.ContextEntries(ctx, ContextQuery{User: "a1", ID: e.ID, Limit: 1})
	if err != nil || len(read) != 1 {
		t.Fatalf("read: %+v, %v", read, err)
	}
	finer := read[0]
	finer.UpdatedAt = finer.UpdatedAt.Add(time.Nanosecond)
	if _, err := s.UpdateContextEntry(ctx, finer); !errors.Is(err, ErrStaleEntry) {
		t.Errorf("a change on the version read plus a nanosecond: %v", err)
	}
	if got, err := s.UpdateContextEntry(ctx, read[0]); err != nil || !got.UpdatedAt.After(read[0].UpdatedAt) {
		t.Fatalf("a change after the clock went back: %+v, %v", got, err)
	}
	if _, err := s.UpdateContextEntry(ctx, read[0]); !errors.Is(err, ErrStaleEntry) {
		t.Errorf("a stale change after the clock went back: %v", err)
	}
	if err := s.DeleteContextEntry(ctx, e.ID, "a1"); err != nil {
		t.Fatal(err)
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
	// Accounts are keyed by id: a1 is alice, b1 bob, b2 a later bob.
	vpn := add(ContextEntry{Title: "VPN setup", Body: "Install the client, then sign in.", Owner: "alice", OwnerID: "a1", Readers: []string{Group("sales")}, ReviewBy: "2026-01-31"})
	if got, err := s.ContextEntries(ctx, ContextQuery{User: "a1", ID: vpn.ID, Limit: 1}); err != nil || len(got) != 1 || got[0].ReviewBy != "2026-01-31" {
		t.Errorf("review-by read back: %+v, %v", got, err)
	}
	add(ContextEntry{Title: "Backups", Body: "Backups run nightly; the VPN stays up.", Owner: "alice", OwnerID: "a1", Readers: []string{ReadersAll}})
	add(ContextEntry{Title: "Wiki theme", Body: "Blue.", App: "wiki", Owner: "bob", OwnerID: "b1", Readers: []string{Group("design")}})
	private := add(ContextEntry{Title: "Private", Body: "Mine.", Owner: "bob", OwnerID: "b1", Readers: []string{}})

	everyone := []string{ReadersAll}
	for _, c := range []struct {
		q    ContextQuery
		want string
	}{
		{ContextQuery{Principals: everyone, User: "d1"}, "Backups"},
		{ContextQuery{Principals: append(everyone, Group("sales")), User: "d1"}, "Backups,VPN setup"},
		{ContextQuery{Principals: append(everyone, Group("design")), User: "c1"}, "Wiki theme,Backups"},
		{ContextQuery{Principals: everyone, User: "b1"}, "Private,Wiki theme,Backups"},
		// A later account of a name owns nothing of the earlier one.
		{ContextQuery{Principals: everyone, User: "b2"}, "Backups"},
		// Words match as prefixes, every word must.
		{ContextQuery{Text: "backup", Principals: everyone, User: "d1"}, "Backups"},
		{ContextQuery{Text: "backup install", User: "a1"}, ""},
		{ContextQuery{Text: "install sign", User: "a1"}, "VPN setup"},
		// Scope by app.
		{ContextQuery{User: "b1", Apps: []string{""}}, "Private"},
		{ContextQuery{User: "b1", Apps: []string{"", "wiki"}}, "Private,Wiki theme"},
		{ContextQuery{User: "b1", App: "wiki"}, "Wiki theme"},
		{ContextQuery{User: "a1", ID: vpn.ID}, "VPN setup"},
		// Only what some accounts own.
		{ContextQuery{Principals: everyone, Owners: []string{}}, ""},
		{ContextQuery{Principals: everyone, Owners: []string{"b1"}}, ""},
		{ContextQuery{Principals: everyone, Owners: []string{"a1", "b1"}}, "Backups"},
		{ContextQuery{User: "d1", Principals: everyone, ID: vpn.ID}, ""},
	} {
		if got := titles(c.q); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.q, got, c.want)
		}
	}

	// Only the owner's account changes or deletes an entry, not a later
	// account of the same name.
	private.OwnerID, private.Body = "b2", "Taken."
	if _, err := s.UpdateContextEntry(ctx, private); !errors.Is(err, ErrNoEntry) {
		t.Errorf("update by a later bob: %v", err)
	}
	if err := s.DeleteContextEntry(ctx, private.ID, "b2"); !errors.Is(err, ErrNoEntry) {
		t.Errorf("delete by a later bob: %v", err)
	}
	vpn.OwnerID, vpn.Readers, vpn.Body = "b1", []string{ReadersAll}, "Hijacked."
	if _, err := s.UpdateContextEntry(ctx, vpn); !errors.Is(err, ErrNoEntry) {
		t.Errorf("update by another: %v", err)
	}
	if err := s.DeleteContextEntry(ctx, vpn.ID, "b1"); !errors.Is(err, ErrNoEntry) {
		t.Errorf("delete by another: %v", err)
	}
	vpn.OwnerID = "a1"
	got, err := s.UpdateContextEntry(ctx, vpn)
	if err != nil || got.Body != "Hijacked." || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("update: %+v, %v", got, err)
	}
	// A change made on what the entry said before the last one is refused.
	if _, err := s.UpdateContextEntry(ctx, vpn); !errors.Is(err, ErrStaleEntry) {
		t.Errorf("a stale update: %v", err)
	}
	if got := titles(ContextQuery{Principals: everyone, User: "d1"}); got != "Backups,VPN setup" {
		t.Errorf("after sharing with everyone: %q", got)
	}
	if got := titles(ContextQuery{Text: "hijack", User: "a1"}); got != "VPN setup" {
		t.Errorf("the search reads the new body: %q", got)
	}
	if err := s.DeleteContextEntry(ctx, vpn.ID, "a1"); err != nil {
		t.Fatal(err)
	}
	if got := titles(ContextQuery{User: "a1"}); got != "Backups" {
		t.Errorf("after the deletion: %q", got)
	}
	// Put back for the ranking check of the database.
	add(ContextEntry{Title: "VPN setup", Body: "Install the client.", Owner: "alice", OwnerID: "a1", Readers: []string{}})
}
