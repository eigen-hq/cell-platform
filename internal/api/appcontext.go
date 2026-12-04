package api

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An own app writes what it holds to the context index (E-239), with the
// key in its Secret cell.AppContextSecret: documents, tickets and people,
// by its own ids. Its word decides who wrote an entry and who reads it.
type appDocument struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	// Author is the username of the person who wrote it; empty or unknown,
	// or an app that does not sign in with the cell's accounts, makes it the
	// app's own.
	Author string `json:"author"`
	// Readers are *, group:<name> and user:<username>, as in the app;
	// none, or only unknown ones, keep it to its author.
	Readers []string `json:"readers"`
	// Refs are the ids of the app's other documents it names.
	Refs []string `json:"refs"`
}

type appDocuments struct {
	Documents []appDocument `json:"documents"`
	// Deleted are the ids of the documents deleted in the app.
	Deleted []string `json:"deleted"`
}

const (
	maxAppDocuments = 100
	maxAppDeleted   = 1000
	maxAppRefs      = 50
	maxAppID        = 200
)

var appKinds = []string{"document", "ticket", "person"}

func appID(id string) bool {
	return id != "" && len(id) <= maxAppID && !strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// appOwner is the owner of what an app writes without a known author.
func appOwner(app string) string { return "app:" + app }

// putAppDocuments takes what an app writes; the key, not a caller, says
// which app it is.
func (s *Server) putAppDocuments(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ix, err := s.contextIndex()
	if err != nil {
		return err
	}
	name := r.PathValue("name")
	app, err := s.writingApp(r.Context(), name, r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	var req appDocuments
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if len(req.Documents) > maxAppDocuments || len(req.Deleted) > maxAppDeleted {
		return errorf(http.StatusBadRequest, "at most %d documents and %d deleted ids per call", maxAppDocuments, maxAppDeleted)
	}
	for _, id := range req.Deleted {
		if !appID(id) {
			return errorf(http.StatusBadRequest, "deleted id %q: 1 to %d bytes on one line", id, maxAppID)
		}
	}
	es, err := s.appEntries(r.Context(), app, req.Documents)
	if err != nil {
		return err
	}
	n, err := ix.PutAppEntries(r.Context(), name, es, req.Deleted)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]int64{"written": int64(len(es)), "deleted": n})
	return nil
}

// writingApp is app name, if it may write to the index and auth is its key.
func (s *Server) writingApp(ctx context.Context, name, auth string) (*cellv1.App, error) {
	denied := errorf(http.StatusUnauthorized, "not the key of an app %q with needs.context", name)
	key, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || key == "" || !appName.MatchString(name) {
		return nil, denied
	}
	// What is not there is denied; a cluster that does not answer is an
	// error of the API, logged, not a wrong key.
	var app cellv1.App
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &app); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, denied
		}
		return nil, err
	}
	if !app.Spec.Needs.Context || app.DeletionTimestamp != nil {
		return nil, denied
	}
	var sec corev1.Secret
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: "app-" + name, Name: cell.AppContextSecret}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, denied
		}
		return nil, err
	}
	if want := sec.Data[cell.AppContextKey]; len(want) == 0 || subtle.ConstantTimeCompare(want, []byte(key)) != 1 {
		return nil, denied
	}
	return &app, nil
}

// appEntries checks the documents as entries and turns the app's names
// into the index's: an author into an account id, readers into accounts and
// groups of the cell. Everyone in an app with access groups is those groups.
func (s *Server) appEntries(ctx context.Context, app *cellv1.App, docs []appDocument) ([]store.ContextEntry, error) {
	if len(docs) == 0 {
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
	all, err := s.Identity.ListGroups(ctx)
	if err != nil {
		return nil, identityError(err)
	}
	groups := map[string]bool{}
	for _, g := range all {
		groups[g.Name] = true
	}
	// Only an app that signs people in with the cell's accounts names them as
	// the cell does; another app's names are its own, and one of them may be
	// an admin's: its entries are its own and read by everyone or nobody.
	cellNames := app.Spec.Access.Auth.Mode == "oidc" || app.Spec.Access.Auth.Mode == "proxy"
	es := make([]store.ContextEntry, 0, len(docs))
	for i, d := range docs {
		bad := func(format string, args ...any) error {
			return errorf(http.StatusBadRequest, "documents[%d]: %s", i, fmt.Sprintf(format, args...))
		}
		if !appID(d.ID) {
			return nil, bad("id: 1 to %d bytes on one line", maxAppID)
		}
		if !slices.Contains(appKinds, d.Kind) {
			return nil, bad("kind: one of %s", strings.Join(appKinds, ", "))
		}
		if len(d.Refs) > maxAppRefs || slices.ContainsFunc(d.Refs, func(id string) bool { return !appID(id) }) {
			return nil, bad("refs: at most %d ids of 1 to %d bytes", maxAppRefs, maxAppID)
		}
		owner, ownerID := appOwner(app.Name), appOwner(app.Name)
		if cellNames && ids[d.Author] != "" {
			owner, ownerID = d.Author, ids[d.Author]
		}
		e, err := entry(contextRequest{Title: d.Title, Body: d.Body, Ref: d.URL, App: app.Name, Readers: d.Readers}, &Caller{Username: owner, ID: ownerID})
		if err != nil {
			return nil, bad("%v", err)
		}
		readers := []string{}
		for _, rd := range e.Readers {
			switch name, isUser := strings.CutPrefix(rd, person); {
			case rd == store.ReadersAll && len(app.Spec.Access.Groups) > 0:
				for _, g := range app.Spec.Access.Groups {
					readers = append(readers, store.Group(g))
				}
			case rd == store.ReadersAll:
				readers = append(readers, rd)
			case isUser && cellNames && ids[name] != "":
				readers = append(readers, person+ids[name])
			case strings.HasPrefix(rd, "group:") && cellNames && groups[strings.TrimPrefix(rd, "group:")]:
				readers = append(readers, rd)
			}
		}
		slices.Sort(readers)
		e.Readers, e.ExternalID, e.Kind, e.Refs = slices.Compact(readers), d.ID, d.Kind, slices.Compact(slices.Sorted(slices.Values(d.Refs)))
		if e.Refs == nil {
			e.Refs = []string{}
		}
		es = append(es, e)
	}
	return es, nil
}

// SweepAppEntries deletes, every interval, what apps wrote that no longer
// may: removed, or without needs.context.
func (s *Server) SweepAppEntries(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.sweepAppEntries(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("context index: sweeping what apps wrote", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) sweepAppEntries(ctx context.Context) error {
	if s.ContextIndex == nil {
		return nil
	}
	var apps cellv1.AppList
	if err := s.Kube.List(ctx, &apps); err != nil {
		return err
	}
	keep := []string{}
	for _, a := range apps.Items {
		if a.Spec.Needs.Context && a.DeletionTimestamp == nil {
			keep = append(keep, a.Name)
		}
	}
	_, err := s.ContextIndex.DropAppEntries(ctx, keep)
	return err
}
