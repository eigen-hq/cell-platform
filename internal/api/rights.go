package api

import (
	"context"
	"net/http"
	"sync"
	"time"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// rightsTTL is how long an answer of the identity about a person's access
// to an app counts.
const rightsTTL = 30 * time.Second

// rights caches what the identity said about who may use which app.
// ponytail: one map without eviction, bounded by people times apps
type rights struct {
	mu sync.Mutex
	m  map[[2]string]rightsEntry
}

type rightsEntry struct {
	ok    bool
	until time.Time
}

// mayUse tells whether a person may use an app (E-144): the check of the
// app's login, so an agent working for them reaches what they reach. An
// app without a login has nothing to check; it is open only if it names no
// access groups.
func (s *Server) mayUse(ctx context.Context, username string, app *cellv1.App) (bool, error) {
	if app.Spec.Access.Auth.Mode == "none" {
		if len(app.Spec.Access.Groups) > 0 {
			return false, errorf(http.StatusForbidden, "app %s has no login, so its access groups cannot be checked", app.Name)
		}
		return true, nil
	}
	key, now := [2]string{username, app.Name}, s.now()
	s.rights.mu.Lock()
	e, ok := s.rights.m[key]
	s.rights.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.ok, nil
	}
	pass, err := s.Identity.CheckAccess(ctx, app.Name, username)
	if err != nil {
		return false, err
	}
	s.rights.mu.Lock()
	if s.rights.m == nil {
		s.rights.m = map[[2]string]rightsEntry{}
	}
	s.rights.m[key] = rightsEntry{ok: pass, until: now.Add(rightsTTL)}
	s.rights.mu.Unlock()
	return pass, nil
}
