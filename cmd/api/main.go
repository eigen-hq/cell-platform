// The platform API server.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/api"
	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/catalog"
	"github.com/eigen-hq/eigen-platform/deploy"
	cellapi "github.com/eigen-hq/eigen-platform/internal/api"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/oci"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// The identity's OAuth2 clients (and their slugs): cell-api for logins with
// app passwords (CLI, agents), cell-console for the web console.
const (
	apiClient     = "cell-api"
	consoleClient = "cell-console"
	meshClient    = "cell-mesh"
	meshGroup     = "cell-mesh"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := cellv1.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	kube, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	return serve(ctx, log, cfg, kube, clientset.CoreV1(), ln)
}

// serve starts the API on the cluster. The mail passwords that wait to be
// revoked (E-215) need only the cluster and the mail server, so their passes
// start before the database and the identity, which may still be starting.
// Meanwhile the API answers only its liveness (/healthz), so the kubelet does
// not restart it while it waits; its readiness (/readyz) and every other
// route come with the setup.
func serve(ctx context.Context, log *slog.Logger, cfg *rest.Config, kube client.WithWatch, pods corev1client.PodsGetter, ln net.Listener) error {
	var ready atomic.Pointer[http.Handler]
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h := ready.Load(); h != nil {
				(*h).ServeHTTP(w, r)
			} else if r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, "ok\n")
			} else {
				http.Error(w, "the API is starting", http.StatusServiceUnavailable)
			}
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	// A setup that fails stops the server; after a shutdown this does nothing.
	defer func() { _ = srv.Close() }()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("api listening", "addr", ln.Addr().String())
	secret := os.Getenv("CELL_PLATFORM_SECRET")
	if secret == "" {
		return fmt.Errorf("CELL_PLATFORM_SECRET is not set")
	}
	domain := os.Getenv("CELL_DOMAIN")
	if domain == "" {
		return fmt.Errorf("CELL_DOMAIN is not set")
	}
	dbURI := os.Getenv("CELL_DB_URI")
	if dbURI == "" {
		return fmt.Errorf("CELL_DB_URI is not set")
	}
	hc := &http.Client{Timeout: 20 * time.Second}
	// The drain and the handlers share this server and so its mail lock; the
	// drain reads only Kube and Mailboxes, the rest is set further down.
	platform := &cellapi.Server{Kube: kube, Pods: pods, Log: log}
	// The own mail server (E-120): the API sets it up and keeps it so; its
	// certificate comes later and renews in place.
	if pw := os.Getenv("MAIL_ADMIN_PASSWORD"); pw != "" {
		mail := &stalwart.Client{URL: env("MAIL_URL", "http://mail.cell-system.svc.cluster.local:8080"), Password: pw, Domain: domain,
			Host: "mail." + domain, HTTP: hc}
		platform.Mailboxes = mail
		setup := func(ctx context.Context) error {
			// The mail domain may be the company's own (E-340).
			if err := platform.SyncMailDomain(ctx); err != nil {
				return err
			}
			return mail.Setup(ctx)
		}
		go keepMail(ctx, log, setup, platform.DrainMail, 30*time.Second)
	}
	db, err := store.Open(ctx, dbURI)
	if err != nil {
		return fmt.Errorf("platform database: %w", err)
	}
	defer db.Close()
	cellCfg := cell.Config{Domain: domain}
	platform.ModelsHost = cellCfg.Host(cell.ModelsSubdomain)
	authOrigin := "https://" + cellCfg.Host("auth")
	consoleURL := "https://" + cellCfg.Host("console") + "/"
	authURL := env("KEYCLOAK_URL", "http://keycloak.cell-system.svc.cluster.local:8080")
	identity := &keycloak.Client{BaseURL: authURL, ClientSecret: secret, HTTP: hc, ConsoleURL: consoleURL}

	// The identity side of the API: its login client and the role groups.
	if err := retry(ctx, log, "identity setup", func() error {
		if err := identity.EnsureAPIClient(ctx, apiClient, "Platform API", 0, false); err != nil {
			return err
		}
		if err := identity.EnsureOIDC(ctx, keycloak.OIDC{Slug: consoleClient, Title: "Console", LaunchURL: consoleURL,
			RedirectURIs: []string{consoleURL}, Public: true, API: true}); err != nil {
			return err
		}
		if err := identity.EnsureGroup(ctx, cellapi.GroupAdmins, "admin"); err != nil {
			return err
		}
		if err := identity.EnsureGroup(ctx, cellapi.GroupAgents); err != nil {
			return err
		}
		for _, g := range []string{cellapi.GroupViewers, cellapi.GroupAuditors, cellapi.GroupManagers} {
			if err := identity.EnsureGroup(ctx, g); err != nil {
				return err
			}
		}
		// Every account signs in to the console: the people who run the cell
		// see it by their role, everyone else shares knowledge there (E-147).
		// The API stays the gate.
		if err := identity.EnsureAccess(ctx, consoleClient, nil, ""); err != nil {
			return err
		}
		// The mesh (E-56): members of cell-mesh and the admins join it with
		// their cell login.
		if mesh := os.Getenv("MESH_CLIENT_SECRET"); mesh != "" {
			meshURL := "https://" + cellCfg.Host("mesh")
			if err := identity.EnsureOIDC(ctx, keycloak.OIDC{Slug: meshClient, Title: "Mesh", LaunchURL: meshURL,
				ClientSecret: mesh, RedirectURIs: []string{meshURL + "/oidc/callback"}}); err != nil {
				return err
			}
			if err := identity.EnsureGroup(ctx, meshGroup); err != nil {
				return err
			}
			return identity.EnsureAccess(ctx, meshClient, []string{cellapi.GroupAdmins, meshGroup}, "")
		}
		return nil
	}); err != nil {
		return err
	}
	tokens := &cellapi.Tokens{Introspect: keycloak.Issuer(authURL) + "/protocol/openid-connect/token/introspect", Secret: secret,
		ClientIDs: []string{apiClient, consoleClient}, Assistant: cellapi.AssistantClient, HTTP: hc, TTL: 30 * time.Second}
	issuer := keycloak.Issuer(authOrigin)
	login := &cellapi.Login{
		Issuer:                issuer,
		AuthorizationEndpoint: issuer + "/protocol/openid-connect/auth",
		TokenEndpoint:         issuer + "/protocol/openid-connect/token",
		EndSessionEndpoint:    issuer + "/protocol/openid-connect/logout",
		ClientID:              consoleClient,
		RedirectURI:           consoleURL,
		Scope:                 "openid profile email",
	}
	var console *cellapi.Console
	if dir := os.Getenv("CONSOLE_DIR"); dir != "" {
		files := os.DirFS(dir)
		if _, err := fs.Stat(files, "index.html"); err != nil {
			return fmt.Errorf("console: %w", err)
		}
		console = &cellapi.Console{Host: cellCfg.Host("console"), Files: files, AuthOrigin: authOrigin}
	}

	// More machines join on the server's address (E-44); a local cell has none.
	var join *cellapi.Join
	if server := os.Getenv("CELL_JOIN_SERVER"); server != "" {
		ca := cfg.CAData
		if len(ca) == 0 {
			if ca, err = os.ReadFile(cfg.CAFile); err != nil {
				return fmt.Errorf("cluster CA: %w", err)
			}
		}
		sum := sha256.Sum256(ca)
		join = &cellapi.Join{Server: server, APIHost: cellCfg.Host("api"), CAHash: hex.EncodeToString(sum[:]), Script: deploy.NodeScript}
	}

	platform.Identity, platform.Authenticate = identity, tokens.Check
	platform.Catalog, platform.OpenAPI, platform.Login, platform.Console, platform.Join = catalog.FS, api.OpenAPI, login, console, join
	platform.A2A = &cellapi.A2A{URL: "https://" + cellCfg.Host("api"), OpenIDConfig: issuer + "/.well-known/openid-configuration"}
	platform.Transcripts, platform.Notes, platform.Usage, platform.Actions, platform.ContextIndex, platform.Attachments = db, db, db, db, db, db
	if pw := os.Getenv("REGISTRY_PASSWORD"); pw != "" {
		platform.Registry = &oci.Registry{Password: pw}
	}
	go platform.RecordRuns(ctx, 30*time.Second)
	go platform.WarnSecurity(ctx, 30*time.Second)
	go platform.MeterKeys(ctx, time.Minute)
	go platform.WatchCommits(ctx, 5*time.Minute)
	go platform.WatchPush(ctx)
	go platform.SweepAppEntries(ctx, 10*time.Minute)
	// Removed people go 20 days after their removal (E-271).
	go platform.DeleteRemoved(ctx, time.Hour)
	// postmaster@ and abuse@ reach the admins (E-273).
	go platform.KeepAdminMail(ctx, time.Minute)
	// Files whose time is over go within the hour, sent or read or not (E-209).
	go func() {
		for tick := time.NewTicker(time.Hour); ; {
			if err := db.PruneAttachments(ctx); err != nil && ctx.Err() == nil {
				log.Error("pruning files", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	handler := platform.Handler()
	ready.Store(&handler)
	log.Info("api ready")
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Running requests get the shutdown's 10 seconds before the API ends.
	<-stopped
	return nil
}

// retry runs f until it succeeds or the context ends (the identity may
// still be starting).
func retry(ctx context.Context, log *slog.Logger, what string, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		log.Info("waiting", "for", what, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// keepMail sets the mail server up every 10 minutes, every 30 seconds
// until it is, and apart from that revokes the mail passwords that wait for
// it every 30 seconds (E-215), so a setup that does not answer holds up no
// revocation.
func keepMail(ctx context.Context, log *slog.Logger, setup, drain func(context.Context) error, every time.Duration) {
	go func() {
		for {
			if err := drain(ctx); err != nil {
				log.Error("mail passwords not revoked", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
	for {
		wait := 10 * time.Minute
		if err := setup(ctx); err != nil {
			log.Info("mail server setup", "error", err)
			wait = every
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
