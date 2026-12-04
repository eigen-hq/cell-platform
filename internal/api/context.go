package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eigen-hq/eigen-platform/internal/store"
)

// ContextIndex keeps what people share with the cell's people and the
// agents working for them (E-147), in the platform database.
type ContextIndex interface {
	ContextEntries(ctx context.Context, q store.ContextQuery) ([]store.ContextEntry, error)
	AddContextEntry(ctx context.Context, e store.ContextEntry) (store.ContextEntry, error)
	UpdateContextEntry(ctx context.Context, e store.ContextEntry) (store.ContextEntry, error)
	DeleteContextEntry(ctx context.Context, id int64, owner string) error
	PutAppEntries(ctx context.Context, app string, es []store.ContextEntry, gone []string) (int64, error)
	DropAppEntries(ctx context.Context, keep []string) (int64, error)
	AppEntryIDs(ctx context.Context, app string) ([]string, error)
}

// Bounds of an entry: a body stays under what one agent tool call hands
// its model (30,000 bytes); longer documents are linked by ref.
const (
	maxEntryTitle   = 200
	maxEntryBody    = 20000
	maxEntryRef     = 2048
	maxEntryReaders = 50
)

var entryReader = regexp.MustCompile(`^(\*|(group|user):[^\x00-\x1f\x7f]{1,150})$`)

// person is a reader that names one person's account: user:<account id>
// as the index keeps and answers it, user:<username> to add one. So a later
// account of the same name reads nothing of the earlier one's (E-161).
const person = "user:"

func isPerson(r string) bool { return strings.HasPrefix(r, person) }

// accounts maps the usernames of the cell's people to their account ids,
// asked only when some reader is a person. Machine accounts (agents) are no
// persons: an agent reads by its own rules, not by a person's grant.
func (s *Server) accounts(ctx context.Context, readers []string) (map[string]string, error) {
	if !slices.ContainsFunc(readers, isPerson) {
		return nil, nil
	}
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return nil, identityError(err)
	}
	ids := map[string]string{}
	for _, u := range users {
		if u.UID != "" && !u.Machine {
			ids[u.Username] = u.UID
		}
	}
	return ids, nil
}

// toAccounts keeps the persons among kept, the readers as the editor read
// them, and names the persons added by their account ids: an account that
// replaced one since does not inherit what the earlier one was given.
func toAccounts(readers, kept []string, ids map[string]string) ([]string, error) {
	out := make([]string, 0, len(readers))
	for _, r := range readers {
		if name, ok := strings.CutPrefix(r, person); ok && !slices.Contains(kept, r) {
			if ids[name] == "" {
				return nil, errorf(http.StatusBadRequest, "reader %q: there is no person %s", r, name)
			}
			r = person + ids[name]
		}
		out = append(out, r)
	}
	slices.Sort(out) // in place: an empty list stays one, not SQL NULL
	return slices.Compact(out), nil
}

// named gives the persons among the entries' readers their usernames; one
// whose account is gone reads nothing and is left out.
func named(es []store.ContextEntry, ids map[string]string) {
	names := map[string]string{}
	for name, id := range ids {
		names[person+id] = name
	}
	for i := range es {
		readers := []string{}
		for _, r := range es[i].Readers {
			if isPerson(r) {
				if names[r] == "" {
					continue
				}
				if es[i].Names == nil {
					es[i].Names = map[string]string{}
				}
				es[i].Names[r] = names[r]
			}
			readers = append(readers, r)
		}
		es[i].Readers = readers
	}
}

// name names the persons among the entries' readers.
func (s *Server) name(ctx context.Context, es []store.ContextEntry) error {
	var all []string
	for _, e := range es {
		all = append(all, e.Readers...)
	}
	ids, err := s.accounts(ctx, all)
	if err != nil {
		return err
	}
	named(es, ids)
	return nil
}

type contextRequest struct {
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	Ref     string   `json:"ref"`
	App     string   `json:"app"`
	Readers []string `json:"readers"`
	// ReviewBy is the day to look at the entry again, as 2006-01-02.
	ReviewBy string `json:"reviewBy"`
}

