// Package controller contains the App operator: it turns an App (manifest
// plus customer choices) into a running, reachable app with database, login
// and certificate, keeps it running, and removes it while keeping its data.
package controller

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

const (
	finalizer  = "cell.internal/app"
	fieldOwner = "cell-operator"

	condDatabase = "DatabaseReady"
	condLogin    = "LoginReady"
	condWorkload = "WorkloadReady"
	condReady    = "Ready"
	condChange   = "LastChangeSucceeded"
)

var (
	gvkCertificate = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	gvkCluster     = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	gvkHelmRelease = schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}
	gvkHelmRepo    = schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "HelmRepository"}
	gvkOCIRepo     = schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "OCIRepository"}
	gvkMiddleware  = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
	gvkRouteTCP    = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteTCP"}
)

// Identity manages login clients; implemented by *keycloak.Client.
type Identity interface {
	EnsureOIDC(ctx context.Context, o keycloak.OIDC) error
	Delete(ctx context.Context, slug string) error
	// EnsureAccess limits the app to members of groups, or to its owner
	// alone (none of both: everyone).
	EnsureAccess(ctx context.Context, slug string, groups []string, owner string) error
	// ScopeAccess lets the tokens of client carry the app's access role.
	ScopeAccess(ctx context.Context, client, slug string) error
}

type AppReconciler struct {
	client.Client
	// Reader reads past the cache; nil means the client.
	Reader client.Reader
	// loginSynced remembers when each app's login client was last written
	// (app name -> loginSync), so the identity is not written on every
	// reconcile but still heals drift and operator restarts.
	loginSynced sync.Map
	// bucketSynced remembers what each bucket was last ensured with
	// (bucket -> bucketSync), so Garage's admin API is not asked on every
	// reconcile but still heals drift and operator restarts.
	bucketSynced sync.Map
	Identity     Identity
	// Buckets gives apps their buckets; nil means the cell's Garage.
	Buckets Buckets
	// Mail gives apps their own mail logins (E-341); nil on a cell without
	// its own mail server.
	Mail AppMail
	// SystemCAs are the public roots of the operator image (PEM).
	SystemCAs []byte
	// BridgeImage runs the loopback bridge in local (*.localhost) cells.
	BridgeImage string
	// RcloneImage deletes retired database archives (E-269).
	RcloneImage string
	// Probe checks an app's health endpoint; nil means HTTP GET.
	Probe func(ctx context.Context, url, host string) error
	// LookupHost resolves an app's own domain; nil means the system's
	// resolver.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	Now        func() time.Time
}

func (r *AppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	byLabel := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[cellv1.LabelApp]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	watch := func(gvk schema.GroupVersionKind) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		return u
	}
	byApp := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		var name string
		switch t := o.(type) {
		case *cellv1.Backup:
			name = t.Spec.App
		case *cellv1.Restore:
			name = t.Spec.App
		case *cellv1.ChangeRequest:
			name = t.Spec.App
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
	})
	// A new backup target reaches every app at once, not only at its next
	// periodic reconcile.
	allApps := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var apps cellv1.AppList
		if err := mgr.GetClient().List(ctx, &apps); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list apps for the new backup target")
			return nil
		}
		out := make([]reconcile.Request, 0, len(apps.Items))
		for _, a := range apps.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Name: a.Name}})
		}
		return out
	})
	backupTarget := builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetNamespace() == cell.SystemNamespace && o.GetName() == cell.BackupTargetSecret
	}))
	return ctrl.NewControllerManagedBy(mgr).
		For(&cellv1.App{}).
		Watches(&corev1.Secret{}, allApps, backupTarget).
		// A new mail domain moves the apps' mail logins (E-340, E-341).
		Watches(&corev1.ConfigMap{}, allApps, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && o.GetName() == cell.OwnMail
		}))).
		Watches(&cellv1.Backup{}, byApp).
		Watches(&cellv1.Restore{}, byApp).
		Watches(&cellv1.ChangeRequest{}, byApp).
		Watches(&appsv1.Deployment{}, byLabel).
		Watches(&appsv1.Deployment{}, bucketApps(mgr.GetClient()), builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && o.GetName() == bucketBlock
		}))).
		Watches(watch(gvkCluster), byLabel).
		Watches(watch(gvkHelmRelease), byLabel).
		// An app goes on, or its own domain goes live, once a certificate
		// is issued (E-330).
		Watches(watch(gvkCertificate), byLabel).
		Complete(r)
}

