// Package store keeps the records of the platform database (E-98) that
// are not desired state: the items of task transcripts, the notes agents
// keep across tasks (E-105) and the record of every action (E-118). Only
// the platform API reaches it.
package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Item is one item of a task's transcript at its position.
type Item struct {
	Seq  int             `json:"seq"`
	At   time.Time       `json:"at"`
	Item json.RawMessage `json:"item"`
}

// ErrGap is an append that would leave a hole in a transcript.
var ErrGap = errors.New("gap in the transcript")

// DB is the platform database.
type DB struct {
	pool  *pgxpool.Pool
	mu    sync.Mutex
	ready bool
}

// Open connects lazily: the API starts while the database is still coming
// up, and a call that needs it fails until it is there.
func Open(ctx context.Context, uri string) (*DB, error) {
	pool, err := pgxpool.New(ctx, uri)
	if err != nil {
		return nil, err
	}
	return &DB{pool: pool}, nil
}

func (d *DB) Close() { d.pool.Close() }

// migrations bring the schema from one version to the next, in order:
// version n is the database after migrations[n-1]. Add to the end only.
var migrations = []string{
	`create table if not exists task_items (
		task text not null,
		seq integer not null,
		item jsonb not null,
		at timestamptz not null default now(),
		primary key (task, seq))`,
	`create table notes (
		id bigint generated always as identity primary key,
		scope_kind text not null check (scope_kind in ('cell', 'app')),
		scope_name text not null,
		text text not null,
		writer_kind text not null check (writer_kind in ('agent', 'person')),
		writer text not null,
		task text not null default '',
		created_at timestamptz not null default now(),
		retired_at timestamptz,
		retired_by text not null default '',
		retired_task text not null default '',
		replaces bigint references notes (id) on delete set null,
		check ((scope_kind = 'cell') = (scope_name = '')));
	create index notes_scope on notes (scope_kind, scope_name) where retired_at is null`,
	`create table actions (
		id bigint generated always as identity primary key,
		key text unique,
		actor_kind text not null check (actor_kind in ('person', 'agent', 'operator')),
		actor text not null,
		action text not null,
		targets text[] not null,
		task text not null default '',
		detail text not null default '',
		outcome text not null default '' check (outcome in ('', 'succeeded', 'accepted', 'failed', 'rolledBack')),
		started_at timestamptz not null,
		ended_at timestamptz,
		check ((outcome = '') = (ended_at is null)));
	create index actions_started on actions (started_at desc, id desc)`,
	`alter table actions drop constraint actions_actor_kind_check,
		add constraint actions_actor_kind_check check (actor_kind in ('person', 'agent', 'operator', 'machine'))`,
	`create table context_entries (
		id bigint generated always as identity primary key,
		title text not null check (char_length(title) between 1 and 200),
		body text not null default '' check (octet_length(body) <= 20000),
		ref text not null default '',
		app text not null default '',
		owner text not null,
		readers text[] not null check (cardinality(readers) <= 50),
		created_at timestamptz not null default now(),
		updated_at timestamptz not null default now(),
		search tsvector generated always as (setweight(to_tsvector('simple', title), 'A') || setweight(to_tsvector('simple', body), 'B')) stored);
	create index context_entries_search on context_entries using gin (search);
	create index context_entries_readers on context_entries using gin (readers)`,
	// The owner is the account's id.
	`alter table context_entries add column owner_id text not null default '';
	alter table context_entries alter column owner_id drop default;
	alter table context_entries add constraint context_entries_owner_id_check check (owner_id <> '') not valid`,
	// One row per model call of an agent, at the transcript position its
	// turn starts at (E-169).
	`create table model_usage (
		task text not null,
		seq integer not null,
		agent text not null,
		model text not null,
		input_tokens bigint not null check (input_tokens >= 0),
		output_tokens bigint not null check (output_tokens >= 0),
		at timestamptz not null default now(),
		primary key (task, seq));
	create index model_usage_at on model_usage (at)`,
	// A turn made again after the agent restarted counts anew (E-184).
	`alter table model_usage add column call_id text not null default '';
	alter table model_usage drop constraint model_usage_pkey, add primary key (task, seq, call_id)`,
	// Files people send with tasks and replies (E-209).
	`create table attachments (
		id text primary key,
		task text,
		uploader text not null,
		name text not null,
		media_type text not null,
		size bigint not null check (size >= 0),
		data bytea not null,
		at timestamptz not null default now());
	create index attachments_task on attachments (task)`,
	// The day to look at an entry again (E-225).
	`alter table context_entries add column review_by date`,
	// Tokens the model gateway counted for keys from outside, which report
	// nothing themselves (E-232).
	`create table gateway_usage (
		account text not null,
		model text not null,
		input_tokens bigint not null check (input_tokens >= 0),
		output_tokens bigint not null check (output_tokens >= 0),
		at timestamptz not null default now());
	create index gateway_usage_at on gateway_usage (at)`,
	// What the cell's own apps write: the app's id, what it is and what
	// else of the app it names (E-239).
	`alter table context_entries add column external_id text not null default '',
		add column kind text not null default '', add column refs text[] not null default '{}';
	create unique index context_entries_external on context_entries (app, external_id) where external_id <> ''`,
	// The steps of a task (E-245): every API call of its agent, with the
	// start and end of its response.
	`create table task_steps (
		task text not null,
		n integer not null,
		run integer not null,
		at timestamptz not null,
		call text not null,
		key text not null default '',
		code integer not null default 0,
		excerpt text not null default '',
		primary key (task, n));
	create index task_steps_key on task_steps (task, key) where key <> ''`,
	// The person a model call worked for, for a department's budget (E-284).
	`alter table model_usage add column requester text not null default ''`,
}