// contextChange is a change: what an entry says now and the version it
// starts from (when the entry was last changed, as read). A new entry names
// none: strict decoding refuses updatedAt in a contextRequest.
type contextChange struct {
	contextRequest
	UpdatedAt string `json:"updatedAt"`
}

// rfc3339 is the form of a time RFC 3339 allows; time.Parse also takes a
// comma before the fraction and offsets up to 24:60.
var rfc3339 = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func (s *Server) contextIndex() (ContextIndex, error) {
	if s.ContextIndex == nil {
		return nil, errorf(http.StatusServiceUnavailable, "the cell has no platform database")
	}
	return s.ContextIndex, nil
}

// reader is whom a call reads the index as. A person reads what they own
// and what is shared with everyone, their groups and the groups above them
// (a team's department). An agent reads, about what its task is about by
// the rule of the notes (noteScopes), what is shared with everyone or the
// admins, and what the person who opened its task reads (E-227): that lands
// in the task's transcript, which every admin reads. And an agent has more
// rights than most people, so it reads only what an admin or that person
// wrote: any other person's text would steer it past that person's rights.
// As is the username an app is asked about for what it checks itself
// (E-241): the person, or the one an agent's task works for, while the
// task's role cap takes none of their groups; else none.
// ponytail: asks the identity on every call; cache like rights if
// searches get frequent.
func (s *Server) reader(ctx context.Context, c *Caller) (q store.ContextQuery, as string, err error) {
	if c.Role == RoleAgent {
		users, err := s.Identity.ListUsers(ctx)
		if err != nil {
			return store.ContextQuery{}, "", identityError(err)
		}
		task := taskOf(ctx)
		q := store.ContextQuery{Principals: []string{store.ReadersAll}, Apps: []string{}, Owners: []string{}}
		read, _ := noteScopes(task.App)
		for _, sc := range read {
			q.Apps = append(q.Apps, sc.Name)
		}
		// A task no person opened reads what the admins read; a person's
		// task reads only what that person reads, so what is shared with
		// the admins reaches only an admin's (E-234).
		if task.Requester.Kind != "Human" {
			q.Principals = append(q.Principals, store.Group(GroupAdmins))
		}
		for _, u := range users {
			if u.UID == "" {
				continue
			}
			// The account that opened the task, while it is active; a
			// task it delegated works for it too.
			if task.Requester.Kind == "Human" && task.Requester.ID != "" && u.UID == task.Requester.ID && u.Active {
				groups := capped(u.Groups, task.For)
				p, err := s.principals(ctx, u.UID, groups)
				if err != nil {
					return store.ContextQuery{}, "", err
				}
				q.User, q.Principals, q.Owners = u.UID, append(q.Principals, p...), append(q.Owners, u.UID)
				// The app answers for the whole person, past the cap.
				if len(groups) == len(u.Groups) {
					as = u.Username
				}
			} else if slices.Contains(u.Groups, GroupAdmins) {
				q.Owners = append(q.Owners, u.UID)
			}
		}
		return q, as, nil
	}
	if c.ID == "" {
		return store.ContextQuery{}, "", errorf(http.StatusForbidden, "%s has no account id", c.Username)
	}
	p, err := s.principals(ctx, c.ID, c.Groups)
	return store.ContextQuery{User: c.ID, Principals: p}, c.Username, err
}

// principals are whom an account reads as: everyone, itself, its groups
// and the groups above them.
func (s *Server) principals(ctx context.Context, id string, groups []string) ([]string, error) {
	all, err := s.Identity.ListGroups(ctx)
	if err != nil {
		return nil, identityError(err)
	}
	out := []string{store.ReadersAll, person + id}
	parent := map[string]string{}
	for _, g := range all {
		parent[g.Name] = g.Parent
	}
	seen := map[string]bool{}
	for _, g := range groups {
		for ; g != "" && !seen[g]; g = parent[g] {
			seen[g] = true
			out = append(out, store.Group(g))
		}
	}
	return out, nil
}

