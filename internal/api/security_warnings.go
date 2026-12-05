package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Security warnings from the action record (E-261): the admins hear of a
// change to who is an admin and of a reset second factor, once each, by
// mail. The mail is an action of its own (warnAdmins), keyed by the action
// it tells of, so a restart of the API mails nothing twice and the audit
// log shows who was told.

// securityWindow: an action older than this is not mailed any more, so a
// mail server set later or an API that was down does not mail old ones
// (E-82).
const securityWindow = time.Hour

// securityEvent says what a recorded action means for the cell's security,
// or "" when nothing. Only actions that went through count.
func securityEvent(a store.Action) string {
	if a.Outcome != store.Succeeded {
		return ""
	}
	who := "a person"
	if a.ActorKind == store.ByAgent {
		who = "an agent"
	}
	users := func() string {
		var out []string
		for _, t := range a.Targets {
			if u, ok := strings.CutPrefix(t, "user/"); ok {
				out = append(out, u)
			}
		}
		return strings.Join(out, ", ")
	}
	switch {
	case a.Action == "resetSecondFactor":
		return fmt.Sprintf("Second factor of %s reset by %s", users(), who)
	case a.Action == "createUser" && slices.Contains(a.Targets, "group/"+GroupAdmins):
		return fmt.Sprintf("New admin %s added by %s", users(), who)
	case a.Action == "changeGroupMembers" && slices.Contains(a.Targets, "group/"+GroupAdmins):
		return fmt.Sprintf("Admin role changed by %s (%s)", who, a.Detail)
	}
	return ""
}

// warnKey is the key of the mail that told the admins of action id.
func warnKey(id int64) string { return "warned/" + strconv.FormatInt(id, 10) + "/" }

// WarnSecurity mails the admins of each security event in the action
// record, every interval until ctx ends.
func (s *Server) WarnSecurity(ctx context.Context, every time.Duration) {
	for {
		if err := s.warnSecurity(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("security warnings", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (s *Server) warnSecurity(ctx context.Context) error {
	if s.Actions == nil {
		return nil
	}
	now := s.now().UTC()
	list, err := s.Actions.Actions(ctx, store.ActionFilter{Since: now.Add(-securityWindow), Limit: 1000})
	if err != nil {
		return err
	}
	var due []store.Action
	for _, a := range list {
		if securityEvent(a) == "" {
			continue
		}
		told, err := s.Actions.Actions(ctx, store.ActionFilter{KeyPrefix: warnKey(a.ID), Limit: 1})
		if err != nil {
			return err
		}
		if len(told) == 0 {
			due = append(due, a)
		}
	}
	if len(due) == 0 {
		return nil
	}
	var secret corev1.Secret
	err = s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &secret)
	if apierrors.IsNotFound(err) {
		return nil // no mail server: tried again until the hour is over
	}
	if err != nil {
		return err
	}
	m, err := cell.ReadMail(secret.Data)
	if err != nil {
		return err
	}
	cfg, err := cell.LoadConfig(ctx, s.Kube)
	if err != nil {
		return err
	}
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return err
	}
	var to []string
	for _, u := range users {
		if u.Active && u.Email != "" && slices.Contains(u.Groups, GroupAdmins) {
			to = append(to, u.Email)
		}
	}
	send := s.Send
	if send == nil {
		send = func(ctx context.Context, m cell.Mail, to []string, subject, body string) error {
			return m.Send(ctx, to, subject, body)
		}
	}
	var errs []error
	for _, a := range due {
		what := securityEvent(a)
		detail := "nobody: no admin has a mail address"
		if len(to) > 0 {
			body := fmt.Sprintf("%s in the cell %s.\n\nWho: %s (%s)\nWhen: %s\nWhat: %s on %s",
				what, cfg.Domain, a.Actor, a.ActorKind, a.StartedAt.UTC().Format(time.RFC3339), a.Action, strings.Join(a.Targets, ", "))
			if a.Detail != "" {
				body += "\nDetail: " + a.Detail
			}
			if a.Task != "" {
				body += "\nTask: " + a.Task
			}
			body += fmt.Sprintf("\n\nIf you did not expect this, check the audit log: https://%s/audit\n", cfg.Host("console"))
			// Mailed before it is recorded (E-82): a record that fails mails
			// again, a mail that fails is tried again.
			if err := send(ctx, m, to, fmt.Sprintf("Security: %s (%s)", what, cfg.Domain), body); err != nil {
				errs = append(errs, fmt.Errorf("action %d: %w", a.ID, err))
				continue
			}
			detail = fmt.Sprintf("mailed %d admins: %s", len(to), what)
		}
		at := now
		if _, err := s.Actions.RecordAction(ctx, store.Action{Key: warnKey(a.ID), ActorKind: store.ByOperator, Actor: operator,
			Action: "warnAdmins", Targets: a.Targets, Detail: detail, Outcome: store.Succeeded, StartedAt: at, EndedAt: &at}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
