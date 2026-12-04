package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// SummarizedAnnotation marks a change that applied itself once the daily
// summary to IT listed it (E-237).
const SummarizedAnnotation = "cell.internal/summarized"

// summaryEvery is how long the oldest change not yet listed waits for the
// next ones before the summary goes out.
const summaryEvery = 24 * time.Hour

// Summary mails the cell's admins once a day what agents changed without a
// person (E-95, E-237): once the oldest change that applied itself and is
// not yet listed ended a day ago, it lists them all. A quiet cell mails
// nothing, and a restart loses nothing. Without a mail server set, or an
// admin with an address, the console's change log is all.
type Summary struct {
	Client client.Client
	// Reader reads Secrets uncached (E-70).
	Reader     client.Reader
	Recipients func(context.Context) ([]string, error)
	// Send is cell.Mail.Send; tests replace it.
	Send sendFunc
}

func (s *Summary) Start(ctx context.Context) error {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := s.Summarize(ctx, time.Now()); err != nil {
			ctrl.Log.Error(err, "summarizing what applied itself")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Summarize sends the summary if one is due at now.
func (s *Summary) Summarize(ctx context.Context, now time.Time) error {
	var changes cellv1.ChangeRequestList
	if err := s.Client.List(ctx, &changes); err != nil {
		return err
	}
	var due []cellv1.ChangeRequest
	for _, cr := range changes.Items {
		if cr.Spec.Approval.By == cellv1.PolicyAutonomy && cr.Status.FinishedAt != nil && cr.Annotations[SummarizedAnnotation] == "" {
			due = append(due, cr)
		}
	}
	slices.SortFunc(due, func(a, b cellv1.ChangeRequest) int { return a.Status.FinishedAt.Compare(b.Status.FinishedAt.Time) })
	if len(due) == 0 || now.Sub(due[0].Status.FinishedAt.Time) < summaryEvery {
		return nil
	}
	m, err := cellMail(ctx, s.Reader)
	if err != nil || m == nil {
		return err
	}
	to, err := s.Recipients(ctx)
	if err != nil || len(to) == 0 {
		return err
	}
	cfg, err := cell.LoadConfig(ctx, s.Reader)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Agents made these %d changes in the cell %s without a person, as each can be undone (E-95):\n\n", len(due), cfg.Domain)
	for _, cr := range due {
		// The agent wrote the reason: one line, cut short, so it reads as a
		// note and not as a mail of its own.
		reason := strings.Join(strings.Fields(cr.Spec.Reason), " ")
		if r := []rune(reason); len(r) > 200 {
			reason = string(r[:200]) + "..."
		}
		fmt.Fprintf(&b, "- %s: %s of %s by agent %s (task %s), %s. %s\n  https://%s/apps/%s\n",
			cr.Status.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"), cmp.Or(cr.Spec.Action, actionUpdate), cr.Spec.App,
			cr.Spec.Requester.Name, cr.Spec.Task, strings.ToLower(string(cr.Status.Phase)), reason, cfg.Host("console"), cr.Spec.App)
	}
	b.WriteString("\nAn update undoes itself in one click in the console; an install goes with a remove. Admins narrow what agents do on their own in Agents (Ask first).\n")
	subject := fmt.Sprintf("What agents changed on their own (%s)", cfg.Domain)
	// Sent before it is marked: a mark that fails lists the change again.
	if err := sender(s.Send)(ctx, *m, to, subject, b.String()); err != nil {
		return fmt.Errorf("summary of what applied itself: %w", err)
	}
	at := now.UTC().Format(time.RFC3339)
	for i := range due {
		if err := annotate(ctx, s.Client, &due[i], SummarizedAnnotation, at); err != nil {
			return err
		}
	}
	return nil
}