func (r *AppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var app cellv1.App
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Before anything else, also while the app is paused or being removed:
	// the app's namespace gets its grants.
	_, err := r.apply(ctx, grants(&app)...)
	hasNamespace := !apierrors.IsNotFound(err)
	gone := !app.DeletionTimestamp.IsZero() && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause)
	if err != nil && hasNamespace && !gone {
		return ctrl.Result{}, err
	}
	if !app.DeletionTimestamp.IsZero() {
		return r.remove(ctx, &app, hasNamespace)
	}
	if controllerutil.AddFinalizer(&app, finalizer) {
		if err := r.Update(ctx, &app); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := app.Status.DeepCopy()
	act, err := r.activity(ctx, &app)
	if err != nil {
		return ctrl.Result{}, err
	}
	if act.paused {
		// A restore owns the app's workloads and data until it is done; the
		// app has to pass its health check again afterwards.
		app.Status.Phase, app.Status.PausedBy, app.Status.WorkloadGeneration = act.phase, act.pausedBy, 0
		r.condition(&app, condReady, false, string(act.phase), act.reason)
		// The next restore waits for the backup credentials and stores to
		// match the target (backupReady), also those an update added (E-67).
		if target, err := appTarget(ctx, r, &app, r.now()); err != nil {
			return ctrl.Result{}, err
		} else if target != nil && app.HasData() && app.Spec.Owner == "" {
			if _, err := r.apply(ctx, backupResources(&app, target)...); err != nil {
				return ctrl.Result{}, err
			}
		}
		// A port the machine took or a change moved closes also while the
		// app waits.
		cfg, err := cell.LoadConfig(ctx, r)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.closeChanged(ctx, &app, cfg); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.updateStatus(ctx, &app, before); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.askAgent(ctx, &app, act)
	}
	app.Status.PausedBy = ""
	if err := r.restoreCopy(ctx, &app); err != nil {
		return ctrl.Result{}, err
	}
	target, err := appTarget(ctx, r, &app, r.now())
	if err != nil {
		return ctrl.Result{}, err
	}
	if app.Spec.Owner != "" {
		// A personal app's data is a trial's: no backups (E-189).
		target = nil
	}
	healthy, msg, err := r.install(ctx, &app, target)
	if err != nil {
		msg = err.Error()
	}
	if cerr := r.keepCopies(ctx, &app); err == nil {
		err = cerr
	}
	r.setPhase(&app, healthy, msg, act)
	app.Status.ObservedGeneration = app.Generation
	// This check started after the restart's new pods rolled out, so it is
	// the health result the restart waits for.
	if healthy && act.restarted != "" {
		app.Status.RestartChecked = act.restarted
	}
	// Records go by the clock whatever the app's health, as barman prunes
	// their base backups; only a new backup waits for a healthy app.
	if serr := r.scheduleBackup(ctx, &app, target, err == nil && healthy); err == nil {
		err = serr
	}
	if uerr := r.updateStatus(ctx, &app, before); uerr != nil {
		return ctrl.Result{}, uerr
	}
	if aerr := r.askAgent(ctx, &app, act); aerr != nil {
		return ctrl.Result{}, aerr
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if healthy {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *AppReconciler) updateStatus(ctx context.Context, app *cellv1.App, before *cellv1.AppStatus) error {
	if equality.Semantic.DeepEqual(before, &app.Status) {
		return nil
	}
	return r.Status().Update(ctx, app)
}

func (r *AppReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// setPhase derives the phase: a running change shows as Updating or
// RollingBack; otherwise Ready when healthy, NeedsAttention when unhealthy
// for longer than the manifest allows or when the last change failed, and
// Installing before the app was ever ready.
func (r *AppReconciler) setPhase(app *cellv1.App, healthy bool, msg string, act activity) {
	if act.failedChange != "" {
		r.condition(app, condChange, false, "ChangeFailed", act.failedChange)
	} else {
		apimeta.RemoveStatusCondition(&app.Status.Conditions, condChange)
	}
	if healthy {
		r.condition(app, condReady, true, "Healthy", "health check passed")
		app.Status.Version = app.Spec.Version
		switch {
		case act.phase != "":
			app.Status.Phase = act.phase
		case act.failedChange != "":
			app.Status.Phase = cellv1.PhaseNeedsAttention
		default:
			app.Status.Phase = cellv1.PhaseReady
		}
		return
	}
	reason := "Unhealthy"
	if strings.HasPrefix(msg, loginProxyPrefix) {
		reason = reasonLoginProxy
	}
	r.condition(app, condReady, false, reason, msg)
	if act.phase != "" {
		app.Status.Phase = act.phase
		return
	}
	_, long := r.unhealthyTooLong(app)
	switch {
	case long, act.failedChange != "":
		app.Status.Phase = cellv1.PhaseNeedsAttention
	case app.Status.Version == "":
		app.Status.Phase = cellv1.PhaseInstalling
	case app.Status.Phase != cellv1.PhaseReady && app.Status.Phase != cellv1.PhaseNeedsAttention:
		app.Status.Phase = cellv1.PhaseReady // back from a change or restore, not unhealthy for long yet
	}
}

// unhealthyTooLong reports since when the app fails its health checks and
// whether that is longer than its manifest allows.
func (r *AppReconciler) unhealthyTooLong(app *cellv1.App) (time.Time, bool) {
	c := apimeta.FindStatusCondition(app.Status.Conditions, condReady)
	if c == nil || c.Status != metav1.ConditionFalse {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, r.now().Sub(c.LastTransitionTime.Time) > healthDeadline(app, app.Generation)
}

const (
	// loginProxyPrefix starts the message of an app that passes its own
	// health check but is not served by the login proxy yet.
	loginProxyPrefix = "login proxy: "
	reasonLoginProxy = "LoginProxyPending"
	// loginProxyGrace is the extra time such an app gets: its login proxy
	// may still be pulled or starting, which is not the app's fault (E-75).
	loginProxyGrace = 10 * time.Minute

	// fluxPrefix starts the message of a Helm app whose chart source or
	// release Flux is not done with for the current spec yet: a Helm
	// action and its wait run before that.
	fluxPrefix        = "Flux: "
	reasonFluxPending = "FluxPending"
)

// healthDeadline is how long the app may fail its health check for the
// given spec generation: the manifest's timeout, plus loginProxyGrace while
// the app passes its own check for that generation and waits only for the
// login proxy.
func healthDeadline(app *cellv1.App, generation int64) time.Duration {
	timeout := time.Duration(app.Spec.Health.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 300 * time.Second
	}
	c := apimeta.FindStatusCondition(app.Status.Conditions, condReady)
	// The condition's own generation, not the status's: setPhase asks
	// before the status records the generation it just checked.
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == reasonLoginProxy && c.ObservedGeneration >= generation {
		timeout += loginProxyGrace
	}
	return timeout
}

func (r *AppReconciler) condition(app *cellv1.App, typ string, ok bool, reason, msg string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: msg,
		ObservedGeneration: app.Generation, LastTransitionTime: metav1.NewTime(r.now()),
	})
}

// install brings every part of the app to its desired state, in order, and
// reports whether the app answers its health check.
func (r *AppReconciler) install(ctx context.Context, app *cellv1.App, target *backupTarget) (bool, string, error) {
	// A changed spec shows its hosts once their routes and certificate are
	// ready: a host whose backend changes keeps its name and address.
	if app.Status.ObservedGeneration != app.Generation {
		app.Status.Hosts, app.Status.Domain, app.Status.FormerDomains = nil, nil, nil
	}
	cfg, err := cell.LoadConfig(ctx, r)
	if err != nil {
		return false, "", err
	}
	ns := Namespace(app.Name)
	host := cfg.Host(app.Spec.Access.Subdomain)
	// A changed port closes before any step of the change can hold it up.
	if err := r.closeChanged(ctx, app, cfg); err != nil {
		return false, "", err
	}
	// A taken host is a state, not an error: the app is checked again like
	// an unhealthy one instead of backing off for minutes.
	extra, wait := extraHosts(app, cfg)
	if wait != "" {
		return false, wait, nil
	}
	// The app's own names are claimed like its hosts once the cell can
	// serve them (E-330).
	names := ownNames(app, cfg)
	if wait, err := r.claimHost(ctx, app, host, extra, names); err != nil || wait != "" {
		return false, wait, err
	}
	cellCA, err := cell.LoadCA(ctx, r, cfg)
	if err != nil {
		return false, "", err
	}
	if app.Spec.Owner != "" {
		// A personal app starts in a namespace of its own, never in one an
		// app of the company or another person left behind (E-189).
		var cur corev1.Namespace
		err := r.Get(ctx, client.ObjectKey{Name: ns}, &cur)
		if err == nil && cur.Annotations[cellv1.AnnotationOwner] != app.Spec.Owner {
			return false, "namespace " + ns + " holds what another app left behind; a personal app starts in a fresh one", nil
		}
		if client.IgnoreNotFound(err) != nil {
			return false, "", err
		}
	}
	if _, err := r.apply(ctx, append([]client.Object{namespaceObj(app, false)}, grants(app)...)...); err != nil {
		return false, "", err
	}
	if _, err := r.apply(ctx, append(network(app), caBundle(app, cellCA, r.SystemCAs))...); err != nil {
		return false, "", err
	}
	live, moved, err := r.ensureDomains(ctx, app, cfg)
	if err != nil {
		return false, "", err
	}
	// The app's address: its own domain once that is served, else the
	// cell's. Apps that build links from it restart once when it moves.
	addr := cmp.Or(live, host)
	if target != nil && app.HasData() {
		if _, err := r.apply(ctx, backupResources(app, target)...); err != nil {
			return false, "", err
		}
	}

	data := map[string]any{
		"app":    map[string]any{"name": app.Name, "version": app.Spec.Version, "digest": versionDigest(app), "namespace": ns},
		"cell":   map[string]any{"domain": cfg.Domain, "caConfigMap": caConfigMap, "address": cfg.PublicAddress},
		"access": map[string]any{"host": addr, "url": "https://" + addr, "cellHost": host, "hosts": hostNames(extra)},
	}
	secrets := map[string]any{}
	for _, name := range app.Spec.Needs.Secrets {
		value, err := r.generated(ctx, app, "secret-"+name)
		if err != nil {
			return false, "", err
		}
		if _, err := r.ensureSecret(ctx, ns, "secret-"+name, corev1.SecretTypeOpaque, map[string]string{"password": value}); err != nil {
			return false, "", err
		}
		secrets[name] = "secret-" + name
	}
	data["secrets"] = secrets
	if len(app.Spec.Needs.Credentials) > 0 {
		version, missing, err := r.ensureCredentials(ctx, app)
		if err != nil || missing != "" {
			return false, "credentials: " + missing, err
		}
		data["credentials"] = map[string]any{"secretName": cell.AppCredentialsSecret, "version": version}
	} else if err := r.dropCopy(ctx, ns, app, cell.AppCredentialsSecret); err != nil {
		// An app that reads no credential keeps no copy; the store keeps
		// the values for a rollback (E-199).
		return false, "", err
	}
	if app.Spec.Needs.Models != "" {
		// The gateway admits the key once the models reconcile has read it.
		if _, err := r.ensureSecret(ctx, ns, cell.AppModelsSecret, corev1.SecretTypeOpaque, map[string]string{cell.AppModelsKey: token()}); err != nil {
			return false, "", err
		}
		data["models"] = map[string]any{"url": cell.ModelsURL, "openaiUrl": cell.ModelsURL + "/v1", "secretName": cell.AppModelsSecret, "model": app.Spec.Needs.Models}
	}
	if app.Spec.Needs.Context {
		// The API reads the key from here at each write (E-239).
		if _, err := r.ensureSecret(ctx, ns, cell.AppContextSecret, corev1.SecretTypeOpaque, map[string]string{cell.AppContextKey: token()}); err != nil {
			return false, "", err
		}
		data["context"] = map[string]any{"url": cell.AppDocumentsURL(app.Name), "secretName": cell.AppContextSecret}
	}
	if app.Spec.Needs.Turn {
		turn, wait, err := r.ensureTurn(ctx, app, cfg)
		if err != nil || wait != "" {
			return false, wait, err
		}
		data["turn"] = turn
	} else if err := r.dropTurn(ctx, ns, app, r); err != nil {
		return false, "", err
	}
	if app.Spec.Needs.Mail {
		mail, wait, err := r.ensureMail(ctx, app)
		if err != nil || wait != "" {
			return false, "mail: " + wait, err
		}
		data["mail"] = mail
	} else if err := r.dropMail(ctx, app); err != nil {
		return false, "", err
	}
	volumes := map[string]any{}
	for _, v := range app.Spec.Needs.Volumes {
		volumes[v.Name] = map[string]any{"claim": v.Name}
	}
	data["volumes"] = volumes

	if app.Postgres() {
		ready, msg, err := r.ensureDatabase(ctx, app, target)
		if err != nil || !ready {
			r.condition(app, condDatabase, false, "Waiting", msg)
			return false, "database: " + msg, err
		}
		r.condition(app, condDatabase, true, "Ready", "")
		data["database"] = map[string]any{
			"host": dbCluster + "-rw." + ns + ".svc.cluster.local", "port": "5432",
			"name": dbName(app), "user": dbName(app), "secretName": dbCredentials, "scheme": "postgresql",
		}
	}
	if db, wait, err := r.ensureMySQL(ctx, app); err != nil || wait != "" {
		r.condition(app, condDatabase, false, "Waiting", wait)
		return false, "database: " + wait, err
	} else if db != nil {
		r.condition(app, condDatabase, true, "Ready", "")
		data["database"] = db
	}
	if ready, msg, err := r.ensureCache(ctx, app); err != nil || !ready {
		return false, "cache: " + msg, err
	}
	if app.Spec.Needs.Cache != nil {
		data["cache"] = map[string]any{"host": cacheName + "." + ns + ".svc.cluster.local", "port": fmt.Sprint(cachePort), "secretName": cacheName}
	}
	if app.Spec.Needs.Bucket {
		origins := []string{"https://" + host}
		if live != "" {
			origins = append(origins, "https://"+live)
		}
		for _, h := range extra {
			if h.Kind != "tcp" {
				origins = append(origins, "https://"+h.FQDN)
			}
		}
		bucket, wait, err := r.ensureBucket(ctx, app, cfg, origins)
		if err != nil || wait != "" {
			return false, "bucket: " + wait, err
		}
		data["bucket"] = bucket
	}
	// After the bucket: the route names it.
	if err := r.publicBucketHost(ctx, &cfg); err != nil {
		return false, "", err
	}

	// Sign-ins return to the domain once it is live: before, nothing has
	// proven the name leads here. Going live rewrites the client before
	// the route serves it (loginCurrent compares the launch address).
	hosts := []string{host}
	if live != "" {
		hosts = append(hosts, live)
	}
	if err := r.ensureLogin(ctx, app, cfg, hosts, addr, data); err != nil {
		r.condition(app, condLogin, false, "Error", err.Error())
		return false, "login: " + err.Error(), err
	}

	ready, msg, err := r.ensureWorkload(ctx, app, cfg, data)
	if err != nil || !ready {
		reason := "Waiting"
		if strings.HasPrefix(msg, fluxPrefix) {
			reason = reasonFluxPending
		}
		r.condition(app, condWorkload, false, reason, msg)
		return false, "workload: " + msg, err
	}
	r.condition(app, condWorkload, true, "Ready", "")
	svc := app.Name
	if app.Spec.Access.Service != "" {
		if svc, err = render(app.Spec.Access.Service, data); err != nil {
			return false, err.Error(), nil
		}
	}
	if err := r.ensurePorts(ctx, app, cfg, svc); err != nil {
		return false, "", err
	}
	if err := ensureACMEAccount(ctx, r.Client, cfg, host); err != nil {
		return false, "", err
	}
	keep := []string{"host-" + app.Spec.Access.Subdomain}
	for _, n := range names {
		keep = append(keep, "domain-"+n)
	}
	var own networkingv1.IngressList
	if err := r.List(ctx, &own, client.InNamespace(ns)); err != nil {
		return false, "", err
	}
	var ownTCP unstructured.UnstructuredList
	ownTCP.SetGroupVersionKind(gvkRouteTCP.GroupVersion().WithKind(gvkRouteTCP.Kind + "List"))
	if err := r.List(ctx, &ownTCP, client.InNamespace(ns)); err != nil && !apimeta.IsNoMatchError(err) {
		return false, "", err
	}
	for i, h := range extra {
		if err := ensureACMEAccount(ctx, r.Client, cfg, h.FQDN); err != nil {
			return false, "", err
		}
		keep = append(keep, "host-"+h.Subdomain)
		// The health check reaches only the web service: a host whose
		// service or TCP port is missing fails the app instead of routing
		// nowhere.
		var s corev1.Service
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: h.Service}, &s); err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Sprintf("host %s: the app has no service %s", h.Name, h.Service), nil
			}
			return false, "", err
		}
		at := slices.IndexFunc(s.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == h.Port && p.Protocol == corev1.ProtocolTCP })
		if at < 0 {
			return false, fmt.Sprintf("host %s: service %s has no TCP port %d", h.Name, h.Service, h.Port), nil
		}
		// Traefik takes the first port of a number, UDP too (TURN serves
		// DTLS on its TLS port): a named port of the app's service is
		// reached by its name. The operator's services hold one port of a
		// number, and the name of the web port moves with it: by number.
		if s.Labels["app.kubernetes.io/managed-by"] != "cell-operator" {
			extra[i].PortName = s.Spec.Ports[at].Name
		}
		// Traefik prefers an HTTPS router of a name to a TCP route of it and
		// picks among routes of a name by rule length, so a host has the
		// app's one route on 443; certificate challenges stay on port 80.
		for _, ing := range own.Items {
			if ing.Name != app.Name && ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != "web" && slices.ContainsFunc(ing.Spec.Rules, func(r networkingv1.IngressRule) bool { return r.Host == h.FQDN }) {
				return false, fmt.Sprintf("host %s: ingress %s of the app serves %s over HTTPS", h.Name, ing.Name, h.FQDN), nil
			}
		}
		for _, rt := range ownTCP.Items {
			if rt.GetName() != hostRoutes && matchesSNI(rt, h.FQDN) {
				return false, fmt.Sprintf("host %s: TCP route %s of the app serves %s", h.Name, rt.GetName(), h.FQDN), nil
			}
		}
	}
	objs := ingress(app, host, svc, extra, live)
	if len(moved) > 0 {
		objs = append(objs, movedRoute(app, svc, moved, addr, live != "")...)
	} else {
		for _, o := range []client.Object{&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: movedRoutes}}, obj(gvkMiddleware, ns, movedRoutes)} {
			if err := r.deleteOwn(ctx, o); err != nil {
				return false, "", err
			}
		}
	}
	if app.Spec.Access.Auth.Mode == "proxy" {
		objs = append(objs, loginProxyObjects(app, host, live, cfg.Host("auth"))...)
	}
	published, err := r.apply(ctx, objs...)
	if err != nil {
		return false, "", err
	}
	if findKind(published, "IngressRouteTCP") == nil {
		// The last tcp host went: its route goes.
		if err := r.deleteOwn(ctx, obj(gvkRouteTCP, ns, hostRoutes)); err != nil {
			return false, "", err
		}
	}
	// The routes left any earlier host: let it go.
	if err := r.release(ctx, hostLabel, app.Name, keep...); err != nil {
		return false, "", err
	}
	app.Status.URL = "https://" + addr
	if ok, msg, err := readyCondition(findKind(published, "Certificate")); err != nil || !ok {
		return false, "certificate: " + msg, err
	}
	app.Status.Hosts = hostStates(extra)

	path := app.Spec.Health.Path
	if path == "" {
		path = "/"
	}
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", svc, ns, app.Spec.Access.Port, path)
	if err := r.probe(ctx, url, host); err != nil {
		return false, "health check: " + err.Error(), nil
	}
	app.Status.MCPEndpoint = ""
	if app.Spec.MCP != nil {
		app.Status.MCPEndpoint = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", svc, ns, app.Spec.Access.Port, app.Spec.MCP.Path)
	}
	if app.Spec.Access.Auth.Mode == "proxy" {
		var d appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findKind(published, "Deployment").Object, &d); err != nil {
			return false, "", err
		}
		if !rolledOut(&d) {
			return false, loginProxyPrefix + "starting", nil
		}
	}
	return true, "", nil
}