// migrate brings the schema up to date on first use; the lock keeps two
// API processes from migrating at once.
func (d *DB) migrate(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready {
		return nil
	}
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(1, 0)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "create table if not exists schema_version (version integer not null)"); err != nil {
			return err
		}
		var v int
		if err := tx.QueryRow(ctx, "select coalesce(max(version), 0) from schema_version").Scan(&v); err != nil {
			return err
		}
		if v > len(migrations) {
			return fmt.Errorf("the schema is at version %d, newer than this API (%d)", v, len(migrations))
		}
		if v == len(migrations) {
			return nil
		}
		for i := v; i < len(migrations); i++ {
			// No arguments: pgx sends it as one simple query, so a
			// migration may hold several statements.
			if _, err := tx.Exec(ctx, migrations[i]); err != nil {
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		if _, err := tx.Exec(ctx, "delete from schema_version"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "insert into schema_version (version) values ($1)", len(migrations))
		return err
	})
	if err != nil {
		return fmt.Errorf("platform database: %w", err)
	}
	d.ready = true
	return nil
}

// Append stores items at positions from on in the transcript of task (its
// UID). A position it holds already keeps its item, so a repeated call
// changes nothing; a from past the end is ErrGap.
func (d *DB) Append(ctx context.Context, task string, from int, items []json.RawMessage) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(2, hashtext($1))", task); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, "select count(*) from task_items where task = $1", task).Scan(&n); err != nil {
			return err
		}
		if from > n {
			return fmt.Errorf("%w: the next position is %d", ErrGap, n)
		}
		for i, it := range items {
			if _, err := tx.Exec(ctx, "insert into task_items (task, seq, item) values ($1, $2, $3) on conflict do nothing", task, from+i, it); err != nil {
				return err
			}
		}
		return nil
	})
}

// Items is the transcript of task (its UID), in order.
func (d *DB) Items(ctx context.Context, task string) ([]Item, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, "select seq, at, item from task_items where task = $1 order by seq", task)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Item])
}

// Step is one API call of an agent in a task (E-245), recorded before the
// API serves it: its number in the task, the run it belongs to, its key in
// the run (E-184), the status it was answered with (0 until then) and an
// excerpt of its response, the part the model saw.
type Step struct {
	N       int       `json:"n"`
	Run     int32     `json:"run"`
	At      time.Time `json:"at"`
	Call    string    `json:"call"`
	Key     string    `json:"key,omitempty"`
	Code    int       `json:"code"`
	Excerpt string    `json:"excerpt,omitempty"`
}

