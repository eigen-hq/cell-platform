package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Users and groups live in the identity; the API passes them through. An
// identity change is not an app change and has no ChangeRequest; the
// identity keeps its own event log.

func identityError(err error) error {
	var ke *keycloak.Error
	if errors.As(err, &ke) && ke.Status < 500 {
		return errorf(ke.Status, "identity: %s", ke.Body)
	}
	if errors.Is(err, keycloak.ErrNotFound) {
		return errorf(http.StatusNotFound, "%v", err)
	}
	if errors.Is(err, keycloak.ErrSuperuser) {
		return errorf(http.StatusForbidden, "%v", err)
	}
	if errors.Is(err, keycloak.ErrInvalidName) || errors.Is(err, keycloak.ErrNotPerson) || errors.Is(err, keycloak.ErrPerson) || errors.Is(err, keycloak.ErrWeakPassword) {
		return errorf(http.StatusBadRequest, "%v", err)
	}
	if errors.Is(err, keycloak.ErrReserved) || errors.Is(err, keycloak.ErrExists) || errors.Is(err, keycloak.ErrLocked) || errors.Is(err, keycloak.ErrStructure) {
		return errorf(http.StatusConflict, "%v", err)
	}
	return err
}

type userView struct {
	Username  string     `json:"username"`
	Name      string     `json:"name"`
	Email     string     `json:"email,omitempty"`
	Groups    []string   `json:"groups"`
	Active    bool       `json:"active"`
	LastLogin *time.Time `json:"lastLogin,omitempty"`
	// Machine: an account for a script or an agent; it signs in with an
	// app password and no second factor.
	Machine bool `json:"machine,omitempty"`
	// MailRevoking: a lock whose mail passwords wait for a mail server
	// that is gone (E-215).
	MailRevoking bool `json:"mailRevoking,omitempty"`
	// DeleteAt: a removed person, locked until the platform deletes them
	// then; an unlock restores them (E-271).
	DeleteAt *time.Time `json:"deleteAt,omitempty"`
	// MailboxGoes: the mailbox goes with the removed person (E-272).
	MailboxGoes bool `json:"mailboxGoes,omitempty"`
}

// removeAfter is how long a removed person stays restorable (E-271).
const removeAfter = 20 * 24 * time.Hour

func viewUser(u keycloak.User) userView {
	groups := u.Groups
	if groups == nil {
		groups = []string{}
	}
	sort.Strings(groups)
	v := userView{Username: u.Username, Name: u.Name, Email: u.Email, Groups: groups, Active: u.Active, LastLogin: u.LastLogin, Machine: u.Machine}
	if u.Removed != nil {
		at := u.Removed.Add(removeAfter)
		v.DeleteAt, v.MailboxGoes = &at, u.DropMailbox
	}
	return v
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	out := []userView{}
	for _, u := range users {
		out = append(out, viewUser(u))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	writeJSON(w, http.StatusOK, out)
	return nil
}

// userName is the username pattern the API declares.
var userName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)

type userRequest struct {
	Username string   `json:"username"`
	Name     string   `json:"name"`
	Email    string   `json:"email"`
	Password string   `json:"password"`
	Groups   []string `json:"groups"`
	Machine  bool     `json:"machine"`
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req userRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Username == "" || req.Name == "" {
		return errorf(http.StatusBadRequest, "username and name are required")
	}
	if req.Machine && req.Password != "" {
		return errorf(http.StatusBadRequest, "a machine account signs in with an app password, not a password of its own")
	}
	// Checked before the owner check: the identity provider trims and
	// folds what it stores, so " ada " would become ada there.
	if !userName.MatchString(req.Username) {
		return errorf(http.StatusBadRequest, "username %q: 2 to 63 lowercase letters, digits, dots, dashes and underscores, starting with a letter or digit", req.Username)
	}
	// A removed person keeps their name until they are deleted (E-271).
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	if i := slices.IndexFunc(users, func(u keycloak.User) bool { return strings.EqualFold(u.Username, req.Username) }); i >= 0 && users[i].Removed != nil {
		return errorf(http.StatusConflict, "%s was removed and is deleted on %s: restore them, or delete them now to use the name again", req.Username, users[i].Removed.Add(removeAfter).Format("January 2"))
	}
	// A personal app belongs to a username (E-189): a new person under a
	// former one's name would own their apps.
	var apps cellv1.AppList
	if err := s.Kube.List(r.Context(), &apps); err != nil {
		return err
	}
	for _, a := range apps.Items {
		if a.Spec.Owner == req.Username {
			return errorf(http.StatusConflict, "username %s still owns the personal app %s: remove it or pick another username", req.Username, a.Name)
		}
	}
	// Only a deploy installs a personal app, so one still under way would
	// give its app to the new person.
	var deploys cellv1.DeployList
	if err := s.Kube.List(r.Context(), &deploys); err != nil {
		return err
	}
	for _, d := range deploys.Items {
		switch d.Status.Stage {
		case cellv1.DeployReady, cellv1.DeployFailed, cellv1.DeployCancelled:
			continue
		}
		if d.Spec.Start != nil && d.Spec.Start.Owner == req.Username {
			return errorf(http.StatusConflict, "username %s still has the personal deploy %s under way: cancel it or pick another username", req.Username, d.Name)
		}
	}
	affects(r.Context(), "user/"+req.Username)
	for _, g := range req.Groups {
		affects(r.Context(), "group/"+g)
	}
	u, err := s.Identity.CreateUser(r.Context(), keycloak.User{Username: req.Username, Name: req.Name, Email: req.Email, Groups: req.Groups, Machine: req.Machine}, req.Password)
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusCreated, viewUser(u))
	return nil
}

