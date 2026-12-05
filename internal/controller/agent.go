package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// AgentIdentity sets up an agent's account; implemented by
// *keycloak.Client.
type AgentIdentity interface {
	EnsureServiceAccount(ctx context.Context, username string, groups ...string) error
	CreateAppPassword(ctx context.Context, username string) (string, error)
	RevokeAppPasswords(ctx context.Context, username string) error
	RemoveServiceAccount(ctx context.Context, username string) error
}

// AgentReconciler runs each Agent (E-97): its account in the identity
// (cell-agent-<name>.<uid>, a service account in the agents' group, so the
// API gives it the agent role), its credentials as Secret cell-agent-<name> (its password and its
// key to the model gateway, made once) and Deployment cell-agent-<name>.
// Both belong to the Agent and go with it. The agent has no rights in the
// cluster: it works through the API alone, which checks each of its calls
// against the Agent.
type AgentReconciler struct {
	client.Client
	// Reader reads Agents past the cache when it fails tasks.
	Reader   client.Reader
	Identity AgentIdentity
	// Image is the platform image, which holds the agent.
	Image string
}

func (r *AgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cellv1.Agent{}).
		Owns(&corev1.Secret{}).
		Owns(&appsv1.Deployment{}).
		Complete(r)
}

// agentFinalizer deletes a deleted Agent's account, and with it every
// password and token it holds, before the Agent is gone.
var agentFinalizer = cellv1.GroupVersion.Group + "/agent"

func (r *AgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a := &cellv1.Agent{}
	if err := r.Get(ctx, req.NamespacedName, a); err != nil {
		if apierrors.IsNotFound(err) {
			// Gone: what its agent was working on fails. An error comes
			// back through the queue.
			return ctrl.Result{}, failTasks(ctx, r.Client, apiReader(r.Reader, r), req.Name)
		}
		return ctrl.Result{}, err
	}
	name := cell.AgentPrefix + a.Name
	account := cell.AgentAccount(a.Name, string(a.UID))
	orig := a.DeepCopy()
	if !a.DeletionTimestamp.IsZero() {
		if !controllerutil.RemoveFinalizer(a, agentFinalizer) {
			return ctrl.Result{}, nil
		}
		if err := failTasks(ctx, r.Client, apiReader(r.Reader, r), a.Name); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Identity.RemoveServiceAccount(ctx, account); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, a, client.MergeFrom(orig)))
	}
	// What an earlier Agent of the name, lost without its finalizer, was
	// working on fails, and so does a task addressed to this one that it no
	// longer takes.
	// ponytail: lists every task on each reconcile; select by agent if a cell keeps many.
	if err := failTasks(ctx, r.Client, apiReader(r.Reader, r), a.Name); err != nil {
		return ctrl.Result{}, err
	}
	if controllerutil.AddFinalizer(a, agentFinalizer) {
		if err := r.Patch(ctx, a, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.Identity.EnsureServiceAccount(ctx, account, cell.AgentGroup); err != nil {
		return ctrl.Result{}, err
	}
	owner := *metav1.NewControllerRef(a, cellv1.GroupVersion.WithKind("Agent"))
	s := &corev1.Secret{}
	err := r.Get(ctx, system(name), s)
	switch {
	case apierrors.IsNotFound(err):
		// Whoever held the account's last credentials (a removed Secret)
		// loses them.
		if err := r.Identity.RevokeAppPasswords(ctx, account); err != nil {
			return ctrl.Result{}, err
		}
		password, err := r.Identity.CreateAppPassword(ctx, account)
		if err != nil {
			return ctrl.Result{}, err
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return ctrl.Result{}, err
		}
		s = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: name, OwnerReferences: []metav1.OwnerReference{owner}},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"username": []byte(account), "password": []byte(password), cell.AgentModelKey: []byte(hex.EncodeToString(key))},
		}
		if err := r.Create(ctx, s); err != nil {
			return ctrl.Result{}, err
		}
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(s, a):
		// Left by an Agent of the same name deleted a moment ago (the
		// garbage collector removes it), or no agent's at all.
		return ctrl.Result{}, fmt.Errorf("secret %s/%s is not agent %s's", cell.SystemNamespace, name, a.Name)
	case string(s.Data["username"]) != account:
		// Credentials of another account, which only a hand edit makes: no
		// release made agent accounts without the UID. The API refuses them;
		// the operator may not delete Secrets here, so it says what to do.
		return ctrl.Result{}, fmt.Errorf("secret %s/%s holds the credentials of %q, not of %s: delete it for new ones", cell.SystemNamespace, name, s.Data["username"], account)
	}
	_, err = serverApply(ctx, r.Client, agentDeployment(name, r.Image, a.Spec.Paused, owner, string(s.UID)))
	return ctrl.Result{}, err
}

