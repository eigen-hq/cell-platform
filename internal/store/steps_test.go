package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

type steps interface {
	AddStep(ctx context.Context, task string, st Step, max int, repeat bool) (int, *Step, error)
	AnswerStep(ctx context.Context, task string, n, code int, excerpt string) error
	Steps(ctx context.Context, task string, excerpts bool) ([]Step, error)
	StepCounts(ctx context.Context, tasks []string) (map[string]StepCount, error)
}

func TestMemorySteps(t *testing.T) { testSteps(t, &Memory{}) }

func TestDBSteps(t *testing.T) {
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
	testSteps(t, db)
}

// Steps count per run and are numbered over the task; a keyed call runs
// once unless it may repeat; the excerpt comes only when asked (E-245).
func testSteps(t *testing.T, s steps) {
	ctx := context.Background()
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	add := func(run int32, key string, repeat bool) (int, *Step, error) {
		return s.AddStep(ctx, "t1", Step{Run: run, At: at, Call: "GET /v0/apps", Key: key}, 2, repeat)
	}
	if n, _, err := add(1, "", false); n != 1 || err != nil {
		t.Fatalf("first: %d %v", n, err)
	}
	if n, _, err := add(1, "k", false); n != 2 || err != nil {
		t.Fatalf("keyed: %d %v", n, err)
	}
	if _, _, err := add(1, "", false); !errors.Is(err, ErrRunFull) {
		t.Fatalf("third in a run of two: %v", err)
	}
	if _, prior, err := add(2, "k", false); !errors.Is(err, ErrStepRan) || prior == nil || prior.N != 2 {
		t.Fatalf("keyed again: %+v %v", prior, err)
	}
	if n, prior, err := add(2, "k", true); n != 3 || err != nil || prior == nil || prior.N != 2 {
		t.Fatalf("keyed again, may repeat: %d %+v %v", n, prior, err)
	}
	if err := s.AnswerStep(ctx, "t1", 3, 200, "body"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Steps(ctx, "t1", true)
	if err != nil || len(got) != 3 || got[2].Excerpt != "body" || got[2].Code != 200 || got[2].Run != 2 || !got[0].At.Equal(at) {
		t.Fatalf("steps %+v %v", got, err)
	}
	if got, _ := s.Steps(ctx, "t1", false); got[2].Excerpt != "" {
		t.Errorf("excerpt not asked for: %+v", got[2])
	}
	counts, err := s.StepCounts(ctx, []string{"t1", "t2"})
	if err != nil || counts["t1"].N != 3 || counts["t1"].Last.N != 3 || counts["t2"].N != 0 {
		t.Errorf("counts %+v %v", counts, err)
	}
}
