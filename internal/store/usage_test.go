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
	RecordGatewayUsage(ctx context.Context, us []GatewayUsage) error
	GatewaySpent(ctx context.Context, since time.Time) ([]GatewayUsage, error)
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
	if _, err := db.pool.Exec(ctx, "drop table if exists task_steps, gateway_usage, attachments, model_usage, context_entries, actions, notes, task_items, schema_version"); err != nil {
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
		// A person's task: its spend counts for them too (E-284).
		{Task: "t4", Seq: 1, Agent: "ops", Model: "m", Input: 3, Output: 1, Requester: "ann"},
	} {
		if err := s.RecordUsage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Spent(ctx, start)
	want := []Spend{{"aide", "", "m", 7, 2}, {"ops", "", "m", 301, 31}, {"ops", "", "n", 5, 1}, {"ops", "ann", "m", 3, 1}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("spent: %v %v, want %v", got, err, want)
	}
	if got, err := s.Spent(ctx, time.Now().Add(time.Minute)); err != nil || len(got) != 0 {
		t.Errorf("spent since later: %v %v", got, err)
	}

	// What the gateway counted sums per account and model (E-232).
	for _, us := range [][]GatewayUsage{
		{{Account: "client-laptop", Model: "m", Input: 10, Output: 1}, {Account: "client-ci", Model: "m", Input: 3}},
		{{Account: "client-laptop", Model: "m", Input: 5, Output: 2}},
	} {
		if err := s.RecordGatewayUsage(ctx, us); err != nil {
			t.Fatal(err)
		}
	}
	gw, err := s.GatewaySpent(ctx, start)
	for i := range gw {
		gw[i].At = time.Time{}
	}
	if want := []GatewayUsage{{Account: "client-ci", Model: "m", Input: 3}, {Account: "client-laptop", Model: "m", Input: 15, Output: 3}}; err != nil || !slices.Equal(gw, want) {
		t.Fatalf("gateway spent: %v %v, want %v", gw, err, want)
	}
	if got, err := s.GatewaySpent(ctx, time.Now().Add(time.Minute)); err != nil || len(got) != 0 {
		t.Errorf("gateway spent since later: %v %v", got, err)
	}
}