// ensureDatabase creates the app's database cluster once. Afterwards only
// what the platform adds later is patched in: WAL archiving once the cell
// has a backup target, the managed owner role, and waking it up after the
// app was removed. A restored cluster keeps its recovery bootstrap.
func (r *AppReconciler) ensureDatabase(ctx context.Context, app *cellv1.App, target *backupTarget) (bool, string, error) {
	ns := Namespace(app.Name)
	if _, err := r.ensureSecret(ctx, ns, dbCredentials, corev1.SecretTypeBasicAuth,
		map[string]string{"username": dbName(app), "password": token()}); err != nil {
		return false, "", err
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(gvkCluster)
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: dbCluster}, cluster)
	if apierrors.IsNotFound(err) {
		archive := ""
		if target != nil && app.Backed() {
			archive = newServerName(r.now())
		}
		if err := r.Create(ctx, database(app, archive)); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, "", err
		}
		return false, "creating the database", nil
	}
	if err != nil {
		return false, "", err
	}
	patch := map[string]any{}
	if _, hibernated := cluster.GetAnnotations()[hibernateKey]; hibernated {
		patch["metadata"] = map[string]any{"annotations": map[string]any{hibernateKey: nil}}
	}
	spec := map[string]any{}
	if target != nil && app.Backed() && serverName(cluster) == "" {
		spec["plugins"] = []any{archiverPlugin(newServerName(r.now()))}
	}
	if roles, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "managed", "roles"); len(roles) == 0 {
		spec["managed"] = map[string]any{"roles": []any{ownerRole(app)}}
	}
	if cur, _, _ := unstructured.NestedString(cluster.Object, "spec", "imageName"); PostgresImage != "" && cur != PostgresImage {
		spec["imageName"] = PostgresImage
	}
	if len(spec) > 0 {
		patch["spec"] = spec
	}
	if len(patch) > 0 {
		raw, err := json.Marshal(patch)
		if err != nil {
			return false, "", err
		}
		if err := r.Patch(ctx, cluster, client.RawPatch(types.MergePatchType, raw)); err != nil {
			return false, "", err
		}
	}
	return readyCondition(cluster)
}

