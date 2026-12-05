package api

import (
	"cmp"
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
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/notify"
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
	// Only from the identity's own console (importIdentityChanges).
	case a.Action == "grantIdentityRights":
		return fmt.Sprintf("Rights to administer the identity granted to %s by %s", users(), who)
	case a.Action == "revokeIdentityRights":
		return fmt.Sprintf("Rights to administer the identity revoked from %s by %s", users(), who)
	case a.Action == "removeCredential":
		return fmt.Sprintf("A sign-in credential of %s removed by %s", users(), who)
	case a.Action == "setPassword":
		return fmt.Sprintf("Password of %s set by %s", users(), who)
	case a.Action == "impersonate":
		return fmt.Sprintf("%s impersonated by %s", users(), who)
	case a.Action == "auditOn":
		return "Recording of changes in the identity was found off and turned on again"
	}
	return ""
}

// outside marks an action that was made in the identity's own admin
// console, not through the platform.
const outside = "in the identity's own admin console"

// importIdentityChanges records the changes to who may do what that were
// made in the identity itself (E-264), so the audit log shows them and the
// admins are mailed of them as of any other. Keyed by the identity's
// event, each is recorded once.
func (s *Server) importIdentityChanges(ctx context.Context, since time.Time) error {
	changes, err := s.Identity.AdminChanges(ctx, since)
	if err != nil {
		return err
	}
	for _, ch := range changes {
		a := store.Action{Key: "identity/" + ch.ID + "/", ActorKind: store.ByPerson, Actor: cmp.Or(ch.By, "an admin of the identity"),
			Targets: []string{"user/" + ch.User}, Detail: outside, Outcome: store.Succeeded, StartedAt: ch.At, EndedAt: &ch.At}
		if ch.Group != "" {
			a.Targets = []string{"group/" + ch.Group}
		}
		roles := strings.Join(ch.Roles, ", ")
		switch ch.Kind {
		case keycloak.AdminJoined, keycloak.AdminLeft:
			a.Action, a.Targets = "changeGroupMembers", []string{"group/" + GroupAdmins, "user/" + ch.User}
			a.Detail = map[string]string{keycloak.AdminJoined: "added ", keycloak.AdminLeft: "removed "}[ch.Kind] + ch.User + ", " + outside
		case keycloak.AdminCreated:
			a.Action, a.Targets = "createUser", []string{"user/" + ch.User, "group/" + GroupAdmins}
		case keycloak.RightsGranted:
			a.Action, a.Detail = "grantIdentityRights", roles+", "+outside
		case keycloak.RightsRevoked:
			a.Action, a.Detail = "revokeIdentityRights", roles+", "+outside
		case keycloak.SecondFactorRemoved:
			a.Action = "resetSecondFactor"
		case keycloak.CredentialRemoved:
			a.Action = "removeCredential"
		case keycloak.PasswordSet:
			a.Action = "setPassword"
		case keycloak.Impersonated:
			a.Action = "impersonate"
		case keycloak.AuditOff:
			// Who turned it off is in no record the cell reads.
			a.ActorKind, a.Actor, a.Action, a.Targets = store.ByOperator, operator, "auditOn", []string{"cell"}
			a.Detail = "the identity recorded no admin changes; switched back on"
		default:
			continue
		}
		if _, err := s.Actions.RecordAction(ctx, a); err != nil {
			return err
		}
	}
	return nil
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
	// An identity that does not answer holds up no mail of the record's own.
	importErr := s.importIdentityChanges(ctx, now.Add(-securityWindow))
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
		return importErr
	}
	// Mail when a mail server is set, and every channel (E-267).
	var m *cell.Mail
	var secret corev1.Secret
	err = s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		mail, err := cell.ReadMail(secret.Data)
		if err != nil {
			return err
		}
		m = &mail
	}
	channels, err := notify.Read(ctx, s.Kube)
	if err != nil {
		return err
	}
	if m == nil && len(channels) == 0 {
		return importErr // nowhere to tell: tried again until the hour is over
	}
	cfg, err := cell.LoadConfig(ctx, s.Kube)
	if err != nil {
		return err
	}
	var to []string
	if m != nil {
		users, err := s.Identity.ListUsers(ctx)
		if err != nil {
			return err
		}
		for _, u := range users {
			if u.Active && u.Email != "" && slices.Contains(u.Groups, GroupAdmins) {
				to = append(to, u.Email)
			}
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
		subject := fmt.Sprintf("Security: %s (%s)", what, cfg.Domain)
		body := fmt.Sprintf("%s in the cell %s.\n\nWho: %s (%s)\nWhen: %s\nWhat: %s on %s",
			what, cfg.Domain, a.Actor, a.ActorKind, a.StartedAt.UTC().Format(time.RFC3339), a.Action, strings.Join(a.Targets, ", "))
		if a.Detail != "" {
			body += "\nDetail: " + a.Detail
		}
		if a.Task != "" {
			body += "\nTask: " + a.Task
		}
		body += fmt.Sprintf("\n\nIf you did not expect this, check the audit log: https://%s/audit\n", cfg.Host("console"))
		// Told before it is recorded (E-82): a record that fails tells
		// again, a mail that fails is tried again.
		var went []string
		if len(to) > 0 {
			if err := send(ctx, *m, to, subject, body); err != nil {
				errs = append(errs, fmt.Errorf("action %d: %w", a.ID, err))
				continue
			}
			went = append(went, fmt.Sprintf("mailed %d admins", len(to)))
		}
		sent, chErr := notify.All(ctx, channels, subject, body)
		if sent > 0 {
			went = append(went, fmt.Sprintf("sent to %d channels", sent))
		}
		detail := "nobody: no admin has a mail address"
		switch {
		case len(went) == 0 && chErr != nil:
			// Nothing went out: tried again, the channels that failed too.
			errs = append(errs, fmt.Errorf("action %d: %w", a.ID, chErr))
			continue
		case len(went) > 0:
			detail = strings.Join(went, ", ") + ": " + what
		}
		if chErr != nil {
			// Once it went out, a channel that failed is said, not tried again.
			detail += "; " + chErr.Error()
		}
		at := now
		if _, err := s.Actions.RecordAction(ctx, store.Action{Key: warnKey(a.ID), ActorKind: store.ByOperator, Actor: operator,
			Action: "warnAdmins", Targets: a.Targets, Detail: detail, Outcome: store.Succeeded, StartedAt: at, EndedAt: &at}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, importErr)...)
}