// removeUser locks a person and marks them removed; the platform deletes
// them 20 days later, and an unlock restores them until then (E-271). With
// now=true it deletes them at once. The mail passwords go first either way,
// and the name is held before anything changes (E-215).
func (s *Server) removeUser(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.PathValue("name")
	if err := notYourself(name, c, "remove"); err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if err := s.mayChange(r, name); err != nil {
		return err
	}
	// The mailbox goes with the account (E-272), so a later person of the
	// name starts with an empty one; at once only on a cell with its own
	// mail server.
	dropMailbox := r.URL.Query().Get("mailbox") == "true"
	if dropMailbox {
		if _, _, err := s.mailServer(r.Context()); err != nil {
			return err
		}
	}
	if r.URL.Query().Get("now") == "true" {
		actionDetail(r.Context(), "deleted at once")
		if !dropMailbox {
			// A removal that took the mailbox along keeps its word.
			users, err := s.Identity.ListUsers(r.Context())
			if err != nil {
				return identityError(err)
			}
			i := slices.IndexFunc(users, func(u keycloak.User) bool { return u.Username == name })
			dropMailbox = i >= 0 && users[i].DropMailbox
		}
		if dropMailbox {
			if err := s.dropMailbox(r.Context(), name); err != nil {
				return err
			}
			actionDetail(r.Context(), "deleted at once, with the mailbox")
		}
		waits, err := s.deleteUser(r.Context(), name)
		if err != nil {
			return err
		}
		if waits {
			writeJSON(w, http.StatusOK, map[string]bool{"mailRevoking": true})
			return nil
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	ctx, cancel := detached(r.Context())
	defer cancel()
	if err := s.holdMail(ctx, name); err != nil {
		return err
	}
	u, err := s.Identity.RemoveLater(ctx, name, s.now(), dropMailbox)
	if err != nil {
		return identityError(err)
	}
	waits, err := s.revokeMail(ctx, name, name+" is removed")
	if err != nil {
		return err
	}
	v := viewUser(u)
	v.MailRevoking = waits
	if v.DeleteAt != nil {
		with := ""
		if u.DropMailbox {
			with = ", with the mailbox"
		}
		actionDetail(r.Context(), "locked, deleted on "+v.DeleteAt.Format("January 2")+with)
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// dropMailbox removes a person's mailbox and its mail; one that is gone
// counts as removed.
func (s *Server) dropMailbox(ctx context.Context, name string) error {
	if s.Mailboxes == nil {
		return nil
	}
	// A cell whose own mail server is gone (E-122) has none to remove it
	// from: its mail stays in the kept volume.
	if o, err := s.ownMail(ctx); err != nil || o == nil {
		return err
	}
	if err := s.Mailboxes.Remove(ctx, name); err != nil && !errors.Is(err, stalwart.ErrNotFound) {
		return mailboxError(err)
	}
	return nil
}

// deleteUser deletes a person at once, under mailMu: their mail passwords
// first, so a running mail server that does not answer leaves them as they
// are (502); a removed person is no retry target.
func (s *Server) deleteUser(ctx context.Context, name string) (bool, error) {
	hctx, cancel := detached(ctx)
	defer cancel()
	if err := s.holdMail(hctx, name); err != nil {
		return false, err
	}
	waits, err := s.revokeMail(ctx, name, "nothing is removed")
	if err != nil {
		return false, err
	}
	err = s.Identity.RemoveUser(ctx, name)
	if errors.Is(err, keycloak.ErrServiceAccount) {
		return false, errorf(http.StatusBadRequest, "%v", err)
	}
	if err != nil {
		return false, identityError(err)
	}
	return waits, nil
}

// DeleteRemoved deletes, each pass, the people removed 20 days ago or more
// who are still locked, each with a record in the audit log (E-271).
func (s *Server) DeleteRemoved(ctx context.Context, every time.Duration) {
	for {
		if err := s.deleteRemoved(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("removed people not deleted", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (s *Server) deleteRemoved(ctx context.Context) error {
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, u := range users {
		if s.due(u) {
			errs = append(errs, s.deleteRemovedOne(ctx, u.Username))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) due(u keycloak.User) bool {
	return !u.Active && u.Removed != nil && s.now().Sub(*u.Removed) >= removeAfter
}

func (s *Server) deleteRemovedOne(ctx context.Context, name string) error {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	// Read again under the lock, which an unlock takes too: a person
	// restored meanwhile stays.
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(users, func(u keycloak.User) bool { return u.Username == name })
	if i < 0 || !s.due(users[i]) {
		return nil
	}
	// The record starts before the deletion: one that cannot be written
	// stops it, so no person goes without a trace.
	var id int64
	if s.Actions != nil {
		id, err = s.Actions.StartAction(ctx, store.Action{ActorKind: store.ByOperator, Actor: operator, Action: "deleteUser",
			Targets: []string{"user/" + name}, StartedAt: s.now().UTC()})
		if err != nil {
			return fmt.Errorf("%s not deleted: its record in the audit log: %w", name, err)
		}
	}
	// The mailbox first: one that cannot go keeps the person for the next
	// pass (E-272). The removal revoked the mail passwords, or the drain
	// still revokes them; a locked person gets no new one.
	with := ""
	if users[i].DropMailbox {
		err, with = s.dropMailbox(ctx, name), " with the mailbox"
	}
	if err == nil {
		err = identityError(s.Identity.RemoveUser(ctx, name))
	}
	if s.Actions != nil {
		outcome, detail := store.Succeeded, "removed on "+users[i].Removed.Format("January 2")+", deleted after 20 days"+with
		if err != nil {
			outcome, detail = store.Failed, err.Error()
		}
		if eerr := s.Actions.EndAction(ctx, id, s.now().UTC(), outcome, detail, nil); eerr != nil {
			err = errors.Join(err, eerr)
		}
	}
	return err
}

// updateUser changes a person's name or mail address; a field left out
// stays, an empty address takes it away.
func (s *Server) updateUser(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Name  *string `json:"name"`
		Email *string `json:"email"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Name == nil && req.Email == nil {
		return errorf(http.StatusBadRequest, "change the name or the mail address")
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	u, err := s.Identity.UpdateUser(r.Context(), r.PathValue("name"), req.Name, req.Email)
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, viewUser(u))
	return nil
}

// Account help. An admin cannot lock themself out or take away their own
// second factor; another admin can.
func notYourself(name string, c *Caller, what string) error {
	if name == c.Username {
		return errorf(http.StatusBadRequest, "you cannot %s yourself; another admin can", what)
	}
	return nil
}

// mayChange runs under mailMu, before a lock, second-factor reset or
// removal holds the mail passwords (E-215). A request that ended while it
// waited, or a person the identity refuses (missing, a machine account, a
// superuser), changes nothing and holds nothing.
func (s *Server) mayChange(r *http.Request, name string) error {
	if err := r.Context().Err(); err != nil {
		return fmt.Errorf("nothing is changed for %s: the request ended while it waited: %w", name, err)
	}
	if err := s.Identity.CheckPerson(r.Context(), name); err != nil {
		return identityError(err)
	}
	return nil
}

func (s *Server) lockUser(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.PathValue("name")
	if err := notYourself(name, c, "lock"); err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if err := s.mayChange(r, name); err != nil {
		return err
	}
	// Neither a client that goes away nor an API that ends after the lock
	// may leave the mail passwords valid (E-215).
	ctx, cancel := detached(r.Context())
	defer cancel()
	if err := s.holdMail(ctx, name); err != nil {
		return err
	}
	u, err := s.Identity.LockUser(ctx, name)
	if err != nil {
		return identityError(err)
	}
	waits, err := s.revokeMail(ctx, name, name+" is locked")
	if err != nil {
		return err
	}
	v := viewUser(u)
	v.MailRevoking = waits
	writeJSON(w, http.StatusOK, v)
	return nil
}

// unlockUser also restores a removed person (E-271); it takes the mail
// lock, so the deletion of a person due waits for it or sees them restored.
func (s *Server) unlockUser(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.PathValue("name")
	// A removed admin's token works a little longer: not to undo that.
	if err := notYourself(name, c, "unlock"); err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	u, err := s.Identity.UnlockUser(r.Context(), name)
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, viewUser(u))
	return nil
}

func (s *Server) endSessions(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.PathValue("name")
	if err := notYourself(name, c, "sign out"); err != nil {
		return err
	}
	n, err := s.Identity.EndSessions(r.Context(), name)
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, map[string]int{"ended": n})
	return nil
}

func (s *Server) resetSecondFactor(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.PathValue("name")
	if err := notYourself(name, c, "reset the second factor of"); err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if err := s.mayChange(r, name); err != nil {
		return err
	}
	ctx, cancel := detached(r.Context())
	defer cancel()
	if err := s.holdMail(ctx, name); err != nil {
		return err
	}
	n, err := s.Identity.ResetSecondFactor(ctx, name)
	if err != nil {
		return identityError(err)
	}
	waits, err := s.revokeMail(ctx, name, "the second factor is reset")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, struct {
		Removed      int  `json:"removed"`
		MailRevoking bool `json:"mailRevoking,omitempty"`
	}{n, waits})
	return nil
}

// dormantAfter is how long an account goes unused before the security
// overview names it.
const dormantAfter = 90 * 24 * time.Hour

type securityView struct {
	DormantAfterDays int      `json:"dormantAfterDays"`
	Admins           []string `json:"admins"`
	NoSecondFactor   []string `json:"noSecondFactor"`
	Dormant          []string `json:"dormant"`
}

// security names who can change everything, which people sign in with a
// password alone, and which accounts nobody uses. Locked accounts sign in
// nowhere and are left out.
func (s *Server) security(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	factors, err := s.Identity.SecondFactors(r.Context())
	if err != nil {
		return identityError(err)
	}
	out := securityView{DormantAfterDays: int(dormantAfter.Hours() / 24), Admins: []string{}, NoSecondFactor: []string{}, Dormant: []string{}}
	for _, u := range users {
		if !u.Active {
			continue
		}
		if u.Superuser || slices.Contains(u.Groups, GroupAdmins) {
			out.Admins = append(out.Admins, u.Username)
		}
		n, person := factors[u.Username]
		if !person {
			continue
		}
		if n == 0 {
			out.NoSecondFactor = append(out.NoSecondFactor, u.Username)
		}
		last := u.Joined
		if u.LastLogin != nil && u.LastLogin.After(last) {
			last = *u.LastLogin
		}
		if s.now().Sub(last) > dormantAfter {
			out.Dormant = append(out.Dormant, u.Username)
		}
	}
	for _, l := range [][]string{out.Admins, out.NoSecondFactor, out.Dormant} {
		sort.Strings(l)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getLoginPolicy(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	p, err := s.Identity.LoginPolicy(r.Context())
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

// setLoginPolicy takes both settings; a field left out would read as off.
func (s *Server) setLoginPolicy(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		SecondFactorRequired *bool `json:"secondFactorRequired"`
		PasswordMinLength    *int  `json:"passwordMinLength"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.SecondFactorRequired == nil || req.PasswordMinLength == nil {
		return errorf(http.StatusBadRequest, "secondFactorRequired and passwordMinLength are required")
	}
	if n := *req.PasswordMinLength; n < 8 || n > 128 {
		return errorf(http.StatusBadRequest, "passwordMinLength: 8 to 128")
	}
	p, err := s.Identity.SetLoginPolicy(r.Context(), keycloak.LoginPolicy{SecondFactorRequired: *req.SecondFactorRequired, PasswordMinLength: *req.PasswordMinLength})
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

// createUserToken gives a script's machine account a new app password; the
// one before stops working. An agent's account is refused: its password is
// the platform's (Secret cell-agent-<name>).
func (s *Server) createUserToken(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	if i := slices.IndexFunc(users, func(u keycloak.User) bool { return strings.EqualFold(u.Username, name) }); i >= 0 && slices.Contains(users[i].Groups, GroupAgents) {
		return errorf(http.StatusConflict, "%s is an agent's account: the platform keeps its password", name)
	}
	token, err := s.Identity.CreateAppPassword(r.Context(), name)
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusCreated, map[string]string{"token": token})
	return nil
}

type groupView struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Kind    string   `json:"kind"`
	Parent  string   `json:"parent,omitempty"`
}

func viewGroup(g keycloak.Group) groupView {
	members := g.Members
	if members == nil {
		members = []string{}
	}
	sort.Strings(members)
	kind := g.Kind
	if kind == "" {
		kind = "group"
	}
	return groupView{Name: g.Name, Members: members, Kind: kind, Parent: g.Parent}
}

// groupKind checks a kind and parent from a request: a team has its
// department as parent, nothing else has one. "group" is a plain group.
func groupKind(kind, parent string) (string, error) {
	if (kind == keycloak.KindTeam) != (parent != "") {
		return "", errorf(http.StatusBadRequest, "a team has its department as parent, nothing else has one")
	}
	switch kind {
	case keycloak.KindDepartment, keycloak.KindTeam:
		return kind, nil
	case "", "group":
		return "", nil
	}
	return "", errorf(http.StatusBadRequest, "kind: department, team or group")
}

func (s *Server) listGroups(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	groups, err := s.Identity.ListGroups(r.Context())
	if err != nil {
		return identityError(err)
	}
	out := []groupView{}
	for _, g := range groups {
		out = append(out, viewGroup(g))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) createGroup(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		Parent string `json:"parent"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.Name) == "" {
		return errorf(http.StatusBadRequest, "name is required")
	}
	kind, err := groupKind(req.Kind, req.Parent)
	if err != nil {
		return err
	}
	affects(r.Context(), "group/"+req.Name)
	if req.Parent != "" {
		affects(r.Context(), "group/"+req.Parent)
	}
	g, err := s.Identity.CreateGroup(r.Context(), keycloak.Group{Name: req.Name, Kind: kind, Parent: req.Parent})
	if err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusCreated, viewGroup(g))
	return nil
}

// setGroupStructure makes a group a department, a team or a plain group.
func (s *Server) setGroupStructure(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Kind   *string `json:"kind"`
		Parent string  `json:"parent"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Kind == nil {
		return errorf(http.StatusBadRequest, "kind is required")
	}
	kind, err := groupKind(*req.Kind, req.Parent)
	if err != nil {
		return err
	}
	if req.Parent != "" {
		affects(r.Context(), "group/"+req.Parent)
	}
	g, err := s.Identity.SetGroupStructure(r.Context(), r.PathValue("name"), kind, req.Parent)
	if err != nil {
		return identityError(err)
	}
	actionDetail(r.Context(), strings.TrimSpace(kind+" "+req.Parent))
	writeJSON(w, http.StatusOK, viewGroup(g))
	return nil
}

// changeGroupMembers adds and removes single members. It never sends the
// whole list, so two admins editing one group cannot undo each other.
func (s *Server) changeGroupMembers(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if len(req.Add)+len(req.Remove) == 0 {
		return errorf(http.StatusBadRequest, "add or remove someone")
	}
	for _, u := range req.Add {
		if slices.Contains(req.Remove, u) {
			return errorf(http.StatusBadRequest, "%s is both added and removed", u)
		}
	}
	for _, u := range append(slices.Clone(req.Add), req.Remove...) {
		affects(r.Context(), "user/"+u)
	}
	g, err := s.Identity.ChangeGroupMembers(r.Context(), r.PathValue("name"), req.Add, req.Remove)
	if err != nil {
		return identityError(err)
	}
	done := []string{}
	if len(req.Add) > 0 {
		done = append(done, "added "+strings.Join(req.Add, ", "))
	}
	if len(req.Remove) > 0 {
		done = append(done, "removed "+strings.Join(req.Remove, ", "))
	}
	actionDetail(r.Context(), strings.Join(done, "; "))
	writeJSON(w, http.StatusOK, viewGroup(g))
	return nil
}