// StepCount is how many steps a task has, and its last.
type StepCount struct {
	N    int
	Last Step
}

var (
	// ErrRunFull is a step past the most a run holds.
	ErrRunFull = errors.New("the run holds the most steps it can")
	// ErrStepRan is a call whose key ran before.
	ErrStepRan = errors.New("the call ran before")
)

// AddStep records st as the next step of task (its UID) and returns its
// number. A run holds at most max steps (ErrRunFull). A key that ran before
// returns that step too: with ErrStepRan and nothing recorded, unless
// repeat says the call may run again.
func (d *DB) AddStep(ctx context.Context, task string, st Step, max int, repeat bool) (n int, prior *Step, err error) {
	if err := d.migrate(ctx); err != nil {
		return 0, nil, err
	}
	err = pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(3, hashtext($1))", task); err != nil {
			return err
		}
		var inRun int
		if err := tx.QueryRow(ctx, "select count(*), coalesce(max(n), 0) from task_steps where task = $1 and run = $2", task, st.Run).Scan(&inRun, new(int)); err != nil {
			return err
		}
		if inRun >= max {
			return ErrRunFull
		}
		if st.Key != "" {
			rows, err := tx.Query(ctx, "select n, run, at, call, key, code, '' from task_steps where task = $1 and key = $2 order by n limit 1", task, st.Key)
			if err != nil {
				return err
			}
			found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Step])
			if err != nil {
				return err
			}
			if len(found) > 0 {
				prior = &found[0]
				if !repeat {
					return ErrStepRan
				}
			}
		}
		if err := tx.QueryRow(ctx, "select coalesce(max(n), 0) + 1 from task_steps where task = $1", task).Scan(&n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "insert into task_steps (task, n, run, at, call, key) values ($1, $2, $3, $4, $5, $6)", task, n, st.Run, st.At, st.Call, st.Key)
		return err
	})
	return n, prior, err
}

// AnswerStep records the status and the excerpt of step n of task.
func (d *DB) AnswerStep(ctx context.Context, task string, n, code int, excerpt string) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	_, err := d.pool.Exec(ctx, "update task_steps set code = $3, excerpt = $4 where task = $1 and n = $2", task, n, code, excerpt)
	return err
}

// Steps are the steps of task in order, with their excerpts if asked.
func (d *DB) Steps(ctx context.Context, task string, excerpts bool) ([]Step, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, "select n, run, at, call, key, code, case when $2 then excerpt else '' end from task_steps where task = $1 order by n", task, excerpts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Step])
}

// StepCounts are, by task, how many steps it has and its last.
func (d *DB) StepCounts(ctx context.Context, tasks []string) (map[string]StepCount, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, `select distinct on (task) task, n, run, at, call, key, code
		from task_steps where task = any($1) order by task, n desc`, tasks)
	if err != nil {
		return nil, err
	}
	out := map[string]StepCount{}
	var task string
	var st Step
	_, err = pgx.ForEachRow(rows, []any{&task, &st.N, &st.Run, &st.At, &st.Call, &st.Key, &st.Code}, func() error {
		out[task] = StepCount{N: st.N, Last: st}
		return nil
	})
	return out, err
}

// Scope is what a note is about: the whole cell, or one app by its name. A
// note about an app outlives the app, so a reinstall finds it again.
type Scope struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Scope kinds.
const (
	ScopeCell = "cell"
	ScopeApp  = "app"
)

// CellScope and AppScope name the two kinds of scope.
func CellScope() Scope           { return Scope{Kind: ScopeCell} }
func AppScope(name string) Scope { return Scope{Kind: ScopeApp, Name: name} }

// Writer kinds: an agent in a task, or a person (an admin) in the console.
const (
	ByAgent  = "agent"
	ByPerson = "person"
)