// mine is whether c changes e: its owner, unless an app wrote it.
func mine(e store.ContextEntry, c *Caller) bool { return e.OwnerID == c.ID && e.ExternalID == "" }

func entryID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errorf(http.StatusNotFound, "no entry %q", r.PathValue("id"))
	}
	return id, nil
}

func entryError(err error) error {
	if errors.Is(err, store.ErrNoEntry) {
		return errorf(http.StatusNotFound, "%v: only its owner changes an entry", err)
	}
	if errors.Is(err, store.ErrStaleEntry) {
		return errorf(http.StatusConflict, "%v: read it again and change what it says now", err)
	}
	return err
}

func (s *Server) searchContext(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	in := r.URL.Query()
	text, app := in.Get("q"), in.Get("app")
	if utf8.RuneCountInString(text) > 500 || !utf8.ValidString(text) {
		return errorf(http.StatusBadRequest, "q: at most 500 characters of UTF-8")
	}
	if app != "" && !appName.MatchString(app) {
		return errorf(http.StatusBadRequest, "app %q is no app name", app)
	}
	limit := 10
	if v := in.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 20 {
			return errorf(http.StatusBadRequest, "limit: 1 to 20")
		}
	}
	q, as, err := s.reader(r.Context(), c)
	if err != nil {
		return err
	}
	// More than asked for: an app's check may leave some out.
	q.Text, q.App, q.Limit = strings.TrimSpace(text), app, 3*limit
	es, err := ix.ContextEntries(r.Context(), q)
	if err != nil {
		return err
	}
	if es = s.checked(r.Context(), es, as); len(es) > limit {
		es = es[:limit]
	}
	for i := range es {
		es[i].Body, es[i].Mine = "", mine(es[i], c)
	}
	if err := s.name(r.Context(), es); err != nil {
		return err
	}
	if err := s.readPrivate(r.Context(), c, es); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, es)
	return nil
}

func (s *Server) getContextEntry(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	id, err := entryID(r)
	if err != nil {
		return err
	}
	q, as, err := s.reader(r.Context(), c)
	if err != nil {
		return err
	}
	q.ID, q.Limit = id, 1
	es, err := ix.ContextEntries(r.Context(), q)
	if err != nil {
		return err
	}
	if es = s.checked(r.Context(), es, as); len(es) == 0 {
		return errorf(http.StatusNotFound, "no entry %d that %s may read", id, c.Username)
	}
	es[0].Mine = mine(es[0], c)
	if err := s.name(r.Context(), es); err != nil {
		return err
	}
	if err := s.readPrivate(r.Context(), c, es); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, es[0])
	return nil
}

// entry checks a request and makes it the caller's entry.
func entry(req contextRequest, c *Caller) (store.ContextEntry, error) {
	e := store.ContextEntry{
		Title: strings.TrimSpace(req.Title), Body: strings.TrimSpace(strings.ReplaceAll(req.Body, "\x00", "�")),
		Ref: strings.TrimSpace(req.Ref), App: req.App, Owner: c.Username, OwnerID: c.ID, Readers: slices.Compact(slices.Sorted(slices.Values(req.Readers))),
		ReviewBy: req.ReviewBy,
	}
	if e.Readers == nil {
		e.Readers = []string{}
	}
	if c.ID == "" {
		return e, errorf(http.StatusForbidden, "%s has no account id", c.Username)
	}
	if n := utf8.RuneCountInString(e.Title); n == 0 || n > maxEntryTitle || strings.ContainsFunc(e.Title, func(ch rune) bool { return ch < 0x20 }) {
		return e, errorf(http.StatusBadRequest, "title: 1 to %d characters on one line", maxEntryTitle)
	}
	if len(e.Body) > maxEntryBody || !utf8.ValidString(e.Body) {
		return e, errorf(http.StatusBadRequest, "body: at most %d bytes of UTF-8; link a longer document by ref", maxEntryBody)
	}
	if e.Ref != "" {
		u, err := url.Parse(e.Ref)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(e.Ref) > maxEntryRef {
			return e, errorf(http.StatusBadRequest, "ref: an http or https URL of at most %d bytes", maxEntryRef)
		}
	}
	if e.Body == "" && e.Ref == "" {
		return e, errorf(http.StatusBadRequest, "an entry needs a body, a ref or both")
	}
	if e.App != "" && !appName.MatchString(e.App) {
		return e, errorf(http.StatusBadRequest, "app %q is no app name", e.App)
	}
	if _, err := time.Parse(time.DateOnly, e.ReviewBy); e.ReviewBy != "" && err != nil {
		return e, errorf(http.StatusBadRequest, "reviewBy: a day as 2006-01-02")
	}
	if len(e.Readers) > maxEntryReaders {
		return e, errorf(http.StatusBadRequest, "readers: at most %d; share with a group instead", maxEntryReaders)
	}
	for _, rd := range e.Readers {
		if !entryReader.MatchString(rd) {
			return e, errorf(http.StatusBadRequest, "reader %q is none of *, group:<name> and user:<username>", rd)
		}
	}
	return e, nil
}

