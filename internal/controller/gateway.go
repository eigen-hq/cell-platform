package controller

import (
	"context"
	"slices"
	"strconv"
	"strings"

	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	crsource "sigs.k8s.io/controller-runtime/pkg/source"
	"sigs.k8s.io/yaml"

	apidoc "github.com/eigen-hq/eigen-platform/api"
	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	// GatewayConfig is the ConfigMap (in the system namespace) the MCP
	// gateway reads its configuration from.
	GatewayConfig = "cell-mcp"
	// GatewayClient is the identity's client the gateway's tokens are for.
	GatewayClient = "cell-mcp"
	// GatewayTokenValidity is how long a token for the gateway lasts. The
	// gateway checks tokens offline (signature and expiry, no revocation),
	// so this bounds how long a stolen token or a removed access still
	// works (E-74).
	GatewayTokenValidity = "minutes=5"
	// apiTarget names the platform API among the gateway's targets. No
	// app is called that: app names never start with "cell-".
	apiTarget = "cell-api"
	// apiContract is the ConfigMap key of the API contract the gateway
	// turns into the API's tools.
	apiContract = "api.yaml"
)

// GatewayReconciler writes the configuration of the MCP gateway
// (agentgateway): one target per app with an MCP endpoint, open to the
// accounts that may use the app. The gateway reloads the file when it
// changes.
type GatewayReconciler struct {
	client.Client
	// SystemCAs are the public roots of the operator image. The gateway
	// trusts them and the cell CA when it reads the identity's metadata
	// at the identity's public address.
	SystemCAs []byte
}

func (r *GatewayReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	cfg, err := cell.LoadConfig(ctx, r)
	if err != nil {
		return ctrl.Result{}, err
	}
	var apps cellv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return ctrl.Result{}, err
	}
	conf, err := gatewayConfig(cfg, apps.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	contract, err := assistantContract()
	if err != nil {
		return ctrl.Result{}, err
	}
	cellCA, err := cell.LoadCA(ctx, r, cfg)
	if err != nil {
		return ctrl.Result{}, err
	}
	cm := corev1ac.ConfigMap(GatewayConfig, cell.SystemNamespace).WithData(map[string]string{
		"config.yaml":         conf,
		apiContract:           contract,
		"ca-certificates.crt": trustBundle(r.SystemCAs, cellCA),
	})
	return ctrl.Result{}, r.Apply(ctx, cm, client.FieldOwner(fieldOwner), client.ForceOwnership)
}

func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	one := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: GatewayConfig}}}
	})
	// Once at start: a cell without apps still needs a configuration.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &cellv1.App{}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gateway").
		Watches(&cellv1.App{}, one).
		WatchesRawSource(crsource.Channel(start, one)).
		Complete(r)
}

