package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The task that proposed a change follows it (E-109): the operator tells
// it how the change ended and how its watch went, as a reply from the
// platform, and the task's agent goes on in its conversation.
const (
	followTask     = "Task"
	followDiagnose = "Diagnose"
	// followDeploy: a deploy recorded the change and tells its person how
	// it went (E-197); nobody else hears of it.
	followDeploy = "Deploy"
	// operatorName is who the platform's news is by.
	operatorName = "cell-operator"
	// followWait is how often the operator looks again while the task's
	// agent is at work or a reply waits for it.
	followWait = 30 * time.Second
	// maxNews is the most of the news a reply holds, in bytes.
	maxNews = 8192
)

// news is what the task that proposed cr hears: how the change ended,
// each check that failed or stayed inconclusive, and, for a change that
// succeeded, whether its watch goes on or is over. A check that passes on
// the way says nothing new.
func news(cr *cellv1.ChangeRequest) string {
	action := cr.Spec.Action
	if action == "" {
		action = actionUpdate
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Your change %s (%s of %s) ended: %s (%s).", cr.Name, action, cr.Spec.App, cr.Status.Phase, cr.Status.Message)
	watched, over := false, true
	for i, c := range cr.Spec.Checks {
		watched = watched || checkSpan(c) > verifyWindow
		if i >= len(cr.Status.Checks) {
			over = false
			continue
		}
		switch res := cr.Status.Checks[i]; res.State {
		case checkFailed, checkInconclusive:
			fmt.Fprintf(&b, "\nCheck %s %s: %s", describe(c), strings.ToLower(res.State), res.Message)
		// ponytail: a watch that a later change ended reads as going on;
		// the later change has its own news
		case "", checkEnded:
			over = false
		}
	}
	switch {
	case cr.Status.Phase != cellv1.RunSucceeded || len(cr.Spec.Checks) == 0:
	case cr.Status.CheckedFrom == nil:
		// A change that changed nothing ends before its checks start.
		b.WriteString("\nIts checks did not run, so nothing is watched.")
	case watched:
		if over {
			b.WriteString("\nIts watch is over: every check is decided.")
		} else {
			b.WriteString("\nIts watch goes on: you hear again when a check fails or the watch is over.")
		}
	}
	b.WriteString("\nRead the change (getChange), decide whether it did what you proposed it for, and answer with a receipt for it.")
	s := b.String()
	if len(s) > maxNews {
		s = strings.ToValidUTF8(s[:maxNews], "")
	}
	return s
}

// followed says whether the one who proposed cr hears how it went: its
// task (E-109) or its deploy (E-197). Diagnose tasks leave it alone.
func followed(cr *cellv1.ChangeRequest) bool {
	return cr.Status.FollowedBy == followTask || cr.Status.FollowedBy == followDeploy
}

// tellRejected wakes the task that proposed cr, which a person rejected, once
// (E-178): the rejection comes as that person's reply, with an admin's reason
// if they gave one, when the task's agent is done with what it does now. A task
// that cannot go on (gone, stopped, full, its agent gone) does not hear it.
func (r *ChangeReconciler) tellRejected(ctx context.Context, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	action := cr.Spec.Action
	if action == "" {
		action = actionUpdate
	}
	plain := fmt.Sprintf("Rejected your change %s (%s of %s).", cr.Name, action, cr.Spec.App)
	text := plain
	// Only admins may reply to tasks: a manager (a decider with a scope,
	// E-119) wakes the task, but their reason stays on the change.
	if reason := cr.Spec.Approval.Reason; reason != "" && cr.Spec.Approval.Scope == nil {
		text = strings.TrimSuffix(text, ".") + ": " + reason
	}
	told := cell.NewsID(text)
	if cr.Status.Told == told {
		return ctrl.Result{}, nil
	}
	var t cellv1.Task
	err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.Task}, &t)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	// Nor does a private task hear anyone's words but its requester's
	// (E-235): the reason stays on the change.
	own := cr.Spec.Approval.ByID != "" && cr.Spec.Approval.ByID == t.Spec.Requester.ID
	if err == nil && t.IsPrivate() && !own {
		text = plain
	}
	why := ""
	switch rep := t.Status.Reply; {
	case err != nil || !t.DeletionTimestamp.IsZero():
		why = "task " + cr.Spec.Task + " is gone"
	case rep != nil && rep.By == cr.Spec.Approval.By && rep.Text == text:
		// The task heard it before the change recorded that.
	case t.Status.Phase == "" || t.Status.Phase == cellv1.RunPending || t.Status.Phase == cellv1.RunRunning || t.Status.Approving(r.now()):
		// A reply that waits for the agent is never replaced, nor a
		// person's approval that runs (E-202).
		return ctrl.Result{RequeueAfter: followWait}, nil
	case t.Status.Stopped != nil:
		why = "task " + t.Name + " was stopped"
	default:
		// As a person's reply, also to a task that asked a person.
		if why, err = cell.CannotGoOn(ctx, r, &t); err != nil {
			return ctrl.Result{}, err
		}
		if why == "" {
			t.Status.EndRun()
			t.Status.Phase, t.Status.FinishedAt = cellv1.RunPending, nil
			t.Status.Reply = &cellv1.TaskReply{By: cr.Spec.Approval.By, At: metav1.NewTime(r.now()), Text: text}
			switch {
			case own: // the requester's own words: a later mark keeps them
				t.Status.Reply.ByID = t.Spec.Requester.ID
			case text == plain: // the platform's news, no one's words
				t.Status.Reply.Via = cellv1.ViaPlatform
			}
			if err := r.Status().Update(ctx, &t); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if why != "" {
		logf.FromContext(ctx).Info("rejection not told", "change", cr.Name, "why", why)
	}
	cr.Status.Told = told
	return ctrl.Result{}, r.Status().Update(ctx, cr)
}

// followUp tells the task that proposed cr its news, once for each news,
// when the task's agent is done with what it does now, and follows it until
// the agent answered with a receipt (status.answered). A task that cannot
// take it (gone, a package task, stopped, waiting for a person's answer,
// full, its agent paused or gone) or that ends without a receipt (failed,
// or asking a person) leaves the change to diagnose tasks, as one no task
// proposed.
func (r *ChangeReconciler) followUp(ctx context.Context, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	text := news(cr)
	told := cell.NewsID(text)
	if cr.Status.Answered == told {
		return ctrl.Result{}, nil
	}
	var t cellv1.Task
	err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.Task}, &t)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	gone := err != nil || !t.DeletionTimestamp.IsZero()
	// The task holds this news until a person replies or the next news.
	rep := t.Status.Reply
	holds := !gone && rep != nil && rep.By == operatorName && rep.Change == cr.Name && rep.Text == text
	paused := false
	if name, _, ok := cell.AgentOf(t.Status.Assignee); !gone && ok {
		var a cellv1.Agent
		if err := r.Get(ctx, client.ObjectKey{Name: name}, &a); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		paused = a.Spec.Paused
	}
	busy := t.Status.Phase == "" || t.Status.Phase == cellv1.RunPending || t.Status.Phase == cellv1.RunRunning || t.Status.Approving(r.now())
	// A deploy's packer may ask its person on the way; the deploy shows the
	// question and the news waits for the answer (E-187).
	deploy := cr.Labels[cellv1.LabelDeploy] != ""
	why, wait, answered := "", time.Duration(0), false
	switch {
	case gone:
		why = "task " + cr.Spec.Task + " is gone"
	case t.Spec.Kind == "package" && t.Labels[cellv1.LabelDeploy] == "":
		// Its agent installs and cannot repair what it installed; a
		// deploy's packer writes the next manifest instead (E-187).
		why = "package task " + t.Name + " hands its app on"
	case t.Status.Received[cr.Name] == told:
		// The API recorded the receipt for this news; a person's reply and
		// the agent's next answer since leave it.
		answered = true
	case holds && t.Status.Phase == cellv1.RunFailed:
		why = "task " + t.Name + " ended without an answer to the news"
	case deploy && t.Status.Phase == cellv1.RunWaitingForInput && t.Status.Stopped == nil:
		return ctrl.Result{RequeueAfter: followWait}, nil
	case holds && t.Status.Phase == cellv1.RunWaitingForInput:
		why = "task " + t.Name + " asked a person instead of answering the news"
	case paused:
		// Its task would wait, and the news with it; another agent may take
		// a diagnose task.
		why = "the agent of task " + t.Name + " is paused"
	case holds:
		wait = followWait
	case busy:
		// A reply that waits for the agent is never replaced.
		return ctrl.Result{RequeueAfter: followWait}, nil
	case t.Status.Stopped != nil:
		why = "task " + t.Name + " was stopped"
	case t.Status.Phase == cellv1.RunWaitingForInput:
		why = "task " + t.Name + " waits for a person's answer"
	default:
		// Also the news again when a person's reply took its place before
		// the agent answered it.
		if why, err = cell.CannotGoOn(ctx, r, &t); err != nil {
			return ctrl.Result{}, err
		}
		if why == "" {
			t.Status.EndRun()
			t.Status.Phase, t.Status.FinishedAt = cellv1.RunPending, nil
			t.Status.Reply = &cellv1.TaskReply{By: operatorName, At: metav1.NewTime(r.now()), Text: text, Change: cr.Name}
			if err := r.Status().Update(ctx, &t); err != nil {
				return ctrl.Result{}, err
			}
			wait = followWait
		}
	}
	if why != "" && deploy {
		// The deploy tells its person, who decides what comes next (E-197).
		logf.FromContext(ctx).Info("change goes back to its deploy", "change", cr.Name, "why", why)
		cr.Status.FollowedBy = followDeploy
	} else if why != "" {
		logf.FromContext(ctx).Info("change goes to diagnose tasks", "change", cr.Name, "why", why)
		cr.Status.FollowedBy = followDiagnose
		// The tasks come first: a status written without them would not
		// open them again. A failed update is the app's: askAgent opens it.
		switch {
		case cr.Spec.Action == actionRestart && cr.Status.Phase == cellv1.RunFailed:
			// A failed restart changed neither spec nor data, so the app is
			// not marked for it.
			if err := openDiagnose(ctx, r, cr.Spec.App, "change "+cr.Name+": "+cr.Status.Message, cr.Spec.Reason, warnedFor(cr)); err != nil {
				return ctrl.Result{}, err
			}
		case cr.Status.Phase == cellv1.RunSucceeded:
			for i, res := range cr.Status.Checks {
				if res.State == checkFailed || res.State == checkInconclusive {
					if err := r.diagnoseCheck(ctx, cr, i); err != nil {
						return ctrl.Result{}, err
					}
				}
			}
		}
	} else if cr.Status.Told == told && !answered {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	cr.Status.Told = told
	if answered {
		cr.Status.Answered = told
	}
	return ctrl.Result{RequeueAfter: wait}, r.Status().Update(ctx, cr)
}
