package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The backup target is no app, so it is set without a ChangeRequest: the
// operator first checks that it can write to it (like createJoin, a call of
// an admin with an immediate effect). cell.TargetRequest checks the values.

func (s *Server) getBackupTarget(w http.ResponseWriter, r *http.Request, c *Caller) error {
	t, err := s.backupTarget(r.Context())
	if err != nil {
		return err
	}
	// Viewers see where backups go and whether the check passed (E-63).
	// Nor do agents see the key's ID: it goes to the model (E-202).
	if forViewer(c) || c.Role == RoleAgent {
		t.AccessKey = ""
	}
	if forViewer(c) {
		t.User = ""
		for _, c := range []*cell.BackupCheck{t.Check, t.Recheck} {
			if c != nil {
				c.Message = ""
			}
		}
	}
	writeJSON(w, http.StatusOK, t)
	return nil
}

// backupTarget reads what the operator tells about the target. Until it
// told anything, the cell has none.
func (s *Server) backupTarget(ctx context.Context) (cell.BackupTarget, error) {
	var t cell.BackupTarget
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus}, &cm)
	if apierrors.IsNotFound(err) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal([]byte(cm.Data[cell.BackupTargetStatusKey]), &t); err != nil {
		return t, fmt.Errorf("backup target status: %w", err)
	}
	return t, nil
}

// setBackupTarget asks the operator to check a new target and use it if
// the check passes. One check at a time: the request has a fixed name.
func (s *Server) setBackupTarget(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var q cell.TargetRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	if err := q.Check(); err != nil {
		return errorf(http.StatusBadRequest, "%v", err)
	}
	// Milliseconds: the console tells this check from an earlier one by it.
	at := s.now().UTC().Truncate(time.Millisecond)
	data := q.Data()
	data["requester"], data["requestedAt"] = c.Username, at.Format(time.RFC3339Nano)
	req := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: cell.BackupTargetRequest, Namespace: cell.SystemNamespace},
		Type:       corev1.SecretTypeOpaque,
		StringData: data,
	}
	err := s.Kube.Create(r.Context(), req)
	if apierrors.IsAlreadyExists(err) {
		return errorf(http.StatusConflict, "a backup target is being checked; wait for its result")
	}
	if err != nil {
		return err
	}
	if uid, ok := r.Context().Value(backupRequestKey{}).(*types.UID); ok {
		*uid = req.UID
	}
	t, err := s.backupTarget(r.Context())
	if err != nil {
		return err
	}
	prefix := q.Prefix
	if prefix == "" {
		prefix = t.Prefix
	}
	t.Check = &cell.BackupCheck{State: cell.CheckRunning, Target: q.Where(q.Root(prefix)), At: at, By: c.Username}
	writeJSON(w, http.StatusAccepted, t)
	return nil
}

// BackupSettings is how long the cell keeps backups (E-174) and how many
// of each app's newest copies it keeps however old (E-268); an app may set
// its own in its backup policy.
type BackupSettings struct {
	RetentionDays int `json:"retentionDays"`
	KeepCopies    int `json:"keepCopies"`
}

func (s *Server) getBackupSettings(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	days, err := cell.RetentionDays(r.Context(), s.Kube)
	if err != nil {
		return err
	}
	copies, err := cell.KeepCopies(r.Context(), s.Kube)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, BackupSettings{RetentionDays: days, KeepCopies: copies})
	return nil
}

// setBackupSettings takes effect with the next backup of each app: a
// shorter retention removes older backups then, for good.
func (s *Server) setBackupSettings(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var b BackupSettings
	if err := readJSON(r, &b); err != nil {
		return err
	}
	if b.RetentionDays < cell.RetentionMin || b.RetentionDays > cell.RetentionMax {
		return errorf(http.StatusBadRequest, "retentionDays: from %d to %d", cell.RetentionMin, cell.RetentionMax)
	}
	if b.KeepCopies < cell.KeepCopiesMin || b.KeepCopies > cell.KeepCopiesMax {
		return errorf(http.StatusBadRequest, "keepCopies: from %d to %d", cell.KeepCopiesMin, cell.KeepCopiesMax)
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]string{cell.RetentionKey: strconv.Itoa(b.RetentionDays), cell.KeepCopiesKey: strconv.Itoa(b.KeepCopies)}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupSettings}}
	if err := s.Kube.Patch(r.Context(), cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, b)
	return nil
}
