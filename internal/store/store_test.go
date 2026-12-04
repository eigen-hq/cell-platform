package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

type notes interface {
	Notes(ctx context.Context, scopes []Scope, retired bool) ([]Note, error)
	AddNote(ctx context.Context, n Note) (Note, error)
	ReplaceNote(ctx context.Context, id int64, n Note, may func(Note) error) (Note, error)
	RetireNote(ctx context.Context, id int64, by, task string, may func(Note) error) (Note, error)
	RestoreNote(ctx context.Context, id int64, by string) (Note, error)
	DeleteNote(ctx context.Context, id int64) error
}

// The double the API tests use does what the database does.
func TestMemoryNotes(t *testing.T) {
	testNotes(t, &Memory{})
	m := &Memory{}
	testRetention(t, m, func(id int64) {
		i, _ := m.find(id)
		old := time.Now().Add(-RetiredFor - time.Hour)
		m.notes[i].RetiredAt = &old
	})
}

// CELL_TEST_DATABASE is a Postgres URI for a database the test may wipe,
// for example of a throwaway container. The test starts from the schema
// the platform had before versioned migrations.
func TestDBNotes(t *testing.T) {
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
	for _, sql := range []string{"drop table if exists task_steps, gateway_usage, attachments, model_usage, context_entries, actions, notes, task_items, schema_version", migrations[0],
		"insert into task_items (task, seq, item) values ('t', 0, '{}')"} {
		if _, err := db.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if items, err := db.Items(ctx, "t"); err != nil || len(items) != 1 {
		t.Fatalf("transcript after the migration: %v, %v", items, err)
	}
	var v int
	if err := db.pool.QueryRow(ctx, "select version from schema_version").Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("schema version %d, %v", v, err)
	}
	testNotes(t, db)
	if _, err := db.pool.Exec(ctx, "truncate notes"); err != nil {
		t.Fatal(err)
	}
	testRetention(t, db, func(id int64) {
		if _, err := db.pool.Exec(ctx, "update notes set retired_at = now() - interval '31 days' where id = $1", id); err != nil {
			t.Fatal(err)
		}
	})

	// An API older than the schema refuses it.
	if _, err := db.pool.Exec(ctx, "update schema_version set version = 99"); err != nil {
		t.Fatal(err)
	}
	newer, _ := Open(ctx, uri)
	defer newer.Close()
	if _, err := newer.Notes(ctx, nil, false); err == nil {
		t.Error("an older API used a newer schema")
	}
}

