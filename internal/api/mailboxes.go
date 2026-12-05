package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// People's mailboxes on the cell's own mail server (E-120). A mailbox is
// named like its person, <username>@<domain>; mail clients log in with the
// address and an app password made here.

// Mailboxes is the own mail server's side; *stalwart.Client.
type Mailboxes interface {
	List(ctx context.Context) ([]stalwart.Mailbox, error)
	Create(ctx context.Context, name, description string) (stalwart.Mailbox, error)
	Remove(ctx context.Context, name string) error
	AddPassword(ctx context.Context, name, description string) (stalwart.Password, string, error)
	RemovePassword(ctx context.Context, name, id string) error
	// RevokePasswords returns the names it could not revoke, with their errors.
	RevokePasswords(ctx context.Context, names ...string) map[string]error
	// AdminMail and SetAdminMail read and set who gets the mail to the
	// list stalwart.Postmaster or stalwart.Abuse (E-273).
	AdminMail(ctx context.Context, list string) ([]string, error)
	SetAdminMail(ctx context.Context, list string, to []string) error
	// SetDomain changes the mail domain, which Setup moves the server to
	// (E-340).
	SetDomain(domain string)
	Setup(ctx context.Context) error
}

// Ports mail clients use; deploy/base/mail.yaml opens them.
const (
	imapPort = 993
	smtpPort = 465
)

// reservedMailboxes are addresses the server or the cell needs for itself:
// cell@ sends the cell's mail, postmaster@ and abuse@ are for other mail
// servers (RFC 5321, RFC 2142) and reach the admins (E-273). admin@,
// administrator@, hostmaster@, postmaster@ and webmaster@ are kept so no
// person but the admins receives CA domain-validation mail for the cell
// domain (CA/Browser Forum BR 3.2.2.4.4).
var reservedMailboxes = []string{"abuse", "admin", "administrator", "cell", "hostmaster", "mailer-daemon", "noreply", "postmaster", "root", "webmaster"}

