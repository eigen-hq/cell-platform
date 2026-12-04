package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// ContextEntry is a piece of knowledge a person shares with the cell's
// people and the agents working for them (E-147): a text, a link to where
// the rest lives, or both. Readers name who may read it besides its owner:
// ReadersAll or Group(name).
type ContextEntry struct {
	ID    int64  `json:"id,string"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Ref   string `json:"ref,omitempty"`
	// App is the app it is about, empty for the whole cell.
	App   string `json:"app,omitempty"`
	Owner string `json:"owner"`
	// OwnerID is the owner's account id, which no later account of the
	// same name gets.
	OwnerID string `json:"-"`
	// Mine is whether the caller owns it; the API sets it per call.
	Mine    bool     `json:"mine"`
	Readers []string `json:"readers"`
	// Names are the usernames of the persons among the readers; the API
	// sets them per call.
	Names     map[string]string `json:"names,omitempty"`
	CreatedAt time.Time         `json:"createdAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
	// ReviewBy is the day, as 2006-01-02, its owner looks at it again;
	// empty for none (E-225).
	ReviewBy string `json:"reviewBy,omitempty"`
	// Snippet is where the body matched a search, as plain text.
	Snippet string `json:"snippet,omitempty"`
	// ExternalID is the id the app App gave an entry it wrote itself, empty
	// for a person's entry (E-239). Only that app changes it.
	ExternalID string `json:"externalId,omitempty"`
	// Kind is what an app's entry is: document, ticket or person.
	Kind string `json:"kind,omitempty"`
	// Refs are the ids of the app's other entries an app's entry names.
	Refs []string `json:"refs,omitempty"`
}

// ReadersAll stands for every person of the cell.
const ReadersAll = "*"

// ReadersCheck, among an app's entry's readers, makes the app say at each
// read whether the person may read it (E-241); the other readers bound who
// is asked. No person's or app's reader is written so.
const ReadersCheck = "check"

// Group names a group's members as readers.
func Group(name string) string { return "group:" + name }

// ContextQuery picks the entries a reader sees: those whose readers share
// one of Principals (ReadersAll and the reader's groups), or that the
// account User owns. Text, if set, must match title or body, words also as
// prefixes; App, if set, picks one app's entries, Apps, if not nil, only
// those of the apps it lists ("" is the cell), Owners, if not nil, only
// those these accounts own. ID picks one entry.
type ContextQuery struct {
	Text       string
	App        string
	Apps       []string
	Owners     []string
	Principals []string
	User       string
	ID         int64
	Limit      int
}

// ErrNoEntry is an entry that is not there, or not the caller's.
var ErrNoEntry = errors.New("no such entry")

// ErrStaleEntry is a change to an entry that changed since it was read.
var ErrStaleEntry = errors.New("the entry changed since it was read")

const entryCols = "id, title, body, ref, app, owner, owner_id, readers, created_at, updated_at, coalesce(to_char(review_by, 'YYYY-MM-DD'), ''), external_id, kind, refs"

func scanEntry(row pgx.CollectableRow) (ContextEntry, error) {
	var e ContextEntry
	err := row.Scan(&e.ID, &e.Title, &e.Body, &e.Ref, &e.App, &e.Owner, &e.OwnerID, &e.Readers, &e.CreatedAt, &e.UpdatedAt, &e.ReviewBy, &e.ExternalID, &e.Kind, &e.Refs, &e.Snippet)
	return e, err
}

// ctxQuery is $1 as a web search (words, "phrases", or, -word) whose
// words also match as prefixes, so backup finds backups.
const ctxQuery = `regexp_replace(websearch_to_tsquery('simple', $1)::text, '''(?:[^'']|'''')*''', '\&:*', 'g')::tsquery`

// ContextEntries are the entries q picks, best match first, newest first
// without Text.
func (d *DB) ContextEntries(ctx context.Context, q ContextQuery) ([]ContextEntry, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, "select "+entryCols+`,
			case when $1 = '' then '' else ts_headline('simple', body, `+ctxQuery+`, 'MaxFragments=1, MaxWords=30, MinWords=10, StartSel="", StopSel=""') end
		from context_entries
		where (readers && $2::text[] or owner_id = $3)
		and ($4::text[] is null or app = any($4))
		and ($5 = '' or app = $5)
		and ($6 = 0 or id = $6)
		and ($8::text[] is null or owner_id = any($8))
		and ($1 = '' or search @@ `+ctxQuery+`)
		order by case when $1 = '' then 0 else ts_rank(search, `+ctxQuery+`) end desc, id desc
		limit $7`, q.Text, q.Principals, q.User, q.Apps, q.App, q.ID, q.Limit, q.Owners)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEntry)
}