// ensureCache runs the app's cache until it answers, or removes one the app
// no longer needs (its password stays, like generated secrets).
func (r *AppReconciler) ensureCache(ctx context.Context, app *cellv1.App) (bool, string, error) {
	ns := Namespace(app.Name)
	if app.Spec.Needs.Cache == nil {
		// Each pass deletes both, so nothing is left whatever went wrong
		// before. ponytail: two deletes per pass that mostly find nothing.
		key := metav1.ObjectMeta{Namespace: ns, Name: cacheName}
		for _, o := range []client.Object{&corev1.Service{ObjectMeta: key}, &appsv1.Deployment{ObjectMeta: key}} {
			if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
				return false, "", err
			}
		}
		return true, "", nil
	}
	if _, err := r.ensureSecret(ctx, ns, cacheName, corev1.SecretTypeOpaque, map[string]string{"password": token()}); err != nil {
		return false, "", err
	}
	applied, err := r.apply(ctx, cacheWorkload(app)...)
	if err != nil {
		return false, "", err
	}
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findKind(applied, "Deployment").Object, &d); err != nil {
		return false, "", err
	}
	if !rolledOut(&d) {
		return false, "starting", nil
	}
	return true, "", nil
}

// rolledOut reports whether every pod of d runs its current template and is
// available, with no pod of an older one left.
func rolledOut(d *appsv1.Deployment) bool {
	s := d.Status
	return s.ObservedGeneration >= d.Generation && s.UpdatedReplicas >= 1 && s.AvailableReplicas >= s.UpdatedReplicas && s.Replicas <= s.UpdatedReplicas
}