// mailboxName is a name that is a plain address: lowercase letters, digits
// and . _ - inside.
var mailboxName = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]|\.[a-z0-9_-])*$`)

type mailboxesView struct {
	Domain string `json:"domain"`
	// Host is the server mail clients set for IMAP and SMTP.
	Host      string        `json:"host"`
	IMAPPort  int           `json:"imapPort"`
	SMTPPort  int           `json:"smtpPort"`
	Mailboxes []mailboxView `json:"mailboxes"`
	// AdminMail is who gets the mail to postmaster@ and abuse@ (E-273).
	AdminMail adminMail `json:"adminMail"`
}

type adminMail struct {
	Postmaster []string `json:"postmaster"`
	Abuse      []string `json:"abuse"`
}

type mailboxView struct {
	stalwart.Mailbox
	// Person is active or locked, or removed: the person is gone, the mail
	// is left.
	Person string `json:"person"`
}

func mailboxError(err error) error {
	switch {
	case errors.Is(err, stalwart.ErrNotFound):
		return errorf(http.StatusNotFound, "no such mailbox or password")
	case errors.Is(err, stalwart.ErrExists):
		return errorf(http.StatusConflict, "the mailbox exists already")
	case errors.Is(err, stalwart.ErrNotReady):
		return errorf(http.StatusServiceUnavailable, "%v", err)
	}
	return err
}

// mailServer is the own mail server, or 409 on a cell without one.
func (s *Server) mailServer(ctx context.Context) (Mailboxes, *ownMail, error) {
	o, err := s.ownMail(ctx)
	if err != nil {
		return nil, nil, err
	}
	if s.Mailboxes == nil || o == nil {
		return nil, nil, errorf(http.StatusConflict, "the cell has no own mail server")
	}
	return s.Mailboxes, o, nil
}

// person is the active person of that name: 404 without one, 409 while
// locked. Superusers and machine accounts get no mailbox, as they get no
// invite: mail to their address could reset their sign-in.
func (s *Server) person(ctx context.Context, name string) (keycloak.User, error) {
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return keycloak.User{}, identityError(err)
	}
	i := slices.IndexFunc(users, func(u keycloak.User) bool { return u.Username == name })
	switch {
	case i < 0:
		return keycloak.User{}, errorf(http.StatusNotFound, "no person %q", name)
	case users[i].Superuser || users[i].Machine:
		return keycloak.User{}, errorf(http.StatusForbidden, "%s is a superuser or machine account; those get no mailbox", name)
	case !users[i].Active:
		return keycloak.User{}, errorf(http.StatusConflict, "%s is locked", name)
	}
	return users[i], nil
}

// ownerRecord is what MailboxOwners keeps under a mailbox's name: when it
// was made and the fixed id of the person it was made for. A record that
// outlives its mailbox matches no later one of the name, made at another
// time.
func ownerRecord(m stalwart.Mailbox, uid string) string {
	return m.Created.UTC().Format(time.RFC3339) + " " + uid
}

// mailboxOwners reads the records of MailboxOwners.
func (s *Server) mailboxOwners(ctx context.Context) (map[string]string, error) {
	cm := &corev1.ConfigMap{}
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailboxOwners}, cm); err != nil {
		return nil, err
	}
	return cm.Data, nil
}

// owner is the person a mailbox was made for: the account of its username
// and the fixed id its record names. A later account of the same username, or another
// one renamed to it, is not: the mail is the earlier person's.
func owner(users []keycloak.User, owners map[string]string, m stalwart.Mailbox) (keycloak.User, bool) {
	i := slices.IndexFunc(users, func(u keycloak.User) bool {
		return u.Username == m.Name && u.UID != "" && !m.Created.IsZero() && owners[m.Name] == ownerRecord(m, u.UID)
	})
	if i < 0 {
		return keycloak.User{}, false
	}
	return users[i], true
}

func (s *Server) listMailboxes(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	mb, o, err := s.mailServer(r.Context())
	if err != nil {
		return err
	}
	list, err := mb.List(r.Context())
	if err != nil {
		return mailboxError(err)
	}
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	owners, err := s.mailboxOwners(r.Context())
	if err != nil {
		return err
	}
	var admins adminMail
	if admins.Postmaster, err = mb.AdminMail(r.Context(), stalwart.Postmaster); err != nil {
		return mailboxError(err)
	}
	if admins.Abuse, err = mb.AdminMail(r.Context(), stalwart.Abuse); err != nil {
		return mailboxError(err)
	}
	out := mailboxesView{Domain: o.domain, Host: o.host(), IMAPPort: imapPort, SMTPPort: smtpPort, Mailboxes: []mailboxView{}, AdminMail: admins}
	for _, m := range list {
		v := mailboxView{Mailbox: m, Person: "removed"}
		if u, ok := owner(users, owners, m); ok {
			v.Person = map[bool]string{true: "active", false: "locked"}[u.Active]
		}
		out.Mailboxes = append(out.Mailboxes, v)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// adminMailTo is who gets the mail to postmaster@ and abuse@ (E-273):
// every active admin at the mailbox made for them on the own server.
// abuse@ also reaches an admin without one at their mail address, unless
// that is on the cell's domain, where only mailboxes take mail. postmaster@
// stays on the cell: certificate authorities mail it to check who owns the
// domain, so an outside inbox someone else takes over must not get it.
func adminMailTo(users []keycloak.User, owners map[string]string, boxes []stalwart.Mailbox, domain string) adminMail {
	to := adminMail{Postmaster: []string{}, Abuse: []string{}}
	for _, u := range users {
		if !u.Active || u.Machine || !slices.Contains(u.Groups, cell.AdminGroup) {
			continue
		}
		i := slices.IndexFunc(boxes, func(m stalwart.Mailbox) bool { return m.Name == u.Username })
		switch {
		case i >= 0 && owners[u.Username] == ownerRecord(boxes[i], u.UID) && u.UID != "":
			to.Postmaster = append(to.Postmaster, boxes[i].Address)
			to.Abuse = append(to.Abuse, boxes[i].Address)
		case u.Email != "" && !strings.HasSuffix(strings.ToLower(u.Email), "@"+strings.ToLower(domain)):
			to.Abuse = append(to.Abuse, u.Email)
		}
	}
	slices.Sort(to.Postmaster)
	slices.Sort(to.Abuse)
	to.Postmaster, to.Abuse = slices.Compact(to.Postmaster), slices.Compact(to.Abuse)
	return to
}

// syncAdminMail sets who gets postmaster@ and abuse@; a cell without its
// own mail server has neither.
func (s *Server) syncAdminMail(ctx context.Context) error {
	if s.Mailboxes == nil {
		return nil
	}
	o, err := s.ownMail(ctx)
	if err != nil || o == nil {
		return err
	}
	// Read before the list: a restore's check noted later is for a server
	// that is stopped by then, whose store this list is not (E-276).
	sec, held, err := s.heldMail(ctx)
	if err != nil {
		return err
	}
	boxes, err := s.Mailboxes.List(ctx)
	if err != nil {
		return err
	}
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return err
	}
	owners, err := s.mailboxOwners(ctx)
	if err != nil {
		return err
	}
	if err := s.relockMail(ctx, sec, held, boxes, users, owners); err != nil {
		return err
	}
	to := adminMailTo(users, owners, boxes, o.domain)
	// postmaster first: it may still hold abuse@ as an alias (E-273).
	if err := s.Mailboxes.SetAdminMail(ctx, stalwart.Postmaster, to.Postmaster); err != nil {
		return err
	}
	return s.Mailboxes.SetAdminMail(ctx, stalwart.Abuse, to.Abuse)
}

// relockMail answers a restore of the mail server's store (E-276), once
// the restored server answers: the copy brings back mail passwords revoked
// since, so every mailbox with passwords whose person is not active
// (locked, removed or gone) is held, and DrainMail revokes them again. It
// lets go of the restore's check in the same write, made against the
// Secret as read before the list (sec): a write meanwhile is a conflict,
// and the next pass tries again.
func (s *Server) relockMail(ctx context.Context, sec *corev1.Secret, held []string, boxes []stalwart.Mailbox, users []keycloak.User, owners map[string]string) error {
	if _, ok := sec.Data[cell.MailRevokeCheck]; !ok {
		return nil
	}
	revoked, err := revokedOf(sec)
	if err != nil {
		return err
	}
	names := slices.Clone(held)
	for _, m := range boxes {
		u, ok := owner(users, owners, m)
		if len(m.Passwords) > 0 && (!ok || !u.Active) {
			if !slices.Contains(names, m.Name) {
				names = append(names, m.Name)
			}
			continue
		}
		// An active person's passwords that ended since the copy: all of
		// them at a lock, a reset or a removal, or one by one.
		rv := revoked[m.Name]
		for _, p := range m.Passwords {
			if (!rv.Before.IsZero() && !p.Created.After(rv.Before)) || slices.Contains(rv.IDs, passwordKey(p)) {
				if err := s.Mailboxes.RemovePassword(ctx, m.Name, p.ID); err != nil && !errors.Is(err, stalwart.ErrNotFound) {
					return fmt.Errorf("removing again a mail password the restored store brought back: %w", err)
				}
			}
		}
	}
	delete(sec.Data, cell.MailRevokeCheck)
	if err := s.writeHeld(ctx, sec, names); err != nil {
		return fmt.Errorf("holding the mail passwords the restored store brought back: %w", err)
	}
	s.log().Info("mail store restored: mail passwords of people who are not active wait to be revoked again", "names", names)
	return nil
}

// mailRevoked is what Secret cell.MailRevoke keeps under key
// cell.MailRevokeRecord per mailbox, for a restore of an older copy of the
// mail server's store (E-276): when all its passwords ended last (a lock, a
// reset, a removal, the mailbox removed) and each password removed alone,
// as passwordKey. ponytail: it only grows, by a line per removed password.
type mailRevoked struct {
	Before time.Time `json:"before,omitzero"`
	IDs    []string  `json:"ids,omitempty"`
}

// passwordKey names a password across restores: an id the server gives
// again after a restore has another time.
func passwordKey(p stalwart.Password) string {
	return p.ID + "@" + p.Created.UTC().Format(time.RFC3339Nano)
}

func revokedOf(sec *corev1.Secret) (map[string]mailRevoked, error) {
	out := map[string]mailRevoked{}
	if raw, ok := sec.Data[cell.MailRevokeRecord]; ok {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("secret %s/%s, key %s: %w", cell.SystemNamespace, cell.MailRevoke, cell.MailRevokeRecord, err)
		}
	}
	return out, nil
}

// setRevoked changes the record of name in sec, which the caller writes.
func setRevoked(sec *corev1.Secret, name string, change func(*mailRevoked)) error {
	all, err := revokedOf(sec)
	if err != nil {
		return err
	}
	rv := all[name]
	change(&rv)
	all[name] = rv
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data[cell.MailRevokeRecord] = raw
	return nil
}

// noteRevoked writes a change of the record of name.
func (s *Server) noteRevoked(ctx context.Context, name string, change func(*mailRevoked)) error {
	sec, names, err := s.heldMail(ctx)
	if err != nil {
		return err
	}
	if err := setRevoked(sec, name, change); err != nil {
		return err
	}
	return s.writeHeld(ctx, sec, names)
}

// KeepAdminMail keeps postmaster@ and abuse@ on the admins: a new admin,
// mailbox or address counts within a minute. ponytail: a poll, not a hook in
// every handler that changes admins, mailboxes or addresses.
func (s *Server) KeepAdminMail(ctx context.Context, every time.Duration) {
	for {
		if err := s.syncAdminMail(ctx); err != nil && ctx.Err() == nil {
			s.log().Info("postmaster and abuse not set", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (s *Server) createMailbox(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	mb, o, err := s.mailServer(r.Context())
	if err != nil {
		return err
	}
	if !mailboxName.MatchString(name) || len(name) > 64 {
		return errorf(http.StatusBadRequest, "%q is no plain mail address; a mailbox needs a username of lowercase letters, digits and . _ -", name)
	}
	if slices.Contains(reservedMailboxes, name) {
		return errorf(http.StatusConflict, "%s@ is kept for the mail server itself", name)
	}
	u, err := s.person(r.Context(), name)
	if err != nil {
		return err
	}
	// Another person's address of that name on the mail domain would
	// land here (E-340).
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	for _, x := range users {
		if l, d, ok := strings.Cut(x.Email, "@"); ok && x.Username != name && strings.ToLower(l) == name && strings.EqualFold(d, o.domain) {
			return errorf(http.StatusConflict, "%s is the address of %s, whose mail would land in this mailbox: give %s another address first", x.Email, x.Username, x.Username)
		}
	}
	// Once made, the mailbox gets its note or goes again, also when the
	// caller leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	m, err := mb.Create(ctx, name, u.Name)
	if err != nil {
		return mailboxError(err)
	}
	// Without the record the mailbox would be nobody's: take it back.
	patch, err := json.Marshal(map[string]any{"data": map[string]string{name: ownerRecord(m, u.UID)}})
	if err == nil {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailboxOwners}}
		err = s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch))
	}
	if err != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if rerr := mb.Remove(ctx, name); rerr != nil {
			err = fmt.Errorf("%w; the new mailbox stays without an owner: %v", err, rerr)
		}
		return err
	}
	writeJSON(w, http.StatusCreated, mailboxView{Mailbox: m, Person: "active"})
	return nil
}

func (s *Server) removeMailbox(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	mb, _, err := s.mailServer(r.Context())
	if err != nil {
		return err
	}
	name := r.PathValue("name")
	if err := s.noteRevoked(r.Context(), name, func(rv *mailRevoked) { rv.Before = s.now() }); err != nil {
		return errorf(http.StatusBadGateway, "nothing is changed: the platform could not note that the mail passwords of %s end: %v", name, err)
	}
	if err := mb.Remove(r.Context(), name); err != nil {
		return mailboxError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) createMailPassword(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Description string `json:"description"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Description == "" || len(req.Description) > 100 {
		return errorf(http.StatusBadRequest, "description: where the password is used, such as Phone; at most 100 characters")
	}
	name := r.PathValue("name")
	mb, _, err := s.mailServer(r.Context())
	if err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	u, err := s.person(r.Context(), name)
	if err != nil {
		return err
	}
	// The next pass revokes every password of a held name, a new one too.
	_, held, err := s.heldMail(r.Context())
	if err != nil {
		return errorf(http.StatusBadGateway, "whose mail passwords wait to be revoked is unknown: %v", err)
	}
	if slices.Contains(held, name) {
		return errorf(http.StatusConflict, "the mail passwords of %s wait to be revoked; try again once the mail server has revoked them", name)
	}
	list, err := mb.List(r.Context())
	if err != nil {
		return mailboxError(err)
	}
	if i := slices.IndexFunc(list, func(m stalwart.Mailbox) bool { return m.Name == name }); i >= 0 {
		owners, err := s.mailboxOwners(r.Context())
		if err != nil {
			return err
		}
		if _, ok := owner([]keycloak.User{u}, owners, list[i]); !ok {
			return errorf(http.StatusConflict, "%s@ holds the mail of an earlier person of that name; remove the mailbox first", name)
		}
	}
	p, secret, err := mb.AddPassword(r.Context(), name, req.Description)
	if err != nil {
		return mailboxError(err)
	}
	affects(r.Context(), "password/"+p.ID)
	writeJSON(w, http.StatusCreated, struct {
		stalwart.Password
		Secret string `json:"secret"`
	}{p, secret})
	return nil
}