// AddContextEntry adds e as its owner's.
func (d *DB) AddContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error) {
	if err := d.migrate(ctx); err != nil {
		return ContextEntry{}, err
	}
	rows, err := d.pool.Query(ctx, `insert into context_entries (title, body, ref, app, owner, owner_id, readers, review_by)
		values ($1, $2, $3, $4, $5, $6, $7, nullif($8, '')::date) returning `+entryCols+", ''", e.Title, e.Body, e.Ref, e.App, e.Owner, e.OwnerID, e.Readers, e.ReviewBy)
	if err != nil {
		return ContextEntry{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanEntry)
}

// PutAppEntries writes what the app app sends (E-239): es by their
// ExternalID, new or replacing the app's entry of that id, and deletes the
// app's entries of the ids in gone; all or nothing.
func (d *DB) PutAppEntries(ctx context.Context, app string, es []ContextEntry, gone []string) (int64, error) {
	if err := d.migrate(ctx); err != nil {
		return 0, err
	}
	var n int64
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		for _, e := range es {
			if _, err := tx.Exec(ctx, `insert into context_entries (title, body, ref, app, owner, owner_id, readers, external_id, kind, refs)
				values ($1, $2, $3, $4, $5, $6, $7, $8, $9, coalesce($10::text[], '{}'))
				on conflict (app, external_id) where external_id <> '' do update set title = excluded.title, body = excluded.body, ref = excluded.ref,
				owner = excluded.owner, owner_id = excluded.owner_id, readers = excluded.readers, kind = excluded.kind, refs = excluded.refs,
				updated_at = greatest(now(), context_entries.updated_at + interval '1 microsecond')`,
				e.Title, e.Body, e.Ref, app, e.Owner, e.OwnerID, e.Readers, e.ExternalID, e.Kind, e.Refs); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, "delete from context_entries where app = $1 and external_id <> '' and external_id = any($2)", app, gone)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

// AppEntryIDs are the ids of what the app app wrote, so it finds those it
// deleted (E-241).
// ponytail: all in one answer; page when an app holds 100,000s.
func (d *DB) AppEntryIDs(ctx context.Context, app string) ([]string, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, "select external_id from context_entries where app = $1 and external_id <> '' order by external_id", app)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DropAppEntries deletes what apps wrote that are not among keep: an app
// that is gone or writes no more takes its entries along.
func (d *DB) DropAppEntries(ctx context.Context, keep []string) (int64, error) {
	if err := d.migrate(ctx); err != nil {
		return 0, err
	}
	tag, err := d.pool.Exec(ctx, "delete from context_entries where external_id <> '' and not app = any(coalesce($1::text[], '{}'))", keep)
	return tag.RowsAffected(), err
}

// UpdateContextEntry replaces what entry e.ID says and who reads it, if
// the account e.OwnerID owns it and it was last changed at e.UpdatedAt.
func (d *DB) UpdateContextEntry(ctx context.Context, e ContextEntry) (ContextEntry, error) {
	if err := d.migrate(ctx); err != nil {
		return ContextEntry{}, err
	}
	rows, err := d.pool.Query(ctx, `update context_entries set title = $3, body = $4, ref = $5, app = $6, readers = $7, owner = $8, review_by = nullif($11, '')::date,
		-- The version moves on, also when the clock repeats or goes back.
		updated_at = greatest(now(), updated_at + interval '1 microsecond')
		-- pgx sends microseconds: a finer version ($10 false) is none the database gave.
		where id = $1 and owner_id = $2 and external_id = '' and updated_at = $9 and $10 returning `+entryCols+", ''",
		e.ID, e.OwnerID, e.Title, e.Body, e.Ref, e.App, e.Readers, e.Owner, e.UpdatedAt, e.UpdatedAt.Nanosecond()%1000 == 0, e.ReviewBy)
	if err != nil {
		return ContextEntry{}, err
	}
	out, err := pgx.CollectExactlyOneRow(rows, scanEntry)
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	var owned bool
	if err := d.pool.QueryRow(ctx, "select exists (select 1 from context_entries where id = $1 and owner_id = $2 and external_id = '')", e.ID, e.OwnerID).Scan(&owned); err != nil {
		return ContextEntry{}, err
	}
	if owned {
		return ContextEntry{}, fmt.Errorf("%w: %d", ErrStaleEntry, e.ID)
	}
	return ContextEntry{}, fmt.Errorf("%w: %d of %s", ErrNoEntry, e.ID, e.OwnerID)
}

// DeleteContextEntry deletes entry id, if the account owner owns it.
func (d *DB) DeleteContextEntry(ctx context.Context, id int64, owner string) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	tag, err := d.pool.Exec(ctx, "delete from context_entries where id = $1 and owner_id = $2 and external_id = ''", id, owner)
	if err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("%w: %d of %s", ErrNoEntry, id, owner)
	}
	return err
}