// ensureLogin registers the app with the identity once per spec generation.
// hosts are the names people sign in at, the cell's first; launch is the
// app's address.
func (r *AppReconciler) ensureLogin(ctx context.Context, app *cellv1.App, cfg cell.Config, hosts []string, launch string, data map[string]any) error {
	ns := Namespace(app.Name)
	authURL := "https://" + cfg.Host("auth")
	issuer := keycloak.Issuer(authURL)
	mode := app.Spec.Access.Auth.Mode
	switch mode {
	case "oidc":
		idKey, secretKey, err := secretKeyNames(app)
		if err != nil {
			return err
		}
		creds, err := r.ensureSecret(ctx, ns, oidcSecret, corev1.SecretTypeOpaque,
			map[string]string{idKey: app.Name, secretKey: token()})
		if err != nil {
			return err
		}
		clientID, clientSecret := string(creds[idKey]), string(creds[secretKey])
		if clientID == "" || clientSecret == "" {
			return fmt.Errorf("secret %s/%s lacks keys %s and %s", ns, oidcSecret, idKey, secretKey)
		}
		authorize, tokenURL, userinfo := keycloak.Endpoints(issuer)
		data["auth"] = map[string]any{
			"issuer": issuer, "discoveryUrl": issuer + "/.well-known/openid-configuration",
			"authorizeUrl": authorize, "tokenUrl": tokenURL, "userinfoUrl": userinfo,
			"clientId": clientID, "secretName": oidcSecret,
		}
		clients := map[string]any{}
		for _, c := range app.Spec.Access.Clients {
			clients[c.Name] = map[string]any{"clientId": nativeClient(app, c.Name)}
		}
		data["clients"] = clients
		if r.loginCurrent(app, launch) {
			return nil
		}
		var redirects []string
		for _, h := range hosts {
			for _, p := range app.Spec.Access.Auth.RedirectPaths {
				redirects = append(redirects, "https://"+h+p)
			}
		}
		if err := r.Identity.EnsureOIDC(ctx, keycloak.OIDC{
			Slug: app.Name, Title: app.Spec.Title, LaunchURL: "https://" + launch, Origins: origins(hosts),
			ClientSecret: clientSecret, RedirectURIs: redirects,
		}); err != nil {
			return err
		}
		// The app's own clients on people's devices (E-331): public, their
		// tokens for the app; each restricted to the app's groups at once.
		for _, c := range app.Spec.Access.Clients {
			id := nativeClient(app, c.Name)
			if err := r.Identity.EnsureOIDC(ctx, keycloak.OIDC{
				Slug: id, Title: cmp.Or(app.Spec.Title, app.Name) + " (" + c.Name + ")",
				Public: true, RedirectURIs: clientRedirects(c, hosts), Audience: app.Name,
			}); err != nil {
				return err
			}
			if err := r.Identity.EnsureAccess(ctx, id, app.Spec.Access.Groups, app.Spec.Owner); err != nil {
				return fmt.Errorf("access groups of client %s: %w", c.Name, err)
			}
		}
	case "proxy":
		creds, err := r.ensureSecret(ctx, ns, loginProxy, corev1.SecretTypeOpaque,
			map[string]string{"client-secret": token(), "cookie-secret": token()[:32]})
		if err != nil {
			return err
		}
		if r.loginCurrent(app, launch) {
			return nil
		}
		var redirects []string
		for _, h := range hosts {
			redirects = append(redirects, "https://"+h+"/oauth2/callback")
		}
		if err := r.Identity.EnsureOIDC(ctx, keycloak.OIDC{
			Slug: app.Name, Title: app.Spec.Title, LaunchURL: "https://" + launch, Origins: origins(hosts),
			ClientSecret: string(creds["client-secret"]), RedirectURIs: redirects,
		}); err != nil {
			return err
		}
	}
	if mode != "none" {
		if err := r.Identity.EnsureAccess(ctx, app.Name, app.Spec.Access.Groups, app.Spec.Owner); err != nil {
			return fmt.Errorf("access groups: %w", err)
		}
		// The gateway opens a restricted app's tools by the access role in
		// the person's token.
		if app.Spec.MCP != nil && (len(app.Spec.Access.Groups) > 0 || app.Spec.Owner != "") {
			if err := r.Identity.ScopeAccess(ctx, GatewayClient, app.Name); err != nil {
				return fmt.Errorf("gateway access: %w", err)
			}
		}
	}
	// Clients the app no longer declares go.
	var own []cellv1.ClientStatus
	for _, c := range app.Spec.Access.Clients {
		own = append(own, cellv1.ClientStatus{Name: c.Name, ClientID: nativeClient(app, c.Name), Issuer: issuer})
	}
	for _, c := range app.Status.Clients {
		if !slices.ContainsFunc(own, func(o cellv1.ClientStatus) bool { return o.ClientID == c.ClientID }) {
			if err := r.Identity.Delete(ctx, c.ClientID); err != nil {
				return fmt.Errorf("client %s: %w", c.Name, err)
			}
		}
	}
	app.Status.Clients = own
	r.loginSynced.Store(app.Name, loginSync{generation: app.Generation, launch: launch, at: r.now()})
	r.condition(app, condLogin, true, "Ready", mode)
	return nil
}

// secretKeyNames returns the key names of the OIDC client secret. Equal
// names would store the client secret as the (public) client ID.
func secretKeyNames(app *cellv1.App) (id, secret string, err error) {
	id, secret = app.Spec.Access.Auth.SecretKeys.ClientID, app.Spec.Access.Auth.SecretKeys.ClientSecret
	if id == "" {
		id = "clientId"
	}
	if secret == "" {
		secret = "clientSecret"
	}
	if id == secret {
		return "", "", fmt.Errorf("access.auth.secretKeys: clientId and clientSecret are both %q", id)
	}
	return id, secret, nil
}

type loginSync struct {
	generation int64
	// launch is the address the client was written with: the app's own
	// domain going live rewrites it.
	launch string
	at     time.Time
}

// origins are the https addresses of hosts.
func origins(hosts []string) []string {
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = "https://" + h
	}
	return out
}

// loginResync is how often a login client is rewritten without spec changes.
const loginResync = 10 * time.Minute

func (r *AppReconciler) loginCurrent(app *cellv1.App, launch string) bool {
	v, ok := r.loginSynced.Load(app.Name)
	if !ok {
		return false
	}
	s := v.(loginSync)
	return s.generation == app.Generation && s.launch == launch && r.now().Sub(s.at) < loginResync
}

func (r *AppReconciler) ensureWorkload(ctx context.Context, app *cellv1.App, cfg cell.Config, data map[string]any) (bool, string, error) {
	src := app.Spec.Source
	credentials := ""
	if c, ok := data["credentials"].(map[string]any); ok {
		credentials, _ = c["version"].(string)
	}
	if src.Image != nil {
		img, err := render(*src.Image, data)
		if err != nil {
			return false, err.Error(), nil
		}
		bridge := ""
		if cell.InDomain(cfg.Domain, "localhost") {
			bridge = r.BridgeImage
		}
		routed, err := r.routedPorts(ctx, app)
		if err != nil {
			return false, "", err
		}
		applied, err := r.apply(ctx, imageWorkload(app, img, bridge, credentials, routed)...)
		if err != nil {
			return false, "", err
		}
		app.Status.WorkloadGeneration = app.Generation
		var d appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findKind(applied, "Deployment").Object, &d); err != nil {
			return false, "", err
		}
		if s := d.Status; !rolledOut(&d) {
			return false, fmt.Sprintf("deployment rolling out: %d updated, %d available", s.UpdatedReplicas, s.AvailableReplicas), nil
		}
		return true, "", nil
	}
	helm, err := render(*src.Helm, data)
	if err != nil {
		return false, err.Error(), nil
	}
	objs, err := helmWorkload(app, helm, credentials)
	if err != nil {
		return false, err.Error(), nil
	}
	applied, err := r.apply(ctx, objs...)
	if err != nil {
		return false, "", err
	}
	source := findKind(applied, "OCIRepository")
	if source == nil {
		source = findKind(applied, "HelmRepository")
	}
	if err := r.deleteOtherSources(ctx, app, source.GetName()); err != nil {
		return false, "", err
	}
	// Only a release Flux deployed for the current spec shows the workloads
	// carry it; a failed upgrade may have left the old templates in place.
	ready, msg, err := helmReady(source, findKind(applied, "HelmRelease"), helm.Version)
	if ready {
		app.Status.WorkloadGeneration = app.Generation
	}
	return ready, msg, err
}

// deleteOtherSources removes chart sources the app no longer uses.
func (r *AppReconciler) deleteOtherSources(ctx context.Context, app *cellv1.App, keep string) error {
	for _, gvk := range []schema.GroupVersionKind{gvkOCIRepo, gvkHelmRepo} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := r.List(ctx, list, client.InNamespace(Namespace(app.Name)), client.MatchingLabels{cellv1.LabelApp: app.Name}); err != nil {
			return err
		}
		for i := range list.Items {
			if o := &list.Items[i]; o.GetName() != keep {
				if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
					return err
				}
			}
		}
	}
	return nil
}