// holder names the agent whose work task is: the account that claimed
// it (E-99) or, while nobody has, the agent a caller addressed it to
// (E-145), which names no account, so no UID.
func holder(t *cellv1.Task) (name, uid string, ok bool) {
	if name, uid, ok := cell.AgentOf(t.Status.Assignee); ok {
		return name, uid, true
	}
	return t.Spec.Agent, "", t.Status.Assignee == "" && t.Spec.Agent != ""
}

// held tells whether task is an agent's open work: running, waiting for a
// person's reply, pending with a reply for that agent (E-99), or new and
// addressed to it (E-145).
func held(t *cellv1.Task) bool {
	_, _, ok := holder(t)
	switch t.Status.Phase {
	case "", cellv1.RunRunning, cellv1.RunPending, cellv1.RunWaitingForInput:
		return ok
	}
	return false
}

// AgentTaskReconciler fails each task that becomes the open work of an
// Agent that is gone, being deleted or made again, as a claim, a reply or
// an addressed task that raced the deletion; AgentReconciler fails those
// already open.
type AgentTaskReconciler struct {
	client.Client
	// Reader reads Agents past the cache: one made a moment ago may not be
	// in it yet.
	Reader client.Reader
}

func (r *AgentTaskReconciler) SetupWithManager(mgr ctrl.Manager) error {
	agents := func(o client.Object) bool { return held(o.(*cellv1.Task)) }
	claimed := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return agents(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, n := e.ObjectOld.(*cellv1.Task), e.ObjectNew.(*cellv1.Task)
			return agents(n) && (o.Status.Phase != n.Status.Phase || o.Status.Assignee != n.Status.Assignee)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).Named("agent-tasks").
		For(&cellv1.Task{}, builder.WithPredicates(claimed)).Complete(r)
}

func (r *AgentTaskReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, failTask(ctx, r.Client, apiReader(r.Reader, r), req.NamespacedName)
}

// failTasks fails the open tasks of Agent name's accounts that failTask
// fails.
func failTasks(ctx context.Context, c client.Client, agents client.Reader, name string) error {
	var tasks cellv1.TaskList
	if err := c.List(ctx, &tasks); err != nil {
		return err
	}
	for _, t := range tasks.Items {
		if n, _, ok := holder(&t); ok && n == name && held(&t) {
			if err := failTask(ctx, c, agents, client.ObjectKeyFromObject(&t)); err != nil {
				return err
			}
		}
	}
	return nil
}

// failTask fails an open task whose agent can never finish it: the Agent
// of its account is gone, being deleted or made again (another UID), so the
// API refuses the account; or the Agent it is addressed to is gone or being
// deleted or no longer takes such tasks, so nobody may claim it. The admin
// or the calling agent sees why and can ask again. agents reads the Agent.
func failTask(ctx context.Context, c client.Client, agents client.Reader, key client.ObjectKey) error {
	// Update checks the task's version: one its agent finished meanwhile
	// is read again and stays as it is.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var t cellv1.Task
		if err := c.Get(ctx, key, &t); err != nil {
			return client.IgnoreNotFound(err)
		}
		name, uid, _ := holder(&t)
		if !held(&t) {
			return nil
		}
		var a cellv1.Agent
		err := agents.Get(ctx, client.ObjectKey{Name: name}, &a)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		// An addressed task goes to whichever Agent has the name, while it
		// takes such tasks; a claimed one stays with its account.
		ok := err == nil && a.DeletionTimestamp.IsZero()
		if uid == "" {
			ok = ok && a.Spec.Takes(t.Spec.Kind, t.Spec.App)
		} else {
			ok = ok && string(a.UID) == uid
		}
		if ok {
			return nil
		}
		now := metav1.Now()
		t.Status.Phase, t.Status.FinishedAt = cellv1.RunFailed, &now
		t.Status.Result = fmt.Sprintf("interrupted: agent %s was deleted, made again or narrowed before it finished this; ask again", name)
		t.Status.Answer = nil
		return c.Status().Update(ctx, &t)
	})
}

// agentDeployment runs an agent with its credentials and nothing else: no
// service account token, no writable file system. New credentials (another
// Secret) restart it: the old ones no longer log in.
func agentDeployment(name, image string, paused bool, owner metav1.OwnerReference, credentials string) *appsv1.Deployment {
	replicas := int32(1)
	if paused {
		replicas = 0
	}
	labels := map[string]string{"app.kubernetes.io/name": name}
	secret := func(env, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}}}
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: name, Labels: labels, OwnerReferences: []metav1.OwnerReference{owner}},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// One agent works on a task at a time: never two of them.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{cellv1.GroupVersion.Group + "/credentials": credentials}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr(false),
					// The platform image is built on the first machine, for its architecture.
					NodeSelector: map[string]string{"node-role.kubernetes.io/control-plane": "true"},
					Containers: []corev1.Container{{
						Name: "agent", Image: image, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"/agent"},
						// The key to the model gateway is a Bearer token, as
						// every app sends its key (E-81); the provider's key
						// stays in the gateway.
						Env: []corev1.EnvVar{secret("CELL_AGENT_USERNAME", "username"), secret("CELL_AGENT_PASSWORD", "password"), secret("CELL_MODELS_KEY", cell.AgentModelKey)},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							// A task holds its files while it runs (E-209), up
							// to 40 MiB at a model call.
							// ponytail: 512Mi fits about ten such tasks at once.
							Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
}

