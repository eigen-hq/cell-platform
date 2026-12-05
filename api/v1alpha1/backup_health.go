package v1alpha1

import "time"

// BackupInterval is how often an app's schedule backs it up; 0: never.
func BackupInterval(schedule string) time.Duration {
	switch schedule {
	case "hourly":
		return time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	case "none":
		return 0
	}
	return 24 * time.Hour // daily, the default
}

// What an app's backups come to (E-262).
const (
	BackupOK     = "ok"
	BackupNone   = "none"   // no copy yet, an hour after the install
	BackupFailed = "failed" // the backup that ended last failed
	BackupLate   = "late"   // the newest copy is older than the schedule allows
)

// A failed backup is tried again once, BackupRetryAfter after it ended,
// with the reason BackupRetry: most failures pass (a timeout, a busy
// target), and only a retry that fails too warns (E-265).
const (
	BackupRetry      = "retry"
	BackupRetryAfter = 10 * time.Minute
)

// BackupSlack is how long past its schedule an app's copy may come: a
// backup waits for a healthy app and for the gateway, and takes a while.
const BackupSlack = time.Hour

// BackupHealth is what an app's backups come to at a time.
// +kubebuilder:object:generate=false
type BackupHealth struct {
	State string
	// Last is the newest copy, Ended the backup that ended last, Running
	// the newest that has not ended; nil when there is none.
	Last, Ended, Running *Backup
}

// BackupHealthOf tells whether the app has a working backup at now,
// whatever its schedule, data or target: callers decide what concerns them.
func BackupHealthOf(app *App, backups []Backup, now time.Time) BackupHealth {
	var h BackupHealth
	for i := range backups {
		b := &backups[i]
		if b.Spec.App != app.Name {
			continue
		}
		if b.Status.CompletedAt == nil {
			if h.Running == nil || b.CreationTimestamp.After(h.Running.CreationTimestamp.Time) {
				h.Running = b
			}
			continue
		}
		if h.Ended == nil || b.Status.CompletedAt.After(h.Ended.Status.CompletedAt.Time) {
			h.Ended = b
		}
		if b.Status.Phase == RunCompleted && (h.Last == nil || b.Status.CompletedAt.After(h.Last.Status.CompletedAt.Time)) {
			h.Last = b
		}
	}
	interval := BackupInterval(app.Spec.Backup.Schedule)
	switch {
	case h.Ended != nil && h.Ended.Status.Phase == RunFailed:
		h.State = BackupFailed
	case h.Last == nil && now.Sub(app.CreationTimestamp.Time) > BackupSlack:
		h.State = BackupNone
	case h.Last != nil && interval > 0 && now.Sub(h.Last.Status.CompletedAt.Time) > interval+BackupSlack:
		h.State = BackupLate
	default:
		h.State = BackupOK
	}
	return h
}