// helmReady requires the chart source and the release to be reconciled for
// their current specs and the latest deployed release to be the desired
// chart: a new OCI chart version or repository changes only the source, not
// the HelmRelease. For OCI sources the deployed chart must also come from
// the source's current artifact (Flux puts its digest into the version as
// build metadata, 1.2.3+<digest prefix>).
func helmReady(source, hr *unstructured.Unstructured, chartVersion string) (bool, string, error) {
	// Flux records a generation as observed once it is done with it (ready,
	// failed or stalled), so the field is absent before its first pass.
	for _, u := range []*unstructured.Unstructured{source, hr} {
		if observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); observed < u.GetGeneration() {
			return false, fmt.Sprintf("%s%s generation %d not done yet", fluxPrefix, u.GetKind(), u.GetGeneration()), nil
		}
	}
	if ready, msg, err := readyCondition(source); err != nil || !ready {
		return false, "chart source: " + msg, err
	}
	if ready, msg, err := readyCondition(hr); err != nil || !ready {
		return ready, msg, err
	}
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	if len(history) == 0 {
		return false, "no Helm release yet", nil
	}
	latest, _ := history[0].(map[string]any)
	deployedVersion, digest, _ := strings.Cut(fmt.Sprint(latest["chartVersion"]), "+")
	if deployedVersion != chartVersion || latest["status"] != "deployed" {
		return false, fmt.Sprintf("Helm release has chart %v (%v), want %s", latest["chartVersion"], latest["status"], chartVersion), nil
	}
	if source.GetKind() == "OCIRepository" {
		revision, _, _ := unstructured.NestedString(source.Object, "status", "artifact", "revision")
		_, artifact, _ := strings.Cut(revision, "@sha256:")
		if digest == "" || artifact == "" || !strings.HasPrefix(artifact, digest) {
			return false, fmt.Sprintf("deployed chart %v is not the source artifact %s", latest["chartVersion"], revision), nil
		}
	}
	return true, "", nil
}

// readyCondition reads status.conditions[Ready] of any resource. A status
// or condition written for an older generation does not count.
func readyCondition(u *unstructured.Unstructured) (bool, string, error) {
	if observed, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); found && observed < u.GetGeneration() {
		return false, fmt.Sprintf("%s generation %d not observed yet", u.GetKind(), u.GetGeneration()), nil
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] != "Ready" {
			continue
		}
		// Some controllers (cert-manager) record the generation per condition.
		if observed, found, _ := unstructured.NestedInt64(c, "observedGeneration"); found && observed < u.GetGeneration() {
			return false, fmt.Sprintf("%s generation %d not observed yet", u.GetKind(), u.GetGeneration()), nil
		}
		return c["status"] == "True", fmt.Sprint(c["message"]), nil
	}
	return false, u.GetKind() + " not ready yet", nil
}

func (r *AppReconciler) probe(ctx context.Context, url, host string) error {
	if r.Probe != nil {
		return r.Probe(ctx, url, host)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// hostLabel names the app that reserved a host.
const hostLabel = "cell.internal/host-of"

// claimHost reserves the app's subdomain and extra hosts before anything is
// set up for them. A host that another route serves (an app from before
// reservations, a route added by hand) stays with it. An app keeps its
// hosts until its routes left them. wait says why the app has to wait for
// a host.
func (r *AppReconciler) claimHost(ctx context.Context, app *cellv1.App, host string, extra []extraHost, domains []string) (wait string, err error) {
	subs := map[string]string{host: app.Spec.Access.Subdomain}
	for _, h := range extra {
		subs[h.FQDN] = h.Subdomain
	}
	for _, d := range domains {
		subs[d] = "" // reserved by its full name below
	}
	var ings networkingv1.IngressList
	if err := r.List(ctx, &ings); err != nil {
		return "", err
	}
	for _, ing := range ings.Items {
		// The app's own routes.
		if ing.Namespace == Namespace(app.Name) {
			continue
		}
		for _, rule := range ing.Spec.Rules {
			if _, ok := subs[rule.Host]; ok {
				return fmt.Sprintf("host %s is served by %s/%s", rule.Host, ing.Namespace, ing.Name), nil
			}
		}
	}
	// A Traefik TCP route of a chart takes its name on 443 as well.
	var tcp unstructured.UnstructuredList
	tcp.SetGroupVersionKind(gvkRouteTCP.GroupVersion().WithKind(gvkRouteTCP.Kind + "List"))
	if err := r.List(ctx, &tcp); err != nil && !apimeta.IsNoMatchError(err) {
		return "", err
	}
	for _, rt := range tcp.Items {
		for fqdn := range subs {
			if rt.GetNamespace() != Namespace(app.Name) && matchesSNI(rt, fqdn) {
				return fmt.Sprintf("host %s is served by %s/%s", fqdn, rt.GetNamespace(), rt.GetName()), nil
			}
		}
	}
	for _, sub := range slices.Sorted(maps.Values(subs)) {
		if sub == "" {
			continue
		}
		if wait, err := r.reserve(ctx, app, "host-"+sub, hostLabel, "subdomain "+sub); err != nil || wait != "" {
			return wait, err
		}
	}
	for _, d := range domains {
		if wait, err := r.reserve(ctx, app, "domain-"+d, hostLabel, "domain "+d); err != nil || wait != "" {
			return wait, err
		}
	}
	return "", nil
}

// matchesSNI tells whether a Traefik TCP route matches fqdn by SNI.
func matchesSNI(rt unstructured.Unstructured, fqdn string) bool {
	routes, _, _ := unstructured.NestedSlice(rt.Object, "spec", "routes")
	for _, x := range routes {
		m, _ := x.(map[string]any)
		if match, _ := m["match"].(string); strings.Contains(match, "`"+fqdn+"`") {
			return true
		}
	}
	return false
}

// routedPorts are the ports of the app's own service that its published
// routes reach.
func (r *AppReconciler) routedPorts(ctx context.Context, app *cellv1.App) ([]int32, error) {
	ns := Namespace(app.Name)
	var ports []int32
	var ing networkingv1.Ingress
	switch err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: app.Name}, &ing); {
	case err == nil:
		for _, rule := range ing.Spec.Rules {
			if rule.HTTP == nil {
				continue
			}
			for _, p := range rule.HTTP.Paths {
				if b := p.Backend.Service; b != nil && b.Name == app.Name && b.Port.Number != 0 {
					ports = append(ports, b.Port.Number)
				}
			}
		}
	case !apierrors.IsNotFound(err):
		return nil, err
	}
	route := obj(gvkRouteTCP, ns, hostRoutes).(*unstructured.Unstructured)
	switch err := r.Get(ctx, client.ObjectKeyFromObject(route), route); {
	case err == nil:
		routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
		for _, rt := range routes {
			m, _ := rt.(map[string]any)
			services, _, _ := unstructured.NestedSlice(m, "services")
			for _, s := range services {
				if s, _ := s.(map[string]any); s["name"] == app.Name {
					if n, ok := s["port"].(int64); ok {
						ports = append(ports, int32(n))
					}
				}
			}
		}
	case !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err):
		return nil, err
	}
	return ports, nil
}

// deleteOwn deletes o if the operator made it; one of that name the app or
// a person made stays.
func (r *AppReconciler) deleteOwn(ctx context.Context, o client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return client.IgnoreNotFound(err)
	}
	if o.GetLabels()["app.kubernetes.io/managed-by"] != "cell-operator" {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, o))
}

// obj names an object of a kind the operator has no Go type for.
func obj(gvk schema.GroupVersionKind, ns, name string) client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

// hostNames maps each extra host's name to its host, for templates.
// hostStates are the addresses the app's extra hosts serve.
func hostStates(extra []extraHost) []cellv1.HostStatus {
	var states []cellv1.HostStatus
	for _, h := range extra {
		addr := "https://" + h.FQDN
		if h.Kind == "tcp" {
			addr = h.FQDN + ":443"
		}
		states = append(states, cellv1.HostStatus{Name: h.Name, Address: addr})
	}
	return states
}

func hostNames(extra []extraHost) map[string]any {
	m := map[string]any{}
	for _, h := range extra {
		m[h.Name] = h.FQDN
	}
	return m
}