// testRetention: a note retired longer than RetiredFor goes with the next
// write of any kind, so no write sees it. age makes a retired note that old.
func testRetention(t *testing.T, s notes, age func(id int64)) {
	ctx := context.Background()
	add := func(text string) Note {
		t.Helper()
		n, err := s.AddNote(ctx, Note{Scope: CellScope(), Text: text, WriterKind: ByPerson, Writer: "p"})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	old, other := add("old"), add("other")
	b, err := s.ReplaceNote(ctx, old.ID, Note{Text: "old b", WriterKind: ByPerson, Writer: "p"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	age(old.ID)
	// A write that inserts nothing drops it too.
	if _, err := s.RetireNote(ctx, other.ID, "p", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreNote(ctx, old.ID, "p"); !errors.Is(err, ErrNoNote) {
		t.Errorf("restore of an expired note: %v", err)
	}
	all, _ := s.Notes(ctx, nil, true)
	for _, n := range all {
		if n.ID == old.ID || (n.ID == b.ID && (n.Replaces != 0 || n.RetiredAt != nil)) {
			t.Errorf("after the expiry %+v", n)
		}
	}
	// The restore of the expired note is refused before it changes anything.
	age(other.ID)
	if _, err := s.RestoreNote(ctx, other.ID, "p"); !errors.Is(err, ErrNoNote) {
		t.Errorf("restore of an expired note: %v", err)
	}
	if err := s.DeleteNote(ctx, other.ID); !errors.Is(err, ErrNoNote) {
		t.Errorf("deletion of an expired note: %v", err)
	}
}

func testNotes(t *testing.T, s notes) {
	ctx := context.Background()
	add := func(scope Scope, text string) Note {
		t.Helper()
		n, err := s.AddNote(ctx, Note{Scope: scope, Text: text, WriterKind: ByAgent, Writer: "a", Task: "t1", Replaces: 7})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	texts := func(scopes []Scope, retired bool) string {
		t.Helper()
		ns, err := s.Notes(ctx, scopes, retired)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, n := range ns {
			out += n.Text + " "
		}
		return out
	}

	// Cell notes first, then by app name in byte order, oldest first.
	ab := add(AppScope("ab"), "ab1")
	add(AppScope("a-z"), "az1")
	cell := add(CellScope(), "c1")
	add(AppScope("ab"), "ab2")
	if ab.ID == 0 || ab.Replaces != 0 || ab.CreatedAt.IsZero() || ab.RetiredAt != nil || ab.Task != "t1" {
		t.Errorf("added %+v", ab)
	}
	if got := texts(nil, false); got != "c1 az1 ab1 ab2 " {
		t.Errorf("all notes %q", got)
	}
	if got := texts([]Scope{CellScope(), AppScope("ab")}, false); got != "c1 ab1 ab2 " {
		t.Errorf("cell and ab %q", got)
	}

	// A change retires the note and adds the new text in its scope.
	refuse := errors.New("no")
	if _, err := s.ReplaceNote(ctx, ab.ID, Note{Text: "x"}, func(Note) error { return refuse }); !errors.Is(err, refuse) {
		t.Errorf("refused change: %v", err)
	}
	b, err := s.ReplaceNote(ctx, ab.ID, Note{Scope: CellScope(), Text: "ab1b", WriterKind: ByPerson, Writer: "p", Task: "t2"}, nil)
	if err != nil || b.Scope != AppScope("ab") || b.Replaces != ab.ID || b.Writer != "p" {
		t.Fatalf("change %+v, %v", b, err)
	}
	c, err := s.ReplaceNote(ctx, b.ID, Note{Text: "ab1c", WriterKind: ByAgent, Writer: "a", Task: "t3"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := texts([]Scope{AppScope("ab")}, false); got != "ab2 ab1c " {
		t.Errorf("after two changes %q", got)
	}
	all, _ := s.Notes(ctx, []Scope{AppScope("ab")}, true)
	if len(all) != 4 || all[0].RetiredAt == nil || all[0].RetiredBy != "p" || all[0].RetiredTask != "t2" {
		t.Errorf("history %+v", all)
	}
	for _, err := range []error{
		func() error { _, err := s.ReplaceNote(ctx, ab.ID, Note{Text: "x"}, nil); return err }(),
		func() error { _, err := s.RetireNote(ctx, b.ID, "a", "", nil); return err }(),
		func() error { _, err := s.RestoreNote(ctx, c.ID, "p"); return err }(),
	} {
		if !errors.Is(err, ErrNoteState) {
			t.Errorf("change of a note in the wrong state: %v", err)
		}
	}
	if _, err := s.RetireNote(ctx, 999, "a", "", nil); !errors.Is(err, ErrNoNote) {
		t.Errorf("unknown note: %v", err)
	}

	// Restoring the first text undoes both changes.
	if n, err := s.RestoreNote(ctx, ab.ID, "p"); err != nil || n.RetiredAt != nil || n.RetiredBy != "" {
		t.Fatalf("restore %+v, %v", n, err)
	}
	if got := texts([]Scope{AppScope("ab")}, false); got != "ab1 ab2 " {
		t.Errorf("after the restore %q", got)
	}

	// A restore retires every live note later in the chain: replace A with
	// B, restore A, replace A with C, restore B, restore A leaves A alone.
	a := add(AppScope("chain"), "A")
	bb, err := s.ReplaceNote(ctx, a.ID, Note{Text: "B", WriterKind: ByPerson, Writer: "p"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { _, err := s.RestoreNote(ctx, a.ID, "p"); return err },
		func() error {
			_, err := s.ReplaceNote(ctx, a.ID, Note{Text: "C", WriterKind: ByPerson, Writer: "p"}, nil)
			return err
		},
		func() error { _, err := s.RestoreNote(ctx, bb.ID, "p"); return err },
		func() error { _, err := s.RestoreNote(ctx, a.ID, "p"); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if got := texts([]Scope{AppScope("chain")}, false); got != "A " {
		t.Errorf("after restores along a chain %q", got)
	}

	// A scope holds MaxNotes live notes; a change and a restore that
	// swaps one note for another still work when it is full.
	for i := range MaxNotes - 1 {
		add(CellScope(), fmt.Sprint(i))
	}
	if _, err := s.AddNote(ctx, Note{Scope: CellScope(), Text: "x", WriterKind: ByAgent, Writer: "a"}); !errors.Is(err, ErrFull) {
		t.Errorf("full scope: %v", err)
	}
	if _, err := s.AddNote(ctx, Note{Scope: AppScope("ab"), Text: "x", WriterKind: ByAgent, Writer: "a"}); err != nil {
		t.Errorf("another scope: %v", err)
	}
	d, err := s.ReplaceNote(ctx, cell.ID, Note{Text: "c1b", WriterKind: ByAgent, Writer: "a"}, nil)
	if err != nil {
		t.Fatalf("change in a full scope: %v", err)
	}
	if _, err := s.RestoreNote(ctx, cell.ID, "p"); err != nil {
		t.Errorf("restore in a full scope: %v", err)
	}
	if _, err := s.RestoreNote(ctx, d.ID, "p"); !errors.Is(err, ErrFull) {
		t.Errorf("restore of a forgotten note in a full scope: %v", err)
	}

	// Only a retired note can be deleted, checked in the deletion itself:
	// a restore between an admin's retire and delete keeps the note.
	if err := s.DeleteNote(ctx, cell.ID); !errors.Is(err, ErrNoteState) {
		t.Errorf("deletion of a live note: %v", err)
	}
	if got := texts([]Scope{CellScope()}, false); !strings.HasPrefix(got, "c1 ") {
		t.Errorf("a live note went: %q", got)
	}

	// A deletion is for good; the note that replaced it stays.
	if _, err := s.RetireNote(ctx, cell.ID, "p", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteNote(ctx, cell.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteNote(ctx, cell.ID); !errors.Is(err, ErrNoNote) {
		t.Errorf("second deletion: %v", err)
	}
	all, _ = s.Notes(ctx, []Scope{CellScope()}, true)
	for _, n := range all {
		if n.ID == d.ID && n.Replaces != 0 {
			t.Errorf("the replacement still names the deleted note: %+v", n)
		}
	}
}
