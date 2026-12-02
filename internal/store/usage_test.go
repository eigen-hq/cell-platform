package store

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"
)

type usage interface {
	RecordUsage(ctx context.Context, u Usage) error
	Spent(ctx context.Context, since time.Time) ([]Spend, error)
}

func TestMemoryUsage(t *testing.T) { testUsage(t, &Memory{}) }

func TestDBUsage(t *testing.T) {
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
	// From scratch: another test leaves the schema at a version from the
	// future.
	if _, err := db.pool.Exec(ctx, "drop table if exists attachments, model_usage, context_entries, actions, notes, task_items, schema_version"); err != nil {
		t.Fatal(err)
	}
	testUsage(t, db)
}

// A call recorded twice counts once, another call at the same position
// counts; spend sums per agent and model.
func testUsage(t *testing.T, s usage) {
	ctx := context.Background()
	start := time.Now().Add(-time.Minute)
	for _, u := range []Usage{
		{Task: "t1", Seq: 1, Agent: "ops", Model: "m", Input: 100, Output: 10},
		{Task: "t1", Seq: 1, Agent: "ops", Model: "m", Input: 100, Output: 10},
		{Task: "t1", Seq: 4, Agent: "ops", Model: "m", Input: 200, Output: 20},
		{Task: "t1", Seq: 4, Call: "again", Agent: "ops", Model: "m", Input: 1, Output: 1},
		{Task: "t1", Seq: 4, Call: "again", Agent: "ops", Model: "m", Input: 1, Output: 1},
		{Task: "t2", Seq: 1, Agent: "ops", Model: "n", Input: 5, Output: 1},
		{Task: "t3", Seq: 1, Agent: "aide", Model: "m", Input: 7, Output: 2},
	} {
		if err := s.RecordUsage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Spent(ctx, start)
	want := []Spend{{"aide", "m", 7, 2}, {"ops", "m", 301, 31}, {"ops", "n", 5, 1}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("spent: %v %v, want %v", got, err, want)
	}
	if got, err := s.Spent(ctx, time.Now().Add(time.Minute)); err != nil || len(got) != 0 {
		t.Errorf("spent since later: %v %v", got, err)
	}
}
