// The cell operator.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/controller"
	"github.com/eigen-hq/eigen-platform/internal/health"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/oci"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

func main() {
	ctrl.SetLogger(zap.New())
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := cellv1.AddToScheme(scheme); err != nil {
		return err
	}
	opts := controller.ManagerOptions(scheme)
	opts.HealthProbeBindAddress = ":8081"
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), opts)
	if err != nil {
		return err
	}
	systemCAs, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return fmt.Errorf("system CA bundle: %w", err)
	}
	secret := os.Getenv("CELL_PLATFORM_SECRET")
	if secret == "" {
		return fmt.Errorf("CELL_PLATFORM_SECRET is not set")
	}
	if controller.LoginProxyImage = os.Getenv("OAUTH2_PROXY_IMAGE"); controller.LoginProxyImage == "" {
		return fmt.Errorf("OAUTH2_PROXY_IMAGE is not set")
	}
	identity := &keycloak.Client{
		BaseURL:      env("KEYCLOAK_URL", "http://keycloak.cell-system.svc.cluster.local:8080"),
		ClientSecret: secret,
		HTTP:         &http.Client{Timeout: 20 * time.Second},
	}
	r := &controller.AppReconciler{
		Client:      mgr.GetClient(),
		Reader:      mgr.GetAPIReader(),
		Identity:    identity,
		SystemCAs:   systemCAs,
		BridgeImage: os.Getenv("BRIDGE_IMAGE"),
	}
	// Apps' own mail logins on the cell's mail server (E-341); a cell
	// without one has no admin password for it.
	if pw := os.Getenv("MAIL_ADMIN_PASSWORD"); pw != "" {
		url := os.Getenv("MAIL_URL")
		if url == "" {
			url = "http://mail.cell-system.svc.cluster.local:8080"
		}
		r.Mail = &stalwart.Client{URL: url, Password: pw, HTTP: &http.Client{Timeout: 20 * time.Second}}
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	agentImage := os.Getenv("AGENT_IMAGE")
	if agentImage == "" {
		return fmt.Errorf("AGENT_IMAGE is not set")
	}
	if err := (&controller.AgentTaskReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.AgentReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Identity: identity, Image: agentImage}).SetupWithManager(mgr); err != nil {
		return err
	}
	// The MCP gateway's login client; the identity may still be starting.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for {
			err := identity.EnsureAPIClient(ctx, controller.GatewayClient, "MCP gateway", controller.GatewayTokenValidity, true)
			if err == nil {
				return nil
			}
			ctrl.Log.Info("waiting to set up the gateway's client", "error", err.Error())
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(10 * time.Second):
			}
		}
	})); err != nil {
		return err
	}
	if controller.PostgresImage = os.Getenv("POSTGRES_IMAGE"); controller.PostgresImage == "" {
		return fmt.Errorf("POSTGRES_IMAGE is not set")
	}
	if controller.CacheImage = os.Getenv("VALKEY_IMAGE"); controller.CacheImage == "" {
		return fmt.Errorf("VALKEY_IMAGE is not set")
	}
	if controller.BucketImage = os.Getenv("GARAGE_IMAGE"); controller.BucketImage == "" {
		return fmt.Errorf("GARAGE_IMAGE is not set")
	}
	if controller.MariaDBImage = os.Getenv("MARIADB_IMAGE"); controller.MariaDBImage == "" {
		return fmt.Errorf("MARIADB_IMAGE is not set")
	}
	if controller.MySQLImage = os.Getenv("MYSQL_IMAGE"); controller.MySQLImage == "" {
		return fmt.Errorf("MYSQL_IMAGE is not set")
	}
	rclone := os.Getenv("RCLONE_IMAGE")
	if rclone == "" {
		return fmt.Errorf("RCLONE_IMAGE is not set")
	}
	r.RcloneImage = rclone
	restic := os.Getenv("RESTIC_IMAGE")
	if restic == "" {
		return fmt.Errorf("RESTIC_IMAGE is not set")
	}
	barman := os.Getenv("BARMAN_IMAGE")
	if barman == "" {
		return fmt.Errorf("BARMAN_IMAGE is not set")
	}
	if err := (&controller.BackupReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), ResticImage: restic, RcloneImage: rclone}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.RestoreReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), ResticImage: restic, BarmanImage: barman, RcloneImage: rclone, Restored: r.ForgetLogin}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.ChangeReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), ResticImage: restic}).SetupWithManager(mgr); err != nil {
		return err
	}
	builder := &controller.Builder{BuildKit: os.Getenv("BUILDKIT_IMAGE"), Railpack: os.Getenv("RAILPACK_IMAGE"), Source: os.Getenv("SOURCE_IMAGE"),
		Registry: &oci.Registry{Password: os.Getenv("REGISTRY_PASSWORD")}}
	if builder.BuildKit == "" || builder.Railpack == "" || builder.Source == "" || builder.Registry.Password == "" {
		return fmt.Errorf("BUILDKIT_IMAGE, RAILPACK_IMAGE, SOURCE_IMAGE and REGISTRY_PASSWORD must be set")
	}
	if err := (&controller.DeployReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Builder: builder}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.GatewayReconciler{Client: mgr.GetClient(), SystemCAs: systemCAs}).SetupWithManager(mgr); err != nil {
		return err
	}
	admins := func(ctx context.Context) ([]string, error) {
		users, err := identity.ListUsers(ctx)
		var to []string
		for _, u := range users {
			// A locked or removed admin gets no warnings (E-271).
			if u.Active && u.Email != "" && slices.Contains(u.Groups, cell.AdminGroup) {
				to = append(to, u.Email)
			}
		}
		return to, err
	}
	if err := (&controller.MailReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Identity: identity}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.WarningReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recipients: admins}).SetupWithManager(mgr); err != nil {
		return err
	}
	email := func(ctx context.Context, username string) (string, error) {
		users, err := identity.ListUsers(ctx)
		for _, u := range users {
			if u.Username == username {
				return u.Email, nil
			}
		}
		return "", err
	}
	if err := (&controller.ExpiryReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), LastUse: identity.LastUse, Email: email}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.ModelsReconciler{Client: mgr.GetClient(), OpenModelImage: os.Getenv("LLM_IMAGE")}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.ModelReconciler{Client: mgr.GetClient(), Image: os.Getenv("LLM_IMAGE")}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.SearchReconciler{Client: mgr.GetClient(), Image: os.Getenv("SEARCH_IMAGE")}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.JoinKeyReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.MeshReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.BackupTargetReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), RcloneImage: rclone}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.Add(&controller.HealthChecker{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recipients: admins,
		Metrics: health.StoreQuery("")}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.Summary{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recipients: admins}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.RestoreTester{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.MailHealth{Client: mgr.GetClient()}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.MailBackup{Client: mgr.GetClient(), ResticImage: restic}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.ModelRoom{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}); err != nil {
		return err
	}
	if err := mgr.Add(&controller.ProbeTargets{Client: mgr.GetClient()}); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