// words splits s as the search does: lowercase runs of letters and digits.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// ponytail: the double matches every query word as a prefix of a word in
// title or body and knows no or, phrases or ranking; the contract test
// asks no more of it.
func (m *Memory) ContextEntries(_ context.Context, q ContextQuery) ([]ContextEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ContextEntry{}
	for _, e := range slices.Backward(m.entries) {
		seen := e.OwnerID == q.User || slices.ContainsFunc(e.Readers, func(r string) bool { return slices.Contains(q.Principals, r) })
		if !seen || (q.Apps != nil && !slices.Contains(q.Apps, e.App)) || (q.Owners != nil && !slices.Contains(q.Owners, e.OwnerID)) || (q.App != "" && e.App != q.App) || (q.ID != 0 && e.ID != q.ID) {
			continue
		}
		have := words(e.Title + " " + e.Body)
		if !all(words(q.Text), func(w string) bool {
			return slices.ContainsFunc(have, func(h string) bool { return strings.HasPrefix(h, w) })
		}) {
			continue
		}
		e.Readers = slices.Clone(e.Readers)
		out = append(out, e)
		if len(out) == q.Limit {
			break
		}
	}
	return out, nil
}

func all[T any](s []T, f func(T) bool) bool {
	return !slices.ContainsFunc(s, func(v T) bool { return !f(v) })
}

func (m *Memory) AddContextEntry(_ context.Context, e ContextEntry) (ContextEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids++
	e.ID, e.CreatedAt, e.UpdatedAt, e.Snippet = m.ids, time.Now().UTC(), time.Now().UTC(), ""
	e.Readers = slices.Clone(e.Readers)
	m.entries = append(m.entries, e)
	return e, nil
}

func (m *Memory) entry(id int64, owner string) (int, error) {
	i := slices.IndexFunc(m.entries, func(e ContextEntry) bool { return e.ID == id && e.OwnerID == owner && e.ExternalID == "" })
	if i < 0 {
		return 0, fmt.Errorf("%w: %d of %s", ErrNoEntry, id, owner)
	}
	return i, nil
}

func (m *Memory) UpdateContextEntry(_ context.Context, e ContextEntry) (ContextEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, err := m.entry(e.ID, e.OwnerID)
	if err != nil {
		return ContextEntry{}, err
	}
	old := m.entries[i]
	if !old.UpdatedAt.Equal(e.UpdatedAt) {
		return ContextEntry{}, fmt.Errorf("%w: %d", ErrStaleEntry, e.ID)
	}
	e.CreatedAt, e.UpdatedAt, e.Snippet, e.Readers = old.CreatedAt, later(old.UpdatedAt), "", slices.Clone(e.Readers)
	m.entries[i] = e
	return e, nil
}

// later is now, or just after t if the clock repeats or went back.
func later(t time.Time) time.Time {
	now := time.Now().UTC()
	if now.After(t) {
		return now
	}
	return t.Add(time.Microsecond)
}

func (m *Memory) DeleteContextEntry(_ context.Context, id int64, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, err := m.entry(id, owner)
	if err != nil {
		return err
	}
	m.entries = slices.Delete(m.entries, i, i+1)
	return nil
}

func (m *Memory) PutAppEntries(_ context.Context, app string, es []ContextEntry, gone []string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range es {
		e.App, e.Snippet, e.Readers, e.Refs = app, "", slices.Clone(e.Readers), slices.Clone(e.Refs)
		i := slices.IndexFunc(m.entries, func(o ContextEntry) bool { return o.App == app && o.ExternalID == e.ExternalID })
		if i < 0 {
			m.ids++
			e.ID, e.CreatedAt, e.UpdatedAt = m.ids, time.Now().UTC(), time.Now().UTC()
			m.entries = append(m.entries, e)
			continue
		}
		e.ID, e.CreatedAt, e.UpdatedAt = m.entries[i].ID, m.entries[i].CreatedAt, later(m.entries[i].UpdatedAt)
		m.entries[i] = e
	}
	n := len(m.entries)
	m.entries = slices.DeleteFunc(m.entries, func(e ContextEntry) bool {
		return e.App == app && e.ExternalID != "" && slices.Contains(gone, e.ExternalID)
	})
	return int64(n - len(m.entries)), nil
}

func (m *Memory) AppEntryIDs(_ context.Context, app string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := []string{}
	for _, e := range m.entries {
		if e.App == app && e.ExternalID != "" {
			ids = append(ids, e.ExternalID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (m *Memory) DropAppEntries(_ context.Context, keep []string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.entries)
	m.entries = slices.DeleteFunc(m.entries, func(e ContextEntry) bool { return e.ExternalID != "" && !slices.Contains(keep, e.App) })
	return int64(n - len(m.entries)), nil
}