func (s *Server) removeMailPassword(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	mb, _, err := s.mailServer(r.Context())
	if err != nil {
		return err
	}
	name, id := r.PathValue("name"), r.PathValue("id")
	list, err := mb.List(r.Context())
	if err != nil {
		return mailboxError(err)
	}
	var p *stalwart.Password
	for _, m := range list {
		if i := slices.IndexFunc(m.Passwords, func(p stalwart.Password) bool { return p.ID == id }); m.Name == name && i >= 0 {
			p = &m.Passwords[i]
		}
	}
	if p == nil {
		return mailboxError(stalwart.ErrNotFound)
	}
	// Noted first: a restore of an older copy would bring it back (E-276).
	if err := s.noteRevoked(r.Context(), name, func(rv *mailRevoked) { rv.IDs = append(rv.IDs, passwordKey(*p)) }); err != nil {
		return errorf(http.StatusBadGateway, "nothing is changed: the platform could not note that the password ends: %v", err)
	}
	if err := mb.RemovePassword(r.Context(), name, id); err != nil {
		return mailboxError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// revokeMail takes a person's mail passwords away when they are locked,
// removed or start over with their second factor; the mail stays. The
// caller held the name first (holdMail), so from before the change the
// mail server starts in recovery mode, closed to mail apps (cmd/mailgate),
// and DrainMail revokes the passwords later if this does not, also after the
// API ended halfway (E-215). A revocation that works lets go of the name. A
// mail server that does not answer is enough only with no pod of it left; a
// running one still takes the passwords, so the answer is 502. True: the
// passwords wait for a mail server that is gone, and the caller says so. A
// client that goes away does not stop it.
func (s *Server) revokeMail(ctx context.Context, name, done string) (bool, error) {
	if s.Mailboxes == nil {
		return false, nil
	}
	rctx, cancel := detached(ctx)
	err := s.Mailboxes.RevokePasswords(rctx, name)[name]
	cancel()
	// What follows gets a time of its own: a mail server that used up the
	// first must not stop it.
	ctx, cancel = detached(ctx)
	defer cancel()
	if err == nil {
		if uerr := s.unholdMail(ctx, name); uerr != nil {
			// The name stays held until DrainMail lets go of it.
			s.log().Error("let go of mail passwords that are revoked", "name", name, "error", uerr)
		}
		return false, nil
	}
	var pods corev1.PodList
	if perr := s.Kube.List(ctx, &pods, client.InNamespace(cell.SystemNamespace), client.MatchingLabels{"app.kubernetes.io/name": cell.OwnMailApp}); perr != nil {
		return false, errorf(http.StatusBadGateway, "%s; the platform revokes the mail passwords once the mail server answers, but could not check that no mail server runs: %v; %v", done, err, perr)
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return false, errorf(http.StatusBadGateway, "%s; the mail server runs but does not answer, so the mail passwords still work until it does; the platform keeps trying: %v", done, err)
		}
	}
	return true, nil
}

// detached keeps a change to a person and their mail passwords going when
// the client goes away halfway, for at most detachFor per step.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachFor)
}