// remove deletes the running parts of an app and its login client but keeps
// its data: volumes stay, the database is hibernated, and the namespace is
// marked as retained. Installing the app again picks the data up. An app
// that never got its namespace has nothing in one to remove or keep.
func (r *AppReconciler) remove(ctx context.Context, app *cellv1.App, hasNamespace bool) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(app, finalizer) {
		return ctrl.Result{}, nil
	}
	if app.Status.Phase != cellv1.PhaseRemoving {
		app.Status.Phase = cellv1.PhaseRemoving
		if err := r.Status().Update(ctx, app); err != nil {
			return ctrl.Result{}, err
		}
	}
	// A running restore or change finishes first: a restore may be writing
	// the volumes, and a reinstall must not start on them meanwhile (the
	// app's name stays taken until removal is done).
	if holder := app.Annotations[lockKey]; holder != "" {
		active, err := operationActive(ctx, r, holder)
		if err != nil {
			return ctrl.Result{}, err
		}
		if active {
			before := app.Status.DeepCopy()
			r.condition(app, condReady, false, "Removing", "waiting for "+holder+" to end")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.updateStatus(ctx, app, before)
		}
	}
	// Its ports close first: nothing else of the removal holds them up.
	if hasNamespace {
		if _, err := r.closePorts(ctx, app, nil); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.Identity.Delete(ctx, app.Name); err != nil {
		return ctrl.Result{}, err
	}
	// The app's mail login goes with it (E-341).
	if r.Mail != nil && mailSends(app) {
		if err := r.Mail.RemoveApp(ctx, app.Name); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, c := range app.Status.Clients {
		if err := r.Identity.Delete(ctx, c.ClientID); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, c := range app.Spec.Access.Clients {
		if err := r.Identity.Delete(ctx, nativeClient(app, c.Name)); err != nil {
			return ctrl.Result{}, err
		}
	}
	// What people entered goes with the app, not to a later one of its name.
	store := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore(app.Name, app.Spec.Owner)}}
	if err := r.Delete(ctx, store); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	r.loginSynced.Delete(app.Name)
	ns := Namespace(app.Name)
	// A personal app reads its namespace's real state: on the pass after
	// it went, hasNamespace is false already.
	nsGone := false
	if app.Spec.Owner != "" {
		var cur corev1.Namespace
		err := r.Get(ctx, client.ObjectKey{Name: ns}, &cur)
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		nsGone = err != nil
		if err == nil && cur.Annotations[cellv1.AnnotationOwner] == app.Spec.Owner {
			// A personal app's data is a trial's (E-189): its namespace goes
			// with it. Once it is gone, the next pass finishes the removal.
			if cur.DeletionTimestamp.IsZero() {
				if err := r.Delete(ctx, &cur, client.Preconditions{UID: &cur.UID}); client.IgnoreNotFound(err) != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// What another app left behind (the install refused it) is not
		// this app's to delete.
		hasNamespace = false
	}
	if !hasNamespace {
		// A personal app's bucket goes with its namespace, once that is
		// gone; one that holds another app's data keeps its buckets.
		if nsGone {
			done, err := dropBuckets(ctx, apiReader(r.Reader, r), r.buckets(), ns)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !done {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
		}
		for _, label := range []string{hostLabel, portOfLabel} {
			if err := r.release(ctx, label, app.Name); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.publicBucketHost(ctx, nil); err != nil {
			return ctrl.Result{}, err
		}
		controllerutil.RemoveFinalizer(app, finalizer)
		return ctrl.Result{}, r.Update(ctx, app)
	}
	if err := r.deleteOtherSources(ctx, app, ""); err != nil && !apimeta.IsNoMatchError(err) {
		return ctrl.Result{}, err
	}
	// Flux skips the uninstall of a suspended release; a failed restore
	// leaves the release suspended.
	resume := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"suspend":false}}`))
	if err := r.Patch(ctx, obj(gvkHelmRelease, ns, app.Name), resume); err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
		return ctrl.Result{}, err
	}
	for _, o := range []client.Object{
		obj(gvkHelmRelease, ns, app.Name),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: app.Name}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: app.Name}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cacheName}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cacheName}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: filesConfig}},
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: app.Name}},
		// The host is released: cert-manager must not renew it, and keeps
		// the Secret when the Certificate goes.
		obj(gvkCertificate, ns, app.Name+"-tls"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: app.Name + "-tls"}},
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: movedRoutes}},
		obj(gvkMiddleware, ns, movedRoutes),
		obj(gvkMiddleware, ns, authMiddle),
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: loginProxy}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: loginProxy}},
	} {
		if err := r.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
			return ctrl.Result{}, fmt.Errorf("delete %T %s: %w", o, o.GetName(), err)
		}
	}
	if err := r.dropDomains(ctx, app); err != nil && !apimeta.IsNoMatchError(err) {
		return ctrl.Result{}, err
	}
	if err := r.deleteOwn(ctx, obj(gvkRouteTCP, ns, hostRoutes)); err != nil && !apimeta.IsNoMatchError(err) {
		return ctrl.Result{}, err
	}
	// Flux uninstalls the chart before the HelmRelease disappears. Until then
	// the app keeps running and must not be reported as removed.
	hr := &unstructured.Unstructured{}
	hr.SetGroupVersionKind(gvkHelmRelease)
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: app.Name}, hr)
	switch {
	case err == nil:
		r.condition(app, condWorkload, false, "Uninstalling", "waiting for the Helm release to be uninstalled")
		if uerr := r.Status().Update(ctx, app); uerr != nil {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	case !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err):
		return ctrl.Result{}, err
	}
	// The copy of what people entered goes, also from a namespace kept for
	// its data, and the app's TURN secret stops working; a chart's
	// uninstall hook may still read them.
	if err := r.dropCopy(ctx, ns, app, cell.AppCredentialsSecret); err != nil {
		return ctrl.Result{}, err
	}
	// Past the cache: a key added just now must not outlive the app.
	if err := r.dropTurn(ctx, ns, app, apiReader(r.Reader, r)); err != nil {
		return ctrl.Result{}, err
	}
	// A MariaDB or MySQL server goes; its volume and credentials stay with
	// the namespace, like a hibernated Postgres.
	if err := r.dropMySQL(ctx, ns); err != nil {
		return ctrl.Result{}, err
	}
	if app.Postgres() {
		cluster := &unstructured.Unstructured{}
		cluster.SetGroupVersionKind(gvkCluster)
		cluster.SetNamespace(ns)
		cluster.SetName(dbCluster)
		hibernate := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+hibernateKey+`":"on"}}}`))
		if err := r.Patch(ctx, cluster, hibernate); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	if _, err := r.apply(ctx, namespaceObj(app, true)); err != nil {
		return ctrl.Result{}, err
	}
	for _, label := range []string{hostLabel, portOfLabel} {
		if err := r.release(ctx, label, app.Name); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.publicBucketHost(ctx, nil); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(app, finalizer)
	return ctrl.Result{}, r.Update(ctx, app)
}

// apply server-side applies objects with the operator as field owner and
// returns the API server's answer for each (current generation and status,
// never a cached copy).
func (r *AppReconciler) apply(ctx context.Context, objs ...client.Object) ([]*unstructured.Unstructured, error) {
	return serverApply(ctx, r.Client, objs...)
}

func serverApply(ctx context.Context, c client.Client, objs ...client.Object) ([]*unstructured.Unstructured, error) {
	var applied []*unstructured.Unstructured
	for _, o := range objs {
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
			if err != nil {
				return nil, err
			}
			gvk, err := apiutil.GVKForObject(o, c.Scheme())
			if err != nil {
				return nil, err
			}
			u = &unstructured.Unstructured{Object: m}
			u.SetGroupVersionKind(gvk)
			unstructured.RemoveNestedField(u.Object, "status")
			unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
			unstructured.RemoveNestedField(u.Object, "spec", "template", "metadata", "creationTimestamp")
		}
		gvk := u.GroupVersionKind()
		if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			return nil, fmt.Errorf("apply %s %s/%s: %w", gvk.Kind, u.GetNamespace(), u.GetName(), err)
		}
		u.SetGroupVersionKind(gvk)
		applied = append(applied, u)
	}
	return applied, nil
}

func findKind(objs []*unstructured.Unstructured, kind string) *unstructured.Unstructured {
	for _, o := range objs {
		if o.GetKind() == kind {
			return o
		}
	}
	return nil
}

// ensureCredentials copies what people entered for app (E-199) from its
// store into the app's namespace, the declared names alone, and returns
// the copy's version; missing names those not entered yet.
// ponytail: a corrected value reaches the app at its next reconcile.
func (r *AppReconciler) ensureCredentials(ctx context.Context, app *cellv1.App) (version, missing string, err error) {
	var store corev1.Secret
	// A copy reads what people entered for its original (E-318).
	err = r.Get(ctx, client.ObjectKey{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore(app.BackupApp(), app.Spec.Owner)}, &store)
	if client.IgnoreNotFound(err) != nil {
		return "", "", err
	}
	data := map[string][]byte{}
	var absent []string
	for _, c := range app.Spec.Needs.Credentials {
		if v := store.Data[c.Name]; len(v) > 0 {
			data[c.Name] = v
		} else {
			absent = append(absent, c.Name)
		}
	}
	if len(absent) > 0 {
		return "", strings.Join(absent, ", ") + " not entered", nil
	}
	applied, err := r.apply(ctx, &corev1.Secret{ObjectMeta: meta(app, cell.AppCredentialsSecret), Type: corev1.SecretTypeOpaque, Data: data})
	if err != nil {
		return "", "", err
	}
	return applied[0].GetResourceVersion(), "", nil
}

// dropCopy deletes the operator's copy name of a cell secret for app in ns
// (what people entered, the TURN secret), never a Secret of the name a
// chart or a person made.
func (r *AppReconciler) dropCopy(ctx context.Context, ns string, app *cellv1.App, name string) error {
	var copied corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &copied); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !madeFor(&copied, app) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, &copied))
}