func (s *Server) createContextEntry(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	var req contextRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	e, err := entry(req, c)
	if err != nil {
		return err
	}
	ids, err := s.accounts(r.Context(), e.Readers)
	if err != nil {
		return err
	}
	if e.Readers, err = toAccounts(e.Readers, nil, ids); err != nil {
		return err
	}
	out, err := ix.AddContextEntry(r.Context(), e)
	if err != nil {
		return err
	}
	affects(r.Context(), "context/"+strconv.FormatInt(out.ID, 10))
	out.Mine = true
	writeEntry(w, http.StatusCreated, out, ids)
	return nil
}

func (s *Server) updateContextEntry(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	id, err := entryID(r)
	if err != nil {
		return err
	}
	var req contextChange
	if err := readJSON(r, &req); err != nil {
		return err
	}
	e, err := entry(req.contextRequest, c)
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, req.UpdatedAt)
	m := rfc3339.FindStringSubmatch(req.UpdatedAt)
	if err != nil || at.IsZero() || m == nil {
		return errorf(http.StatusBadRequest, "updatedAt: when the entry was last changed, as read (RFC 3339)")
	}
	// time.Parse drops what is finer than nanoseconds; such a version is
	// none the API gave, and the zero time matches no entry.
	if len(m[1]) > 10 && strings.Trim(m[1][10:], "0") != "" {
		at = time.Time{}
	}
	e.ID, e.UpdatedAt = id, at
	ids, err := s.accounts(r.Context(), e.Readers)
	if err != nil {
		return err
	}
	// The persons it was shared with, by the accounts the owner read.
	was, err := ix.ContextEntries(r.Context(), store.ContextQuery{User: c.ID, ID: id, Limit: 1})
	if err != nil {
		return err
	}
	// A stale or foreign change fails as such before its readers are read:
	// a person removed since would read as an unknown username.
	if len(was) == 0 {
		return entryError(fmt.Errorf("%w: %d of %s", store.ErrNoEntry, id, c.ID))
	}
	if !was[0].UpdatedAt.Equal(at) {
		return entryError(fmt.Errorf("%w: %d", store.ErrStaleEntry, id))
	}
	if e.Readers, err = toAccounts(e.Readers, was[0].Readers, ids); err != nil {
		return err
	}
	out, err := ix.UpdateContextEntry(r.Context(), e)
	if err != nil {
		return entryError(err)
	}
	out.Mine = true
	writeEntry(w, http.StatusOK, out, ids)
	return nil
}

// writeEntry answers with a written entry, its persons named by the
// accounts asked before the write: the entry is saved either way.
func writeEntry(w http.ResponseWriter, status int, e store.ContextEntry, ids map[string]string) {
	es := []store.ContextEntry{e}
	named(es, ids)
	writeJSON(w, status, es[0])
}

func (s *Server) deleteContextEntry(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	id, err := entryID(r)
	if err != nil {
		return err
	}
	if err := ix.DeleteContextEntry(r.Context(), id, c.ID); err != nil {
		return entryError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
