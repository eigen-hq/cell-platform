package store

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Usage is what one model call of an agent used (E-169).
type Usage struct {
	// Task is the task's UID, Seq the transcript position the call's turn
	// starts at and Call the agent's name for the calls: together they make
	// a repeated record harmless, while a turn made again after a restart
	// counts (E-184).
	Task          string
	Seq           int
	Call          string
	Agent         string
	Model         string
	Input, Output int64
	// At is when it was recorded; the store sets it.
	At time.Time
}

// Spend is the tokens an agent used of a model.
type Spend struct {
	Agent, Model  string
	Input, Output int64
}

// RecordUsage keeps u; a call recorded already stays as it is.
func (d *DB) RecordUsage(ctx context.Context, u Usage) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	_, err := d.pool.Exec(ctx, `insert into model_usage (task, seq, call_id, agent, model, input_tokens, output_tokens)
		values ($1, $2, $3, $4, $5, $6, $7) on conflict do nothing`, u.Task, u.Seq, u.Call, u.Agent, u.Model, u.Input, u.Output)
	return err
}

// Spent is what each agent used of each model since a time, by agent and
// model.
func (d *DB) Spent(ctx context.Context, since time.Time) ([]Spend, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, `select agent, model, sum(input_tokens)::bigint, sum(output_tokens)::bigint
		from model_usage where at >= $1 group by agent, model order by agent, model`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Spend])
}

func (m *Memory) RecordUsage(_ context.Context, u Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.ContainsFunc(m.usage, func(x Usage) bool { return x.Task == u.Task && x.Seq == u.Seq && x.Call == u.Call }) {
		u.At = time.Now()
		m.usage = append(m.usage, u)
	}
	return nil
}

func (m *Memory) Spent(_ context.Context, since time.Time) ([]Spend, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Spend{}
	for _, u := range m.usage {
		if u.At.Before(since) {
			continue
		}
		i := slices.IndexFunc(out, func(s Spend) bool { return s.Agent == u.Agent && s.Model == u.Model })
		if i < 0 {
			out, i = append(out, Spend{Agent: u.Agent, Model: u.Model}), len(out)
		}
		out[i].Input += u.Input
		out[i].Output += u.Output
	}
	slices.SortFunc(out, func(a, b Spend) int { return cmp.Or(cmp.Compare(a.Agent, b.Agent), cmp.Compare(a.Model, b.Model)) })
	return out, nil
}