// Note is a fact kept for later tasks (E-105). A change to a note retires
// it and adds the new text as a note that replaces it, so every change can
// be undone; only a deletion is gone for good.
type Note struct {
	ID          int64      `json:"id,string"`
	Scope       Scope      `json:"scope"`
	Text        string     `json:"text"`
	WriterKind  string     `json:"writerKind"`
	Writer      string     `json:"writer"`
	Task        string     `json:"task,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	RetiredAt   *time.Time `json:"retiredAt,omitempty"`
	RetiredBy   string     `json:"retiredBy,omitempty"`
	RetiredTask string     `json:"retiredTask,omitempty"`
	Replaces    int64      `json:"replaces,string,omitempty"`
}

// MaxNotes is the most live notes a scope holds: notes go into every
// task's prompt, so they stay few and short. Retired notes stay
// RetiredFor, to be restored, and go then.
const (
	MaxNotes   = 50
	RetiredFor = 30 * 24 * time.Hour
)

var (
	ErrNoNote = errors.New("no such note")
	// ErrFull is a scope that holds MaxNotes live notes.
	ErrFull = errors.New("the scope holds the most notes it can")
	// ErrNoteState is a change that needs a live note given a retired one,
	// or the other way round.
	ErrNoteState = errors.New("the note cannot change so")
)

const noteCols = "id, scope_kind, scope_name, text, writer_kind, writer, task, created_at, retired_at, retired_by, retired_task, coalesce(replaces, 0)"

func scanNote(row pgx.CollectableRow) (Note, error) {
	var n Note
	err := row.Scan(&n.ID, &n.Scope.Kind, &n.Scope.Name, &n.Text, &n.WriterKind, &n.Writer, &n.Task,
		&n.CreatedAt, &n.RetiredAt, &n.RetiredBy, &n.RetiredTask, &n.Replaces)
	return n, err
}

// Notes are the notes in scopes (every scope for none), live ones only
// unless retired is set: cell notes first, then by app, oldest first.
func (d *DB) Notes(ctx context.Context, scopes []Scope, retired bool) ([]Note, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	kinds, names := []string{}, []string{}
	for _, s := range scopes {
		kinds, names = append(kinds, s.Kind), append(names, s.Name)
	}
	rows, err := d.pool.Query(ctx, "select "+noteCols+` from notes
		where ($1 or retired_at is null)
		and (cardinality($2::text[]) = 0 or (scope_kind, scope_name) in (select * from unnest($2::text[], $3::text[])))
		order by scope_kind <> 'cell', scope_name collate "C", id`, retired, kinds, names)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanNote)
}

// write runs f in a transaction that holds the notes' lock, after it drops
// the notes retired longer than RetiredFor: no write sees them.
// ponytail: one lock for every note write; a lock per scope if writes ever
// contend.
func (d *DB) write(ctx context.Context, f func(tx pgx.Tx) error) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(3, 0)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "delete from notes where retired_at < now() - make_interval(secs => $1)", RetiredFor.Seconds()); err != nil {
			return err
		}
		return f(tx)
	})
}

func (d *DB) note(ctx context.Context, tx pgx.Tx, id int64) (Note, error) {
	rows, err := tx.Query(ctx, "select "+noteCols+" from notes where id = $1", id)
	if err != nil {
		return Note{}, err
	}
	n, err := pgx.CollectExactlyOneRow(rows, scanNote)
	if errors.Is(err, pgx.ErrNoRows) {
		return Note{}, fmt.Errorf("%w: %d", ErrNoNote, id)
	}
	return n, err
}

// insert adds n as a live note of its scope, if the scope has room.
func (d *DB) insert(ctx context.Context, tx pgx.Tx, n Note) (Note, error) {
	var live int
	if err := tx.QueryRow(ctx, "select count(*) from notes where scope_kind = $1 and scope_name = $2 and retired_at is null",
		n.Scope.Kind, n.Scope.Name).Scan(&live); err != nil {
		return Note{}, err
	}
	if live >= MaxNotes {
		return Note{}, fmt.Errorf("%w (%d)", ErrFull, MaxNotes)
	}
	var replaces *int64
	if n.Replaces != 0 {
		replaces = &n.Replaces
	}
	rows, err := tx.Query(ctx, `insert into notes (scope_kind, scope_name, text, writer_kind, writer, task, replaces)
		values ($1, $2, $3, $4, $5, $6, $7) returning `+noteCols,
		n.Scope.Kind, n.Scope.Name, n.Text, n.WriterKind, n.Writer, n.Task, replaces)
	if err != nil {
		return Note{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanNote)
}

func (d *DB) retire(ctx context.Context, tx pgx.Tx, id int64, by, task string) error {
	_, err := tx.Exec(ctx, "update notes set retired_at = now(), retired_by = $2, retired_task = $3 where id = $1", id, by, task)
	return err
}

// AddNote adds n (scope, text and writer) as a live note.
func (d *DB) AddNote(ctx context.Context, n Note) (Note, error) {
	var out Note
	n.Replaces = 0
	err := d.write(ctx, func(tx pgx.Tx) (err error) {
		out, err = d.insert(ctx, tx, n)
		return err
	})
	return out, err
}

// ReplaceNote retires the live note id and adds n (text and writer) in its
// scope in its place. may, if set, sees the note first and can refuse.
func (d *DB) ReplaceNote(ctx context.Context, id int64, n Note, may func(Note) error) (Note, error) {
	var out Note
	err := d.write(ctx, func(tx pgx.Tx) error {
		old, err := d.note(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := checkLive(old, may); err != nil {
			return err
		}
		if err := d.retire(ctx, tx, id, n.Writer, n.Task); err != nil {
			return err
		}
		n.Scope, n.Replaces = old.Scope, id
		out, err = d.insert(ctx, tx, n)
		return err
	})
	return out, err
}

// RetireNote retires the live note id: later tasks no longer see it, and
// an admin can restore it. may, if set, sees the note first and can refuse.
func (d *DB) RetireNote(ctx context.Context, id int64, by, task string, may func(Note) error) (Note, error) {
	var out Note
	err := d.write(ctx, func(tx pgx.Tx) error {
		old, err := d.note(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := checkLive(old, may); err != nil {
			return err
		}
		if err := d.retire(ctx, tx, id, by, task); err != nil {
			return err
		}
		out, err = d.note(ctx, tx, id)
		return err
	})
	return out, err
}

func checkLive(n Note, may func(Note) error) error {
	if n.RetiredAt != nil {
		return fmt.Errorf("%w: note %d is retired", ErrNoteState, n.ID)
	}
	if may != nil {
		return may(n)
	}
	return nil
}

// RestoreNote makes the retired note id live again and retires the live
// note that replaced it, directly or through later changes, if there is
// one: an undo of the changes since.
func (d *DB) RestoreNote(ctx context.Context, id int64, by string) (Note, error) {
	var out Note
	err := d.write(ctx, func(tx pgx.Tx) error {
		old, err := d.note(ctx, tx, id)
		if err != nil {
			return err
		}
		if old.RetiredAt == nil {
			return fmt.Errorf("%w: note %d is live", ErrNoteState, id)
		}
		// replaces always names an older note: the chain has no cycle.
		tag, err := tx.Exec(ctx, `with recursive later (id) as (
				select id from notes where replaces = $1
				union all select n.id from notes n join later l on n.replaces = l.id)
			update notes set retired_at = now(), retired_by = $2, retired_task = ''
			where id in (select id from later) and retired_at is null`, id, by)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var live int
			if err := tx.QueryRow(ctx, "select count(*) from notes where scope_kind = $1 and scope_name = $2 and retired_at is null",
				old.Scope.Kind, old.Scope.Name).Scan(&live); err != nil {
				return err
			}
			if live >= MaxNotes {
				return fmt.Errorf("%w (%d)", ErrFull, MaxNotes)
			}
		}
		if _, err := tx.Exec(ctx, "update notes set retired_at = null, retired_by = '', retired_task = '' where id = $1", id); err != nil {
			return err
		}
		out, err = d.note(ctx, tx, id)
		return err
	})
	return out, err
}

// DeleteNote removes the retired note id for good, for a note that must
// not stay even retired (a leaked password, say); a live note is retired
// first. A note that replaced it keeps its text.
func (d *DB) DeleteNote(ctx context.Context, id int64) error {
	return d.write(ctx, func(tx pgx.Tx) error {
		old, err := d.note(ctx, tx, id)
		if err != nil {
			return err
		}
		if old.RetiredAt == nil {
			return fmt.Errorf("%w: note %d is live", ErrNoteState, id)
		}
		_, err = tx.Exec(ctx, "delete from notes where id = $1", id)
		return err
	})
}

// Memory keeps transcripts and notes in memory, for tests: what DB does,
// without a database.
type Memory struct {
	mu      sync.Mutex
	items   map[string][]Item
	steps   map[string][]Step
	notes   []Note
	actions []Action
	entries []ContextEntry
	usage   []Usage
	gateway []GatewayUsage
	files   []memFile
	ids     int64
}

func (m *Memory) Append(_ context.Context, task string, from int, items []json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	have := m.items[task]
	if from > len(have) {
		return fmt.Errorf("%w: the next position is %d", ErrGap, len(have))
	}
	for i, it := range items {
		if from+i >= len(have) {
			have = append(have, Item{Seq: from + i, At: time.Now().UTC(), Item: it})
		}
	}
	if m.items == nil {
		m.items = map[string][]Item{}
	}
	m.items[task] = have
	return nil
}

func (m *Memory) Items(_ context.Context, task string) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Item{}, m.items[task]...), nil
}

func (m *Memory) AddStep(_ context.Context, task string, st Step, max int, repeat bool) (int, *Step, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	have := m.steps[task]
	inRun := 0
	for _, x := range have {
		if x.Run == st.Run {
			inRun++
		}
	}
	if inRun >= max {
		return 0, nil, ErrRunFull
	}
	var prior *Step
	if i := slices.IndexFunc(have, func(x Step) bool { return st.Key != "" && x.Key == st.Key }); i >= 0 {
		p := have[i]
		p.Excerpt = ""
		prior = &p
		if !repeat {
			return 0, prior, ErrStepRan
		}
	}
	st.N, st.Code, st.Excerpt = len(have)+1, 0, ""
	if m.steps == nil {
		m.steps = map[string][]Step{}
	}
	m.steps[task] = append(have, st)
	return st.N, prior, nil
}

func (m *Memory) AnswerStep(_ context.Context, task string, n, code int, excerpt string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if have := m.steps[task]; n >= 1 && n <= len(have) {
		have[n-1].Code, have[n-1].Excerpt = code, excerpt
	}
	return nil
}

func (m *Memory) Steps(_ context.Context, task string, excerpts bool) ([]Step, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := slices.Clone(m.steps[task])
	if !excerpts {
		for i := range out {
			out[i].Excerpt = ""
		}
	}
	return out, nil
}

func (m *Memory) StepCounts(_ context.Context, tasks []string) (map[string]StepCount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]StepCount{}
	for _, t := range tasks {
		if have := m.steps[t]; len(have) > 0 {
			last := have[len(have)-1]
			last.Excerpt = ""
			out[t] = StepCount{N: len(have), Last: last}
		}
	}
	return out, nil
}

func (m *Memory) Notes(_ context.Context, scopes []Scope, retired bool) ([]Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Note{}
	for _, n := range m.notes {
		if (retired || n.RetiredAt == nil) && (len(scopes) == 0 || slices.Contains(scopes, n.Scope)) {
			out = append(out, n)
		}
	}
	app := func(n Note) int {
		if n.Scope.Kind == ScopeCell {
			return 0
		}
		return 1
	}
	slices.SortFunc(out, func(a, b Note) int {
		return cmp.Or(cmp.Compare(app(a), app(b)), cmp.Compare(a.Scope.Name, b.Scope.Name), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// purge drops the notes retired longer than RetiredFor, as DB.write does.
func (m *Memory) purge() {
	old := time.Now().Add(-RetiredFor)
	m.notes = slices.DeleteFunc(m.notes, func(n Note) bool {
		if n.RetiredAt != nil && n.RetiredAt.Before(old) {
			m.unlink(n.ID)
			return true
		}
		return false
	})
}

// unlink clears replaces where it names id, as the foreign key does.
func (m *Memory) unlink(id int64) {
	for k := range m.notes {
		if m.notes[k].Replaces == id {
			m.notes[k].Replaces = 0
		}
	}
}

func (m *Memory) find(id int64) (int, error) {
	i := slices.IndexFunc(m.notes, func(n Note) bool { return n.ID == id })
	if i < 0 {
		return 0, fmt.Errorf("%w: %d", ErrNoNote, id)
	}
	return i, nil
}

func (m *Memory) live(s Scope) int {
	k := 0
	for _, n := range m.notes {
		if n.Scope == s && n.RetiredAt == nil {
			k++
		}
	}
	return k
}

func (m *Memory) insert(n Note) (Note, error) {
	if m.live(n.Scope) >= MaxNotes {
		return Note{}, fmt.Errorf("%w (%d)", ErrFull, MaxNotes)
	}
	m.ids++
	n.ID, n.CreatedAt, n.RetiredAt, n.RetiredBy, n.RetiredTask = m.ids, time.Now().UTC(), nil, "", ""
	m.notes = append(m.notes, n)
	return n, nil
}

func (m *Memory) retire(i int, by, task string) {
	now := time.Now().UTC()
	m.notes[i].RetiredAt, m.notes[i].RetiredBy, m.notes[i].RetiredTask = &now, by, task
}

func (m *Memory) AddNote(_ context.Context, n Note) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purge()
	n.Replaces = 0
	return m.insert(n)
}

func (m *Memory) ReplaceNote(_ context.Context, id int64, n Note, may func(Note) error) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purge()
	i, err := m.find(id)
	if err != nil {
		return Note{}, err
	}
	if err := checkLive(m.notes[i], may); err != nil {
		return Note{}, err
	}
	m.retire(i, n.Writer, n.Task)
	n.Scope, n.Replaces = m.notes[i].Scope, id
	return m.insert(n)
}

func (m *Memory) RetireNote(_ context.Context, id int64, by, task string, may func(Note) error) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purge()
	i, err := m.find(id)
	if err != nil {
		return Note{}, err
	}
	if err := checkLive(m.notes[i], may); err != nil {
		return Note{}, err
	}
	m.retire(i, by, task)
	return m.notes[i], nil
}

func (m *Memory) RestoreNote(_ context.Context, id int64, by string) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purge()
	i, err := m.find(id)
	if err != nil {
		return Note{}, err
	}
	if m.notes[i].RetiredAt == nil {
		return Note{}, fmt.Errorf("%w: note %d is live", ErrNoteState, id)
	}
	later, live := map[int64]bool{id: true}, []int{}
	for k, n := range m.notes { // ids ascend, so a change comes after what it replaces
		if later[n.Replaces] {
			later[n.ID] = true
			if n.RetiredAt == nil {
				live = append(live, k)
			}
		}
	}
	if len(live) == 0 && m.live(m.notes[i].Scope) >= MaxNotes {
		return Note{}, fmt.Errorf("%w (%d)", ErrFull, MaxNotes)
	}
	for _, k := range live {
		m.retire(k, by, "")
	}
	m.notes[i].RetiredAt, m.notes[i].RetiredBy, m.notes[i].RetiredTask = nil, "", ""
	return m.notes[i], nil
}

func (m *Memory) DeleteNote(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purge()
	i, err := m.find(id)
	if err != nil {
		return err
	}
	if m.notes[i].RetiredAt == nil {
		return fmt.Errorf("%w: note %d is live", ErrNoteState, id)
	}
	m.notes = slices.Delete(m.notes, i, i+1)
	m.unlink(id)
	return nil
}
