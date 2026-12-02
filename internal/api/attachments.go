package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Attachments keeps the files people send to agents with tasks and
// replies (E-209).
type Attachments interface {
	PutAttachment(ctx context.Context, a store.Attachment, data []byte, room int64) error
	Attachments(ctx context.Context, task string, ids []string) ([]store.Attachment, error)
	BindAttachments(ctx context.Context, task, uploader string, ids []string) (int, error)
	AttachmentData(ctx context.Context, id string) (store.Attachment, []byte, error)
}

// The bounds of files (E-209): a model reads a text file whole, every
// file goes to the model again on each turn of its task, and all files of
// the cell live in its database.
const (
	maxFile      = 5 << 20
	maxTextFile  = 32 << 10
	maxFiles     = 4
	maxTaskFiles = 20
	maxTaskBytes = 10 << 20
	fileRoom     = 256 << 20
)

// sniffed are the types of files a model reads besides text, as
// http.DetectContentType names them.
var sniffed = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"}

func (s *Server) attachments() (Attachments, error) {
	if s.Attachments == nil {
		return nil, errorf(http.StatusServiceUnavailable, "the cell has no platform database")
	}
	return s.Attachments, nil
}

// fileType is the type of data by its content: an image, a PDF or UTF-8
// text; "" for any other.
func fileType(data []byte) string {
	if t := http.DetectContentType(data); slices.Contains(sniffed, t) {
		return t
	}
	if utf8.Valid(data) && !bytes.Contains(data, []byte{0}) {
		return "text/plain"
	}
	return ""
}

// fileName is the base name of a file as a person's device named it,
// without control characters, at most 200 characters.
func fileName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	if r := []rune(strings.TrimSpace(name)); len(r) > 200 {
		name = string(r[:200])
	}
	if name = strings.TrimSpace(name); name == "" {
		return "file"
	}
	return name
}

// uploadAttachment keeps a file a person sends with their next task or
// reply (E-209); a file no task names goes after a day.
func (s *Server) uploadAttachment(w http.ResponseWriter, r *http.Request, c *Caller) error {
	as, err := s.attachments()
	if err != nil {
		return err
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFile))
	if errors.As(err, new(*http.MaxBytesError)) {
		return errorf(http.StatusRequestEntityTooLarge, "a file has at most %d MiB", maxFile>>20)
	}
	if err != nil {
		return errorf(http.StatusBadRequest, "file: %v", err)
	}
	if len(data) == 0 {
		return errorf(http.StatusBadRequest, "the file is empty")
	}
	kind := fileType(data)
	if kind == "" {
		return errorf(http.StatusUnsupportedMediaType, "an agent reads images (PNG, JPEG, GIF, WebP), PDFs and UTF-8 text")
	}
	if kind == "text/plain" && len(data) > maxTextFile {
		return errorf(http.StatusRequestEntityTooLarge, "a text file has at most %d KiB: the model reads it whole", maxTextFile>>10)
	}
	a := store.Attachment{ID: strings.ToLower(rand.Text()), Uploader: c.Username, Name: fileName(r.URL.Query().Get("name")), MediaType: kind}
	if err := as.PutAttachment(r.Context(), a, data, fileRoom); errors.Is(err, store.ErrNoRoom) {
		return errorf(http.StatusInsufficientStorage, "%v (%d MiB): a file goes after 30 days, one no task names after a day", err, fileRoom>>20)
	} else if err != nil {
		return err
	}
	affects(r.Context(), "attachment/"+a.ID)
	writeJSON(w, http.StatusCreated, cellv1.TaskAttachment{ID: a.ID, Name: a.Name, MediaType: kind, Size: int64(len(data))})
	return nil
}

// files are the files of ids that c sends to task (its UID; "" for a new
// one), in their order, within the bounds of a message and of a task.
func (s *Server) files(ctx context.Context, c *Caller, task string, ids []string) ([]cellv1.TaskAttachment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	as, err := s.attachments()
	if err != nil {
		return nil, err
	}
	if len(ids) > maxFiles {
		return nil, errorf(http.StatusBadRequest, "a message has at most %d files", maxFiles)
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return nil, errorf(http.StatusBadRequest, "file %s is named twice", id)
		}
	}
	rows, err := as.Attachments(ctx, task, ids)
	if err != nil {
		return nil, err
	}
	var size int64
	for _, a := range rows {
		size += a.Size
	}
	if len(rows) > maxTaskFiles || size > maxTaskBytes {
		return nil, errorf(http.StatusBadRequest, "a task has at most %d files and %d MiB: start a new task", maxTaskFiles, maxTaskBytes>>20)
	}
	out := make([]cellv1.TaskAttachment, 0, len(ids))
	for _, id := range ids {
		i := slices.IndexFunc(rows, func(a store.Attachment) bool { return a.ID == id })
		if i < 0 || rows[i].Uploader != c.Username || rows[i].Task != "" && rows[i].Task != task {
			return nil, errorf(http.StatusBadRequest, "no file %s to send: send it again (one no task names stays a day)", id)
		}
		a := rows[i]
		out = append(out, cellv1.TaskAttachment{ID: a.ID, Name: a.Name, MediaType: a.MediaType, Size: a.Size})
	}
	return out, nil
}

// getAttachment is a file sent with task, for its agent and for people.
func (s *Server) getAttachment(w http.ResponseWriter, r *http.Request, c *Caller) error {
	as, err := s.attachments()
	if err != nil {
		return err
	}
	ctx := r.Context()
	t, err := s.task(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	if agentOf(ctx) != nil && t.Status.Assignee != c.Username {
		return errorf(http.StatusForbidden, "an agent reads only the files of its own tasks")
	}
	key, err := transcriptOf(t)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	a, data, err := as.AttachmentData(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNoFile) {
		return err
	}
	// A task's own files are bound once it is created; if that failed,
	// they are now.
	if err == nil && a.Task == "" && a.Uploader == t.Spec.Requester.Name &&
		slices.ContainsFunc(t.Spec.Attachments, func(f cellv1.TaskAttachment) bool { return f.ID == id }) {
		n, err := as.BindAttachments(ctx, key, a.Uploader, []string{id})
		if err != nil {
			return err
		}
		if n == 1 {
			a.Task = key
		}
	}
	if err != nil || a.Task != key {
		return errorf(http.StatusNotFound, "task %s has no file %s (any more)", t.Name, id)
	}
	kind := a.MediaType
	if kind == "text/plain" {
		kind += "; charset=utf-8"
		// What reaches a model goes without secrets, as logs do; people
		// read the file as sent.
		if agentOf(ctx) != nil {
			data = []byte(cell.WithholdText(string(data)))
		}
	}
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	return nil
}
