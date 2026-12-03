package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Attachment is a file a person sent with a task or a reply (E-209),
// without its data.
type Attachment struct {
	ID string
	// Task is the UID of the task the file belongs to; empty until a task
	// or a reply names it.
	Task      string
	Uploader  string
	Name      string
	MediaType string
	Size      int64
	At        time.Time
}

// How long files stay: one no task named, and any at all (E-209).
const (
	unboundFor  = 24 * time.Hour
	attachedFor = 30 * 24 * time.Hour
)

// live is the SQL condition of a file whose time is not over.
var live = fmt.Sprintf("(at > now() - make_interval(secs => %d) or task is not null and at > now() - make_interval(secs => %d))",
	int(unboundFor.Seconds()), int(attachedFor.Seconds()))

// prune lets go of the files whose time is over.
func prune(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) error {
	_, err := q.Exec(ctx, "delete from attachments where not "+live)
	return err
}

var (
	// ErrNoRoom is a file that would take the files of the cell past their room.
	ErrNoRoom = errors.New("the files sent to agents take all the room they have")
	// ErrNoFile is a file the store does not hold (any more).
	ErrNoFile = errors.New("no such file")
)

// PutAttachment keeps a new file with data, after it let go of the files
// whose time is over, while all files stay within room bytes.
func (d *DB) PutAttachment(ctx context.Context, a Attachment, data []byte, room int64) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(3, 0)"); err != nil {
			return err
		}
		if err := prune(ctx, tx); err != nil {
			return err
		}
		var used int64
		if err := tx.QueryRow(ctx, "select coalesce(sum(size), 0)::bigint from attachments").Scan(&used); err != nil {
			return err
		}
		if used+int64(len(data)) > room {
			return ErrNoRoom
		}
		_, err := tx.Exec(ctx, `insert into attachments (id, uploader, name, media_type, size, data) values ($1, $2, $3, $4, $5, $6)`,
			a.ID, a.Uploader, a.Name, a.MediaType, len(data), data)
		return err
	})
}

// Attachments are the files of ids and those of task (a UID; "" for none),
// without their data.
func (d *DB) Attachments(ctx context.Context, task string, ids []string) ([]Attachment, error) {
	if err := d.migrate(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, `select id, coalesce(task, ''), uploader, name, media_type, size, at from attachments
		where (id = any($2) or ($1 <> '' and task = $1)) and `+live+` order by at, id`, task, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Attachment])
}

// BindAttachments gives the files of ids that uploader sent to task (a
// UID), unless another task has them, and tells how many of ids task has now.
func (d *DB) BindAttachments(ctx context.Context, task, uploader string, ids []string) (int, error) {
	if err := d.migrate(ctx); err != nil {
		return 0, err
	}
	tag, err := d.pool.Exec(ctx, `update attachments set task = $1 where id = any($3) and uploader = $2 and (task is null or task = $1) and `+live,
		task, uploader, ids)
	return int(tag.RowsAffected()), err
}

// PruneAttachments lets go of the files whose time is over; the API runs
// it every hour, so they go in a cell where nobody sends or reads files.
func (d *DB) PruneAttachments(ctx context.Context) error {
	if err := d.migrate(ctx); err != nil {
		return err
	}
	return prune(ctx, d.pool)
}

// AttachmentData is the file id with its data, or ErrNoFile.
func (d *DB) AttachmentData(ctx context.Context, id string) (Attachment, []byte, error) {
	if err := d.migrate(ctx); err != nil {
		return Attachment{}, nil, err
	}
	var a Attachment
	var data []byte
	err := d.pool.QueryRow(ctx, `select id, coalesce(task, ''), uploader, name, media_type, size, at, data from attachments where id = $1 and `+live, id).
		Scan(&a.ID, &a.Task, &a.Uploader, &a.Name, &a.MediaType, &a.Size, &a.At, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return Attachment{}, nil, ErrNoFile
	}
	return a, data, err
}

type memFile struct {
	Attachment
	data []byte
}

func (f memFile) live(now time.Time) bool {
	return f.At.After(now.Add(-unboundFor)) || f.Task != "" && f.At.After(now.Add(-attachedFor))
}

func (m *Memory) PutAttachment(_ context.Context, a Attachment, data []byte, room int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.files = slices.DeleteFunc(m.files, func(f memFile) bool { return !f.live(now) })
	used := int64(len(data))
	for _, f := range m.files {
		used += f.Size
	}
	if used > room {
		return ErrNoRoom
	}
	a.Task, a.Size, a.At = "", int64(len(data)), now
	m.files = append(m.files, memFile{a, slices.Clone(data)})
	return nil
}

func (m *Memory) Attachments(_ context.Context, task string, ids []string) ([]Attachment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Attachment{}
	for _, f := range m.files {
		if (slices.Contains(ids, f.ID) || task != "" && f.Task == task) && f.live(time.Now()) {
			out = append(out, f.Attachment)
		}
	}
	return out, nil
}

func (m *Memory) BindAttachments(_ context.Context, task, uploader string, ids []string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for i, f := range m.files {
		if slices.Contains(ids, f.ID) && f.Uploader == uploader && (f.Task == "" || f.Task == task) && f.live(time.Now()) {
			m.files[i].Task = task
			n++
		}
	}
	return n, nil
}

func (m *Memory) AttachmentData(_ context.Context, id string) (Attachment, []byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.files {
		if f.ID == id && f.live(time.Now()) {
			return f.Attachment, slices.Clone(f.data), nil
		}
	}
	return Attachment{}, nil, ErrNoFile
}