// askAgent hands an app that needs attention to the ops agent: one
// diagnose task per cause, each with its own identity. Causes are a
// failed restore that holds the app and a failed change (unless the task
// that proposed the change follows it, E-109), and failed health checks
// for longer than the manifest allows (the same, when they failed already
// as such a change ended).
func (r *AppReconciler) askAgent(ctx context.Context, app *cellv1.App, act activity) error {
	// A copy that fails shows what its original's data does (E-318): a
	// result to read, nothing for an agent to repair.
	if app.Status.Phase != cellv1.PhaseNeedsAttention || app.Spec.CopyOf != nil {
		return nil
	}
	var seen []string
	for _, c := range app.Status.Conditions {
		if c.Status == metav1.ConditionFalse {
			seen = append(seen, fmt.Sprintf("%s=False (%s): %s", c.Type, c.Reason, c.Message))
		}
	}
	open := func(cause, warned string) error {
		return openDiagnose(ctx, r, app.Name, cause, strings.Join(seen, "\n"), warned)
	}
	if act.reason != "" {
		// The app is stopped: nothing else to ask about. A restore a task's
		// change ran is that task's, as long as it follows the change.
		if act.brokenFollowed {
			return nil
		}
		return open(act.reason, act.brokenWarned)
	}
	if act.failedChange != "" && !act.followed {
		if err := open(act.failedChange, act.failedWarned); err != nil {
			return err
		}
	}
	if since, long := r.unhealthyTooLong(app); long {
		// The ops agent took this outage up already from a warning of the
		// app's containers (a loop, a kill) that joined its task during it
		// or in the 2 minutes before it showed (the health checker looks
		// once a minute, the app's own check may see the failure later):
		// that task covers it (E-260).
		var tasks cellv1.TaskList
		if err := r.List(ctx, &tasks); err != nil {
			return err
		}
		for _, t := range tasks.Items {
			at, err := time.Parse(time.RFC3339, t.Annotations[WarningAtAnnotation])
			if t.Spec.Kind == "diagnose" && t.Spec.App == app.Name && err == nil && !at.Before(since.Add(-2*time.Minute)) {
				return nil
			}
		}
		// Health that failed already when a task's change failed is that
		// change's (E-109); one that failed only later is a new incident.
		warned := ""
		if cr := act.failedTask; cr != nil && !since.After(cr.Status.FinishedAt.Time) {
			if followed(cr) {
				return nil
			}
			warned = warnedFor(cr)
		}
		return open(healthCause(since), warned)
	}
	return nil
}

// healthCause is the cause of an app whose health fails since then; it
// names the outage's diagnose task, also when a warning opens it (E-260).
func healthCause(since time.Time) string {
	return "health checks fail since " + since.UTC().Format(time.RFC3339)
}

// openDiagnose opens one diagnose task per app and cause; detail follows
// the cause in the task's input. warned marks a task IT was already warned
// of, so it mails nobody.
func openDiagnose(ctx context.Context, c client.Client, app, cause, detail, warned string) error {
	return createTask(ctx, c, diagnoseTask(app, cause, detail, warned))
}

// diagnoseTask is the diagnose task of app and cause, named after both.
func diagnoseTask(app, cause, detail, warned string) *cellv1.Task {
	id := fnv.New32a()
	_, _ = id.Write([]byte(cause))
	return newDiagnose(fmt.Sprintf("%s-diagnose-%08x", app, id.Sum32()), app, cause, detail, warned)
}

// createDiagnose creates the diagnose task name unless it exists; without
// an app it is about the cell.
func createDiagnose(ctx context.Context, c client.Client, name, app, cause, detail, warned string) error {
	return createTask(ctx, c, newDiagnose(name, app, cause, detail, warned))
}

func newDiagnose(name, app, cause, detail, warned string) *cellv1.Task {
	task := &cellv1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cellv1.TaskSpec{Kind: "diagnose", App: app, Input: "Cause: " + cause + "\n\n" + detail,
			Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}},
	}
	metav1.SetMetaDataAnnotation(&task.ObjectMeta, cellv1.AnnotationAssistant, "false")
	if warned != "" {
		task.Annotations[WarnedAnnotation] = warned
	}
	return task
}

// createTask creates task unless one of its name exists.
func createTask(ctx context.Context, c client.Client, task *cellv1.Task) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(task), &cellv1.Task{}); !apierrors.IsNotFound(err) {
		return err
	}
	if err := c.Create(ctx, task); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}