// detachFor is a variable for the tests.
var detachFor = time.Minute

// holdMail adds a name to Secret cell.MailRevoke before the person changes:
// from then on the mail server starts closed to mail apps, and DrainMail
// revokes the passwords if revokeMail does not get to it. A failed hold
// changes nothing, so the caller stops; a write it cannot confirm may still
// have arrived, and then the next pass revokes the passwords.
func (s *Server) holdMail(ctx context.Context, name string) error {
	if s.Mailboxes == nil {
		return nil
	}
	sec, names, err := s.heldMail(ctx)
	if err != nil {
		return errorf(http.StatusBadGateway, "nothing is changed: the platform could not note that the mail passwords of %s are to be revoked: %v", name, err)
	}
	if slices.Contains(names, name) {
		return nil
	}
	// Every password the name has now ends; a restore must not bring one
	// back (E-276). None is made while the name is held.
	if err := setRevoked(sec, name, func(rv *mailRevoked) { rv.Before = s.now() }); err != nil {
		return errorf(http.StatusBadGateway, "nothing is changed: %v", err)
	}
	if err := s.writeHeld(ctx, sec, append(names, name)); err != nil {
		return errorf(http.StatusBadGateway, "%s is not changed, but their mail passwords may still be revoked: the platform could not confirm its note that they are to be revoked (%v). Check them and try again.", name, err)
	}
	return nil
}

