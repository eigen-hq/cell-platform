package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The own mail server's backups (E-276): the operator uploads its nightly
// copy and notes the result in ConfigMap cell.MailBackupStatus; an admin
// restores a copy as a change of "app" cell.MailBackupKey.

type mailBackupView struct {
	// At is when the last upload that worked started; Copy the copy it took.
	At   *time.Time `json:"at"`
	Copy string     `json:"copy,omitempty"`
	// Tried is when the last upload started; Error why it failed.
	Tried *time.Time `json:"tried"`
	Error string     `json:"error,omitempty"`
	// Copies the backup target holds, newest first: each can be restored.
	Copies []mailCopyView `json:"copies"`
}

type mailCopyView struct {
	Name string `json:"name"`
	// Taken is when the mail server wrote the copy.
	Taken time.Time `json:"taken"`
}

func (s *Server) mailBackup(ctx context.Context) (cell.MailBackup, error) {
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus}, &cm)
	if err != nil && !apierrors.IsNotFound(err) {
		return cell.MailBackup{}, err
	}
	return cell.ReadMailBackup(cm.Data), nil
}

func (s *Server) getMailBackup(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	if _, _, err := s.mailServer(r.Context()); err != nil {
		return err
	}
	st, err := s.mailBackup(r.Context())
	if err != nil {
		return err
	}
	when := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	out := mailBackupView{At: when(st.At), Copy: st.Copy, Tried: when(st.Tried), Error: st.Error, Copies: []mailCopyView{}}
	for _, c := range st.Copies {
		if t, ok := cell.MailCopyTime(c); ok {
			out.Copies = append(out.Copies, mailCopyView{Name: c, Taken: t})
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// restoreMail records the restore of a copy of the mail server's store,
// for an admin to approve: it brings back every mailbox as it was then and
// loses the mail since. The operator runs it (internal/controller,
// restoreMail).
func (s *Server) restoreMail(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req struct {
		Copy   string `json:"copy"`
		Reason string `json:"reason"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if _, _, err := s.mailServer(r.Context()); err != nil {
		return err
	}
	taken, ok := cell.MailCopyTime(req.Copy)
	if !ok {
		return errorf(http.StatusBadRequest, "copy: the name of a copy of the mail server, such as backup-20261205T023000Z")
	}
	st, err := s.mailBackup(r.Context())
	if err != nil {
		return err
	}
	if !slices.Contains(st.Copies, req.Copy) {
		return errorf(http.StatusNotFound, "the backup target holds no copy %s; GET /v0/mail/backup lists those it holds", req.Copy)
	}
	reason := cmp.Or(req.Reason, "bring the mailboxes back to "+taken.Format("2006-01-02 15:04")+" UTC")
	return s.record(r.Context(), c, w, cellv1.ChangeRequestSpec{App: cell.MailBackupKey, Action: "restore", Reason: reason, Risk: "high", Backup: req.Copy})
}