// gatewayConfig renders the gateway's configuration. Tokens must come from
// the identity for the gateway's client; each target is open to the app's
// access groups (to everyone if it has none), the rule the app's login
// follows. Tool names start with the app's name.
func gatewayConfig(cfg cell.Config, apps []cellv1.App) (string, error) {
	apps = slices.Clone(apps)
	slices.SortFunc(apps, func(a, b cellv1.App) int { return strings.Compare(a.Name, b.Name) })
	targets := []any{}
	rules := []string{}
	// The listener for the API: one route per app. The API names the
	// person in the username header after checking their rights; only the
	// API reaches it (E-143).
	agents := []any{}
	for _, app := range apps {
		if app.Spec.MCP == nil || app.Status.MCPEndpoint == "" || !app.DeletionTimestamp.IsZero() {
			continue
		}
		// The MCP login check already takes the person's token off; the
		// target removes it once more, so no app ever gets it (E-142).
		target := map[string]any{
			"name":     app.Name,
			"mcp":      map[string]any{"host": app.Status.MCPEndpoint},
			"policies": map[string]any{"requestHeaderModifier": map[string]any{"remove": []string{"authorization"}}},
		}
		targets = append(targets, target)
		agents = append(agents, map[string]any{
			"gateways": []string{"agents"},
			"matches":  []any{map[string]any{"path": map[string]any{"exact": "/apps/" + app.Name + "/mcp"}}},
			"backends": []any{map[string]any{"mcp": map[string]any{"statefulMode": "stateless", "prefixMode": "conditional", "targets": []any{target}}}},
		})
		// Agents reach app tools only through the API, which acts for the
		// task's requester: their own tokens get none here. A token without
		// groups (one asked for without the profile scope) cannot show it is
		// no agent's, so it gets none either.
		rule := "mcp.tool.target == " + strconv.Quote(app.Name) + " && has(jwt.groups) && !(" + strconv.Quote(cell.AgentGroup) + " in jwt.groups)"
		if groups := app.Spec.Access.Groups; len(groups) > 0 {
			quoted := make([]string, len(groups))
			for i, g := range groups {
				quoted[i] = strconv.Quote(g)
			}
			rule += " && [" + strings.Join(quoted, ", ") + "].exists(g, g in jwt.groups)"
		}
		rules = append(rules, rule)
	}
	// The platform API as tools for a person's own assistant (E-142): the
	// operations the contract opens to assistants, called with the
	// person's token, which the API checks as for any other call. The
	// contract is a file of its own: the gateway expands $ in its
	// configuration, and the contract's $ref would break it.
	targets = append(targets, map[string]any{
		"name":     apiTarget,
		"openapi":  map[string]any{"host": "http://cell-api." + cell.SystemNamespace + ".svc.cluster.local:80", "schema": map[string]any{"file": "/config/" + apiContract}},
		"policies": map[string]any{"backendAuth": map[string]any{"passthrough": map[string]any{}}},
	})
	rules = append(rules, "mcp.tool.target == "+strconv.Quote(apiTarget)+" && has(jwt.groups) && !("+strconv.Quote(cell.AgentGroup)+" in jwt.groups)")
	// The gateway passes the client's headers on to the app. Apps behind
	// the login proxy may trust its headers, so the gateway sets them from
	// the token: the username, the rest removed. The token itself stays at
	// the gateway: the MCP login check takes it off after checking it, and
	// only the API gets it back (passthrough).
	var remove []string
	for _, h := range proxyHeaders[1:] {
		remove = append(remove, strings.ToLower(h))
	}
	identity := "/application/o/" + GatewayClient + "/"
	issuer := "https://" + cfg.Host("auth") + identity
	jwks := map[string]any{"url": "http://" + authentikSvc + "." + cell.SystemNamespace + ".svc.cluster.local" + identity + "jwks/"}
	conf := map[string]any{
		"gateways": map[string]any{"default": map[string]any{"port": 3000}, "agents": map[string]any{"port": cell.AppToolsPort}},
		"routes": append([]any{map[string]any{
			"gateways": []string{"default"},
			// The OAuth metadata lets an MCP client (Claude, ...) find the
			// cell's login on its own (E-140).
			"matches": []any{
				map[string]any{"path": map[string]any{"exact": "/mcp"}},
				map[string]any{"path": map[string]any{"pathPrefix": "/.well-known/oauth-protected-resource"}},
				map[string]any{"path": map[string]any{"pathPrefix": "/.well-known/oauth-authorization-server"}},
			},
			"backends": []any{map[string]any{"mcp": map[string]any{
				// Each request stands alone, so a gateway restart loses nothing;
				// an app that is down drops out instead of failing the rest.
				"statefulMode": "stateless",
				"failureMode":  "failOpen",
				// Tool names keep their app prefix however many apps there are.
				"prefixMode": "always",
				"targets":    targets,
			}}},
			"policies": map[string]any{
				// Reads the token's claims for the username header, which
				// runs before the MCP login check. It refuses nothing, so a
				// missing or expired token reaches that check, whose answer
				// tells the client where to log in.
				"jwtAuth": map[string]any{
					"mode":          "permissive",
					"preserveToken": true,
					"issuer":        issuer,
					"audiences":     []string{GatewayClient},
					"jwks":          jwks,
				},
				// The login check: every request needs a valid token from
				// the identity for the gateway's client. Clients register as
				// that one public client (authentik has no dynamic
				// registration).
				"mcpAuthentication": map[string]any{
					"mode":      "strict",
					"issuer":    issuer,
					"audiences": []string{GatewayClient},
					"jwks":      jwks,
					"provider":  map[string]any{"authentik": map[string]any{}},
					"clientId":  GatewayClient,
					"resourceMetadata": map[string]any{
						"resource":               "https://" + cfg.Host("mcp") + "/mcp",
						"scopesSupported":        []string{"openid", "profile", "email", "offline_access"},
						"bearerMethodsSupported": []string{"header"},
					},
				},
				"transformations": map[string]any{"request": map[string]any{
					"set":    map[string]string{strings.ToLower(proxyHeaders[0]): "jwt.preferred_username"},
					"remove": remove,
				}},
				"mcpAuthorization": map[string]any{"rules": rules},
			},
		}}, agents...),
	}
	out, err := yaml.Marshal(conf)
	return string(out), err
}

// assistantContract is the API contract cut down to the operations it
// marks for assistants (x-assistant), without servers: the gateway calls
// the API's in-cluster address.
func assistantContract() (string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(apidoc.OpenAPI, &doc); err != nil {
		return "", err
	}
	delete(doc, "servers")
	paths, _ := doc["paths"].(map[string]any)
	for path, v := range paths {
		item, _ := v.(map[string]any)
		ops := 0
		for method, op := range item {
			if !slices.Contains([]string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}, method) {
				continue
			}
			if o, _ := op.(map[string]any); o["x-assistant"] == true {
				ops++
			} else {
				delete(item, method)
			}
		}
		if ops == 0 {
			delete(paths, path)
		}
	}
	out, err := yaml.Marshal(doc)
	return string(out), err
}

// trustBundle is the public roots and, on a self-signed cell, the cell CA.
func trustBundle(systemCAs, cellCA []byte) string {
	bundle := string(systemCAs)
	if len(cellCA) > 0 {
		bundle += "\n" + string(cellCA)
	}
	return bundle
}