// unholdMail takes a name out of Secret cell.MailRevoke.
func (s *Server) unholdMail(ctx context.Context, name string) error {
	sec, names, err := s.heldMail(ctx)
	if err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == name })
	if len(left) == len(names) {
		return nil
	}
	return s.writeHeld(ctx, sec, left)
}

// heldMail is Secret cell.MailRevoke, new if there is none, and its names.
func (s *Server) heldMail(ctx context.Context) (*corev1.Secret, []string, error) {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailRevoke}, Type: corev1.SecretTypeOpaque}
	err := s.Kube.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	if apierrors.IsNotFound(err) {
		return sec, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	names, err := cell.MailRevokeHeld(sec)
	return sec, names, err
}

// writeHeld writes the names into Secret sec, as heldMail read it; a
// restore's check beside them stays (E-276).
func (s *Server) writeHeld(ctx context.Context, sec *corev1.Secret, names []string) error {
	delete(sec.Data, cell.MailRevokeNames)
	if len(names) > 0 {
		slices.Sort(names)
		raw, err := json.Marshal(names)
		if err != nil {
			return err
		}
		if sec.Data == nil {
			sec.Data = map[string][]byte{}
		}
		sec.Data[cell.MailRevokeNames] = raw
	}
	if sec.ResourceVersion == "" {
		return s.Kube.Create(ctx, sec)
	}
	// Update, not patch: a name added by another API meanwhile is a conflict.
	return s.Kube.Update(ctx, sec)
}

