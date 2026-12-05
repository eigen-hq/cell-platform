package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ByOperator is the operator as the actor of an action: it runs approved
// changes and scheduled backups.
const ByOperator = "operator"

// ByMachine is a machine as the actor of an action: it joins or leaves
// the cell.
const ByMachine = "machine"

// Outcomes of an action; one that has not ended has none.
const (
	Succeeded = "succeeded"
	// Accepted is a proposal: the change waits for an approval.
	Accepted   = "accepted"
	Failed     = "failed"
	RolledBack = "rolledBack"
)

// Action is one record of what a person, an agent or the operator did in
// the cell, for the audit log. It holds no request body: a body may carry a
// password or a key.
type Action struct {
	ID int64 `json:"id,string"`
	// Key makes a record of a run unique, so writing it twice adds it once.
	Key       string `json:"-"`
	ActorKind string `json:"actorKind"`
	Actor     string `json:"actor"`
	// Action is the API operation (createUser), or what the operator ran
	// (update, restart, backup).
	Action string `json:"action"`
	// Targets are what it acted on, as kind/name (app/wiki, user/alice), or
	// cell for the cell's settings.
	Targets   []string   `json:"targets"`
	Task      string     `json:"task,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	Outcome   string     `json:"outcome,omitempty"`
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	// Security says what the action means for the cell's security; the
	// API sets it, it is not stored (E-261).
	Security string `json:"security,omitempty"`
}

// ActionFilter picks actions by when they started; Before is the id of the
// last action of the page before, Limit the most to return.
type ActionFilter struct {
	Since, Until time.Time
	Before       int64
	// KeyPrefix picks only actions whose key starts with it.
	KeyPrefix string
	// Task and Target pick only the actions of a task, and those that
	// acted on the target.
	Task, Target string
	// ID picks the one action of that id.
	ID    int64
	Limit int
}

// ErrNoAction is an end of an action that is not there or ended already.
var ErrNoAction = errors.New("no such open action")

const actionCols = "id, coalesce(key, ''), actor_kind, actor, action, targets, task, detail, outcome, started_at, ended_at"

func scanAction(row pgx.CollectableRow) (Action, error) {
	var a Action
	err := row.Scan(&a.ID, &a.Key, &a.ActorKind, &a.Actor, &a.Action, &a.Targets, &a.Task, &a.Detail, &a.Outcome, &a.StartedAt, &a.EndedAt)
	return a, err
}

// merge adds the targets of more that targets lacks, in order.
func merge(targets, more []string) []string {
	out := append([]string{}, targets...)
	for _, t := range more {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func orNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// StartAction records a (actor, action, targets, task, start) as begun and
// returns its id; EndAction ends it.
func (d *DB) StartAction(ctx context.Context, a Action) (int64, error) {
	if err := d.migrate(ctx); err != nil {
		return 0, err
	}
	var id int64
	err := d.pool.QueryRow(ctx, `insert into actions (actor_kind, actor, action, targets, task, started_at)
		values ($1, $2, $3, $4, $5, $6) returning id`,
		a.ActorKind, a.Actor, a.Action, merge(nil, a.Targets), a.Task, a.StartedAt).Scan(&id)
	return id, err
}

// EndAction ends the open action id with its outcome and adds the targets
// it named on the way.
func (d *DB) EndAction(ctx context.Context, id int64, at time.Time, outcome, detail string, targets []string) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var have []string
		err := tx.QueryRow(ctx, "select targets from actions where id = $1 and ended_at is null for update", id).Scan(&have)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %d", ErrNoAction, id)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "update actions set ended_at = $2, outcome = $3, detail = $4, targets = $5 where id = $1",
			id, at, outcome, detail, merge(have, targets))
		return err
	})
}

// AddTargets adds targets to the open action id now, before it ends: for
// a target a later call checks while the action may still be open.
func (d *DB) AddTargets(ctx context.Context, id int64, targets []string) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	tag, err := d.pool.Exec(ctx, `update actions set targets = targets || array(select t from unnest($2::text[]) t where t <> all(targets))
		where id = $1 and ended_at is null`, id, merge(nil, targets))
	if err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("%w: %d", ErrNoAction, id)
	}
	return err
}

// RecordAction records a whole action (a run) once by its key: a second
// write with the same key changes nothing and returns false.
func (d *DB) RecordAction(ctx context.Context, a Action) (bool, error) {
	if err := d.migrate(ctx); err != nil {
		return false, err
	}
	tag, err := d.pool.Exec(ctx, `insert into actions (key, actor_kind, actor, action, targets, task, detail, outcome, started_at, ended_at)
		values (nullif($1, ''), $2, $3, $4, $5, $6, $7, $8, $9, $10) on conflict (key) do nothing`,
		a.Key, a.ActorKind, a.Actor, a.Action, merge(nil, a.Targets), a.Task, a.Detail, a.Outcome, a.StartedAt, a.EndedAt)
	return tag.RowsAffected() == 1, err
}

// Actions are the actions f picks, the newest start first.
func (d *DB) Actions(ctx context.Context, f ActionFilter) ([]Action, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, "select "+actionCols+` from actions
		where ($1::timestamptz is null or started_at >= $1)
		and ($2::timestamptz is null or started_at < $2)
		and ($3::bigint = 0 or (started_at, id) < (select started_at, id from actions where id = $3))
		and ($5::text = '' or starts_with(key, $5))
		and ($6::text = '' or task = $6)
		and ($7::text = '' or $7 = any(targets))
		and ($8::bigint = 0 or id = $8)
		order by started_at desc, id desc limit $4`, orNil(f.Since), orNil(f.Until), f.Before, f.Limit, f.KeyPrefix, f.Task, f.Target, f.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAction)
}

func (m *Memory) StartAction(_ context.Context, a Action) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids++
	a.ID, a.Key, a.Targets, a.Detail, a.Outcome, a.EndedAt = m.ids, "", merge(nil, a.Targets), "", "", nil
	m.actions = append(m.actions, a)
	return a.ID, nil
}

func (m *Memory) EndAction(_ context.Context, id int64, at time.Time, outcome, detail string, targets []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.actions, func(a Action) bool { return a.ID == id && a.EndedAt == nil })
	if i < 0 {
		return fmt.Errorf("%w: %d", ErrNoAction, id)
	}
	a := &m.actions[i]
	a.EndedAt, a.Outcome, a.Detail, a.Targets = &at, outcome, detail, merge(a.Targets, targets)
	return nil
}

func (m *Memory) AddTargets(_ context.Context, id int64, targets []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.actions, func(a Action) bool { return a.ID == id && a.EndedAt == nil })
	if i < 0 {
		return fmt.Errorf("%w: %d", ErrNoAction, id)
	}
	m.actions[i].Targets = merge(m.actions[i].Targets, targets)
	return nil
}

func (m *Memory) RecordAction(_ context.Context, a Action) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.Key != "" && slices.ContainsFunc(m.actions, func(b Action) bool { return b.Key == a.Key }) {
		return false, nil
	}
	m.ids++
	a.ID, a.Targets = m.ids, merge(nil, a.Targets)
	m.actions = append(m.actions, a)
	return true, nil
}

func (m *Memory) Actions(_ context.Context, f ActionFilter) ([]Action, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	newest := func(a, b Action) int { return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(b.ID, a.ID)) }
	all := slices.SortedFunc(slices.Values(m.actions), newest)
	cut := -1
	if f.Before != 0 {
		cut = slices.IndexFunc(all, func(a Action) bool { return a.ID == f.Before })
		if cut < 0 {
			return []Action{}, nil
		}
	}
	out := []Action{}
	for _, a := range all[cut+1:] {
		if len(out) == f.Limit {
			break
		}
		if (f.Since.IsZero() || !a.StartedAt.Before(f.Since)) && (f.Until.IsZero() || a.StartedAt.Before(f.Until)) && strings.HasPrefix(a.Key, f.KeyPrefix) &&
			(f.Task == "" || a.Task == f.Task) && (f.Target == "" || slices.Contains(a.Targets, f.Target)) && (f.ID == 0 || a.ID == f.ID) {
			out = append(out, a)
		}
	}
	return out, nil
}
