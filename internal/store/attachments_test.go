package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

type attachments interface {
	PutAttachment(ctx context.Context, a Attachment, data []byte, room int64) error
	Attachments(ctx context.Context, task string, ids []string) ([]Attachment, error)
	BindAttachments(ctx context.Context, task, uploader string, ids []string) (int, error)
	AttachmentData(ctx context.Context, id string) (Attachment, []byte, error)
}

func TestMemoryAttachments(t *testing.T) {
	m := &Memory{}
	testAttachments(t, m, func(id string, by time.Duration) {
		for i := range m.files {
			if m.files[i].ID == id {
				m.files[i].At = m.files[i].At.Add(-by)
			}
		}
	})
}

func TestDBAttachments(t *testing.T) {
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
	if _, err := db.pool.Exec(ctx, "drop table if exists task_steps, gateway_usage, attachments, model_usage, context_entries, actions, notes, task_items, schema_version"); err != nil {
		t.Fatal(err)
	}
	testAttachments(t, db, func(id string, by time.Duration) {
		if _, err := db.pool.Exec(ctx, "update attachments set at = at - make_interval(secs => $2) where id = $1", id, by.Seconds()); err != nil {
			t.Fatal(err)
		}
	})
	// The hourly prune deletes what is over without an upload.
	if _, err := db.pool.Exec(ctx, "update attachments set at = at - interval '31 days' where id <> 'c'"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.PruneAttachments(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, "select count(*) from attachments").Scan(&n); err != nil || n != 1 {
		t.Fatalf("after the prune: %d files, %v", n, err)
	}
}

// Files stay within their room, go to one task of their uploader's, and
// leave when their time is over.
func testAttachments(t *testing.T, s attachments, age func(id string, by time.Duration)) {
	ctx := context.Background()
	put := func(id, uploader string, size int) error {
		return s.PutAttachment(ctx, Attachment{ID: id, Uploader: uploader, Name: id + ".png", MediaType: "image/png"}, make([]byte, size), 100)
	}
	for _, f := range []struct{ id, uploader string }{{"a", "ann"}, {"b", "ann"}, {"c", "bob"}} {
		if err := put(f.id, f.uploader, 30); err != nil {
			t.Fatal(err)
		}
	}
	if err := put("d", "ann", 11); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("past the room: %v", err)
	}
	if n, err := s.BindAttachments(ctx, "t1", "ann", []string{"a", "c"}); err != nil || n != 1 {
		t.Fatalf("bind a of ann and c of bob: %d %v, want 1", n, err)
	}
	if n, err := s.BindAttachments(ctx, "t1", "ann", []string{"a"}); err != nil || n != 1 {
		t.Fatalf("bind a again to its task: %d %v", n, err)
	}
	if n, err := s.BindAttachments(ctx, "t2", "ann", []string{"a"}); err != nil || n != 0 {
		t.Fatalf("bind a to another task: %d %v", n, err)
	}
	got, err := s.Attachments(ctx, "t1", []string{"b"})
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[0].Task != "t1" || got[1].ID != "b" || got[1].Task != "" || got[0].Size != 30 {
		t.Fatalf("attachments of t1 and b: %+v %v", got, err)
	}
	a, data, err := s.AttachmentData(ctx, "a")
	if err != nil || a.Name != "a.png" || a.Uploader != "ann" || len(data) != 30 {
		t.Fatalf("data of a: %+v %d %v", a, len(data), err)
	}
	if _, _, err := s.AttachmentData(ctx, "x"); !errors.Is(err, ErrNoFile) {
		t.Fatalf("data of x: %v", err)
	}
	// b, unbound, goes after a day; a, bound, after 30 days, whether or
	// not anybody uploads.
	age("b", 25*time.Hour)
	age("a", 25*time.Hour)
	if got, err := s.Attachments(ctx, "", []string{"a", "b"}); err != nil || len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("after a day: %+v %v", got, err)
	}
	if n, err := s.BindAttachments(ctx, "t3", "ann", []string{"b"}); err != nil || n != 0 {
		t.Fatalf("bind b after a day: %d %v", n, err)
	}
	if err := put("e", "ann", 10); err != nil {
		t.Fatal(err)
	}
	age("a", 30*24*time.Hour)
	if _, _, err := s.AttachmentData(ctx, "a"); !errors.Is(err, ErrNoFile) {
		t.Fatalf("data of a after 30 days: %v", err)
	}
	if err := put("f", "ann", 50); err != nil {
		t.Fatalf("room after a left: %v", err)
	}
	if got, err := s.Attachments(ctx, "t1", nil); err != nil || len(got) != 0 {
		t.Fatalf("after 30 days: %+v %v", got, err)
	}
}