// madeFor tells whether the operator made s for app.
func madeFor(s *corev1.Secret, app *cellv1.App) bool {
	return s.Labels[cellv1.LabelApp] == app.Name && s.Labels["app.kubernetes.io/managed-by"] == "cell-operator"
}

// dropTurn takes the app's secret out of the TURN server's set, read with
// from, so its credentials stop working, and its copy away (E-257).
func (r *AppReconciler) dropTurn(ctx context.Context, ns string, app *cellv1.App, from client.Reader) error {
	if err := r.dropCopy(ctx, ns, app, cell.TurnSecret); err != nil {
		return err
	}
	var set corev1.Secret
	err := from.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.TurnSecret}, &set)
	if apierrors.IsNotFound(err) || err == nil && set.Data[app.Name] == nil {
		return nil
	}
	if err != nil {
		return err
	}
	gone := client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"data":{%q:null}}`, app.Name))
	return client.IgnoreNotFound(r.Patch(ctx, &set, gone))
}

// ensureTurn gives the app a secret of its own for the cell's TURN server
// (E-252, E-257): made once into the server's set, copied into the app's
// namespace. It returns what templates see as .turn; wait says why the app
// cannot have it yet.
func (r *AppReconciler) ensureTurn(ctx context.Context, app *cellv1.App, cfg cell.Config) (turn map[string]any, wait string, err error) {
	var set corev1.Secret
	err = r.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.TurnSecret}, &set)
	if apierrors.IsNotFound(err) || err == nil && cfg.PublicAddress == "" {
		return nil, "turn: the cell runs no TURN server (only a cell with an address of its own does)", nil
	}
	if err != nil {
		return nil, "", err
	}
	ns := Namespace(app.Name)
	var own corev1.Secret
	switch err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: cell.TurnSecret}, &own); {
	case err == nil && !madeFor(&own, app):
		return nil, "turn: the app has a Secret " + cell.TurnSecret + " of its own; the cell's TURN secret needs the name", nil
	case client.IgnoreNotFound(err) != nil:
		return nil, "", err
	}
	secret := set.Data[app.Name]
	if len(secret) == 0 {
		// Past the cache, which may not hold the key made a moment ago: a
		// second secret would leave the running app with one the server
		// no longer takes.
		if err := apiReader(r.Reader, r).Get(ctx, client.ObjectKeyFromObject(&set), &set); err != nil {
			return nil, "", err
		}
		secret = set.Data[app.Name]
	}
	if len(secret) == 0 {
		secret = []byte(token())
		add := client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"data":{%q:%q}}`, app.Name, base64.StdEncoding.EncodeToString(secret)))
		if err := r.Patch(ctx, &set, add); err != nil {
			return nil, "", err
		}
	}
	if _, err := r.apply(ctx, &corev1.Secret{ObjectMeta: meta(app, cell.TurnSecret), Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{cell.TurnKey: secret}}); err != nil {
		return nil, "", err
	}
	host, tlsHost := cfg.PublicAddress, cfg.Host("turn")
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	at := fmt.Sprintf("%s:%d", host, cell.TurnPort)
	// STUN apart: some apps hand STUN to every page and TURN, with its
	// credentials, only to people in a call.
	ice, err := json.Marshal([]map[string][]string{
		{"urls": {"stun:" + at}},
		{"urls": {"turn:" + at + "?transport=udp", "turn:" + at + "?transport=tcp", "turns:" + tlsHost + ":443?transport=tcp"}},
	})
	if err != nil {
		return nil, "", err
	}
	return map[string]any{"host": cfg.PublicAddress, "port": fmt.Sprint(cell.TurnPort), "tlsHost": tlsHost,
		"iceServers": string(ice), "secretName": cell.TurnSecret}, "", nil
}

// ensureSecret creates a secret with the given data once and returns the
// data of the existing secret ever after (credentials never rotate silently).
func (r *AppReconciler) ensureSecret(ctx context.Context, ns, name string, typ corev1.SecretType, data map[string]string) (map[string][]byte, error) {
	var s corev1.Secret
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &s)
	if err == nil {
		return s.Data, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	s = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{cellv1.LabelApp: strings.TrimPrefix(ns, "app-")}},
		Type:       typ,
		StringData: data,
	}
	if err := r.Create(ctx, &s); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for k, v := range data {
		out[k] = []byte(v)
	}
	return out, nil
}

// restoreCopy starts, once, the restore that fills a copy with the backup
// of its original it names (E-318). The restore waits until the copy is
// set up; it goes with the copy.
func (r *AppReconciler) restoreCopy(ctx context.Context, app *cellv1.App) error {
	if app.Spec.CopyOf == nil {
		return nil
	}
	name := app.Name + "-" + string(app.UID)[:8]
	var rs cellv1.Restore
	if err := r.Get(ctx, client.ObjectKey{Name: name}, &rs); !apierrors.IsNotFound(err) {
		return err
	}
	rs = cellv1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{cellv1.LabelApp: app.Name}},
		Spec:       cellv1.RestoreSpec{App: app.Name, Backup: app.Spec.CopyOf.Backup},
	}
	if err := controllerutil.SetOwnerReference(app, &rs, r.Scheme()); err != nil {
		return err
	}
	return client.IgnoreAlreadyExists(r.Create(ctx, &rs))
}

// generated is the value a generated secret of the app starts with: a new
// one, or for a copy its original's (E-318), whose data may need it (a key
// that encrypts what the database holds).
func (r *AppReconciler) generated(ctx context.Context, app *cellv1.App, name string) (string, error) {
	if app.Spec.CopyOf == nil {
		return token(), nil
	}
	var s corev1.Secret
	err := r.Get(ctx, client.ObjectKey{Namespace: Namespace(app.BackupApp()), Name: name}, &s)
	if apierrors.IsNotFound(err) || err == nil && len(s.Data["password"]) == 0 {
		return token(), nil
	}
	return string(s.Data["password"]), err
}

func token() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return hex.EncodeToString(b)
}
