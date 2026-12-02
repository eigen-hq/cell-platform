package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Notes keeps what agents and admins want later tasks to know (E-105), in
// the platform database.
type Notes interface {
	Notes(ctx context.Context, scopes []store.Scope, retired bool) ([]store.Note, error)
	AddNote(ctx context.Context, n store.Note) (store.Note, error)
	ReplaceNote(ctx context.Context, id int64, n store.Note, may func(store.Note) error) (store.Note, error)
	RetireNote(ctx context.Context, id int64, by, task string, may func(store.Note) error) (store.Note, error)
	RestoreNote(ctx context.Context, id int64, by string) (store.Note, error)
	DeleteNote(ctx context.Context, id int64) error
}

// maxNoteText keeps a note to a fact or two: every note of a scope goes
// into the prompt of every task about it.
const maxNoteText = 500

// noteScopes are the scopes of the notes a task reads, and the one it
// writes: a task about an app reads the cell's notes and the app's and
// writes the app's, so what one app's logs say ends up in no other app's
// tasks; a task about the whole cell reads and writes the cell's. The
// scope comes from the task, never from the agent.
func noteScopes(app string) (read []store.Scope, write store.Scope) {
	if app == "" {
		return []store.Scope{store.CellScope()}, store.CellScope()
	}
	return []store.Scope{store.CellScope(), store.AppScope(app)}, store.AppScope(app)
}

// notesFor are the live notes a task about app reads; none without a
// database.
func (s *Server) notesFor(ctx context.Context, app string) ([]store.Note, error) {
	if s.Notes == nil {
		return []store.Note{}, nil
	}
	read, _ := noteScopes(app)
	notes, err := s.Notes.Notes(ctx, read, false)
	if err != nil {
		return nil, errorf(http.StatusServiceUnavailable, "notes: %v", err)
	}
	return notes, nil
}

func (s *Server) notes() (Notes, error) {
	if s.Notes == nil {
		return nil, errorf(http.StatusServiceUnavailable, "the cell has no platform database")
	}
	return s.Notes, nil
}

type noteRequest struct {
	Text string `json:"text"`
	// App is the app a person's note is about, empty for the whole cell.
	// An agent's note is about its task's app, or the cell for a task
	// about the cell; it may name that app again, no other.
	App string `json:"app"`
}

func noteText(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\x00", "�"))
	if !utf8.ValidString(text) {
		return "", errorf(http.StatusBadRequest, "text is not UTF-8")
	}
	if n := utf8.RuneCountInString(text); n == 0 || n > maxNoteText {
		return "", errorf(http.StatusBadRequest, "text has %d characters; a note has 1 to %d: one fact, with its evidence", n, maxNoteText)
	}
	return text, nil
}

func noteID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errorf(http.StatusNotFound, "no note %q", r.PathValue("id"))
	}
	return id, nil
}

// noteError turns the store's refusals into API errors.
func noteError(err error) error {
	switch {
	case errors.Is(err, store.ErrNoNote):
		return errorf(http.StatusNotFound, "%v", err)
	case errors.Is(err, store.ErrFull):
		return errorf(http.StatusConflict, "%v: change or forget a note that no longer helps", err)
	case errors.Is(err, store.ErrNoteState):
		return errorf(http.StatusConflict, "%v", err)
	}
	return err
}

// agentMay is what an agent may change: live notes of agents in the scope
// its task writes. A person's note stays as the person wrote it.
func agentMay(task taskRef) func(store.Note) error {
	_, write := noteScopes(task.App)
	return func(n store.Note) error {
		if n.Scope != write {
			return errorf(http.StatusForbidden, "note %d is not about what task %s is about", n.ID, task.Name)
		}
		if n.WriterKind != store.ByAgent {
			return errorf(http.StatusForbidden, "note %d is a person's: an agent does not change it", n.ID)
		}
		return nil
	}
}

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	notes, err := ns.Notes(r.Context(), nil, true)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, notes)
	return nil
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	var req noteRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	text, err := noteText(req.Text)
	if err != nil {
		return err
	}
	n := store.Note{Text: text, WriterKind: store.ByPerson, Writer: c.Username}
	if agentOf(r.Context()) != nil {
		task := taskOf(r.Context())
		_, n.Scope = noteScopes(task.App)
		if req.App != "" && req.App != task.App {
			return errorf(http.StatusForbidden, "task %s is about %s: a note in it is too", task.Name, about(task.App))
		}
		n.WriterKind, n.Task = store.ByAgent, task.Name
	} else if req.App == "" {
		n.Scope = store.CellScope()
	} else if !appName.MatchString(req.App) {
		return errorf(http.StatusBadRequest, "app %q is no app name", req.App)
	} else {
		n.Scope = store.AppScope(req.App)
	}
	out, err := ns.AddNote(r.Context(), n)
	if err != nil {
		return noteError(err)
	}
	affects(r.Context(), "note/"+strconv.FormatInt(out.ID, 10))
	writeJSON(w, http.StatusCreated, out)
	return nil
}

// updateNote replaces a note's text: the old text is retired, and an admin
// can restore it.
func (s *Server) updateNote(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	id, err := noteID(r)
	if err != nil {
		return err
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	text, err := noteText(req.Text)
	if err != nil {
		return err
	}
	n := store.Note{Text: text, WriterKind: store.ByPerson, Writer: c.Username}
	var may func(store.Note) error
	if agentOf(r.Context()) != nil {
		task := taskOf(r.Context())
		n.WriterKind, n.Task, may = store.ByAgent, task.Name, agentMay(task)
	}
	out, err := ns.ReplaceNote(r.Context(), id, n, may)
	if err != nil {
		return noteError(err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// deleteNote retires a live note: later tasks no longer read it, and an
// admin can restore it. A retired note is 409: only purgeNote deletes.
func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	id, err := noteID(r)
	if err != nil {
		return err
	}
	var task string
	var may func(store.Note) error
	if agentOf(r.Context()) != nil {
		t := taskOf(r.Context())
		task, may = t.Name, agentMay(t)
	}
	if _, err := ns.RetireNote(r.Context(), id, c.Username, task, may); err != nil {
		return noteError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// purgeNote deletes a retired note for good. It is an operation of its own,
// so a forget sent twice never deletes; the store checks in the deletion
// that the note is retired, so a restore in between keeps it (409).
func (s *Server) purgeNote(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	id, err := noteID(r)
	if err != nil {
		return err
	}
	if err := ns.DeleteNote(r.Context(), id); err != nil {
		return noteError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// restoreNote undoes a change: the retired note is live again, and the
// note that replaced it, if any, is retired.
func (s *Server) restoreNote(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ns, err := s.notes()
	if err != nil {
		return err
	}
	id, err := noteID(r)
	if err != nil {
		return err
	}
	out, err := ns.RestoreNote(r.Context(), id, c.Username)
	if err != nil {
		return noteError(err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func about(app string) string {
	if app == "" {
		return "the whole cell"
	}
	return "app " + app
}