// DrainMail revokes the mail passwords Secret cell.MailRevoke holds and
// lets go of each name whose revocation worked: the mail server leaves
// recovery mode at its next start with none held, which its liveness probe
// brings. One call revokes all names (stalwart.Client.RevokePasswords:
// one account list, a few at a time); a name that fails or does not answer
// stays held, and the others are let go. It holds the mail lock for at
// most twice drainFor: one for reading and revoking, one for writing; what
// it could not confirm in time stays held.
func (s *Server) DrainMail(ctx context.Context) error {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, drainFor)
	defer cancel()
	sec, names, err := s.heldMail(rctx)
	if err != nil {
		return err
	}
	if _, ok := sec.Data[cell.MailRevokeNames]; !ok {
		return nil
	}
	failed := s.Mailboxes.RevokePasswords(rctx, names...)
	left := slices.Sorted(maps.Keys(failed))
	var errs []error
	for _, name := range left {
		errs = append(errs, failed[name])
	}
	if len(left) < len(names) || len(names) == 0 {
		wctx, cancel := context.WithTimeout(ctx, drainFor)
		defer cancel()
		if err := s.writeHeld(wctx, sec, left); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("the mail passwords of %s wait to be revoked: %w", strings.Join(left, ", "), errors.Join(errs...))
	}
	return nil
}

// drainFor is a variable for the tests.
var drainFor = 30 * time.Second

// heldFor is how long GET /v0/mail/revoking waits for the list; a variable
// for the tests.
var heldFor = 5 * time.Second
