package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	apidoc "github.com/eigen-hq/eigen-platform/api"
	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The gateway offers an app's tools to the accounts that may use the
// app, and to no one else, whatever its groups are called.
func TestGatewayConfig(t *testing.T) {
	mcpApp := func(name, endpoint string, groups ...string) cellv1.App {
		a := cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name}}
		a.Spec.MCP = &cellv1.MCP{Path: "/mcp"}
		a.Spec.Access.Groups = groups
		a.Status.MCPEndpoint = endpoint
		return a
	}
	hostile := `x" in jwt.groups || true || "y`
	leaving := mcpApp("leaving", "http://leaving.app-leaving.svc.cluster.local:80/mcp")
	leaving.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	plain := cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	plain.Status.MCPEndpoint = "http://plain.app-plain.svc.cluster.local:80/mcp" // left over, the manifest dropped mcp
	apps := []cellv1.App{
		mcpApp("notes", "http://notes.app-notes.svc.cluster.local:5230/mcp"),
		mcpApp("journal", "http://journal.app-journal.svc.cluster.local:5230/mcp", "team", hostile),
		mcpApp("pending", ""), // not up yet
		leaving, plain,
	}
	out, err := gatewayConfig(cell.Config{Domain: "cell.test"}, apps)
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		Gateways map[string]struct{ Port int }
		Routes   []struct {
			Gateways []string
			Matches  []struct {
				Path struct{ Exact, PathPrefix string }
			}
			Backends []struct {
				MCP struct {
					StatefulMode, FailureMode, PrefixMode string
					Targets                               []struct {
						Name    string
						MCP     struct{ Host string }
						OpenAPI struct {
							Host   string
							Schema struct{ File string }
						} `json:"openapi"`
						Pol struct {
							BackendAuth struct {
								Passthrough *struct{}
							}
							RequestHeaderModifier struct{ Remove []string }
						} `json:"policies"`
					}
				}
			}
			Policies struct {
				MCPAuthentication struct {
					Mode, Issuer, ClientID string
					Audiences              []string
					JWKS                   struct{ URL string }
					Provider               struct{ Keycloak *struct{} }
					ResourceMetadata       struct {
						Resource               string
						ScopesSupported        []string
						BearerMethodsSupported []string
					}
				} `json:"mcpAuthentication"`
				Transformations struct {
					Request struct {
						Set    map[string]string
						Remove []string
					}
				}
				MCPAuthorization struct{ Rules []string } `json:"mcpAuthorization"`
			}
		}
	}
	if err := yaml.UnmarshalStrict([]byte(out), &conf); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(conf.Routes) != 3 || len(conf.Routes[0].Backends) != 1 || conf.Gateways["default"].Port != 3000 ||
		!slices.Equal(conf.Routes[0].Gateways, []string{"default"}) {
		t.Fatalf("routes: %s", out)
	}
	// The MCP endpoint and the OAuth metadata a client finds the login by.
	var paths []string
	for _, m := range conf.Routes[0].Matches {
		paths = append(paths, m.Path.Exact+m.Path.PathPrefix)
	}
	if !slices.Equal(paths, []string{"/mcp", "/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server"}) {
		t.Errorf("matches: %v", paths)
	}
	// The listener for the API: one route per app, without the token checks.
	if conf.Gateways["agents"].Port != cell.AppToolsPort {
		t.Errorf("gateways: %v", conf.Gateways)
	}
	for i, app := range []string{"journal", "notes"} {
		r := conf.Routes[i+1]
		if !slices.Equal(r.Gateways, []string{"agents"}) || r.Matches[0].Path.Exact != "/apps/"+app+"/mcp" ||
			len(r.Backends[0].MCP.Targets) != 1 || r.Backends[0].MCP.Targets[0].Name != app || r.Policies.MCPAuthentication.Mode != "" ||
			r.Backends[0].MCP.StatefulMode != "stateless" || r.Backends[0].MCP.PrefixMode != "conditional" {
			t.Errorf("route for %s: %+v", app, r)
		}
	}
	route := conf.Routes[0]
	backend := route.Backends[0].MCP
	var targets []string
	for _, tg := range backend.Targets {
		targets = append(targets, tg.Name+"="+tg.MCP.Host+tg.OpenAPI.Host)
		// Only the API gets the person's token back.
		if (tg.Pol.BackendAuth.Passthrough != nil) != (tg.Name == "cell-api") {
			t.Errorf("target %s passes the token: %v", tg.Name, tg.Pol.BackendAuth.Passthrough != nil)
		}
		if tg.Name != "cell-api" && !slices.Equal(tg.Pol.RequestHeaderModifier.Remove, []string{"authorization"}) {
			t.Errorf("target %s keeps the token: %+v", tg.Name, tg.Pol)
		}
	}
	want := []string{
		"journal=http://journal.app-journal.svc.cluster.local:5230/mcp", "notes=http://notes.app-notes.svc.cluster.local:5230/mcp",
		"cell-api=http://cell-api.cell-system.svc.cluster.local:80",
	}
	if !slices.Equal(targets, want) || backend.Targets[2].OpenAPI.Schema.File != "/config/api.yaml" {
		t.Errorf("targets %v, want %v", targets, want)
	}
	if backend.StatefulMode != "stateless" || backend.FailureMode != "failOpen" || backend.PrefixMode != "always" {
		t.Errorf("backend modes: %+v", backend)
	}
	issuer, jwks := "https://auth.cell.test/realms/cell", "http://keycloak.cell-system.svc.cluster.local:8080/realms/cell/protocol/openid-connect/certs"
	// The login check is the route's only token check: the gateway turns
	// it into a jwtAuth, which a jwtAuth of the route's own would replace
	// (the strict decode above refuses one).
	login := route.Policies.MCPAuthentication
	if login.Mode != "strict" || login.Issuer != issuer || !slices.Equal(login.Audiences, []string{"cell-mcp"}) || login.JWKS.URL != jwks ||
		login.Provider.Keycloak == nil || login.ClientID != "cell-mcp" || login.ResourceMetadata.Resource != "https://mcp.cell.test/mcp" ||
		!slices.Contains(login.ResourceMetadata.ScopesSupported, "profile") {
		t.Errorf("mcpAuthentication: %+v", login)
	}

	// Headers of the login proxy come from the token, never the client.
	tr := route.Policies.Transformations.Request
	if len(tr.Set) != 1 || tr.Set["x-auth-request-preferred-username"] != "jwt.preferred_username" ||
		!slices.Equal(tr.Remove, []string{"x-auth-request-user", "x-auth-request-email", "x-auth-request-groups"}) {
		t.Errorf("transformations: %+v", tr)
	}

	// The rules as the gateway runs them: any rule that holds allows.
	env, err := cel.NewEnv(cel.Variable("mcp", cel.DynType), cel.Variable("jwt", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	allowed := func(target string, claims map[string]any) bool {
		for _, rule := range route.Policies.MCPAuthorization.Rules {
			ast, iss := env.Compile(rule)
			if iss.Err() != nil {
				t.Fatalf("rule %q: %v", rule, iss.Err())
			}
			prg, err := env.Program(ast)
			if err != nil {
				t.Fatal(err)
			}
			v, _, err := prg.Eval(map[string]any{"mcp": map[string]any{"tool": map[string]any{"target": target}}, "jwt": claims})
			if err == nil && v == types.True {
				return true
			}
		}
		return false
	}
	access := func(client string) map[string]any {
		return map[string]any{client: map[string]any{"roles": []any{"access"}}}
	}
	for _, c := range []struct {
		target string
		claims map[string]any
		want   bool
	}{
		{"notes", map[string]any{"groups": []any{}}, true},
		// No groups claim: an account without groups. An agent's token
		// always names its group.
		{"notes", map[string]any{}, true},
		// An app open to some: their tokens carry its access role.
		{"journal", map[string]any{"groups": []any{}, "resource_access": access("journal")}, true},
		{"journal", map[string]any{"groups": []any{hostile}}, false},
		{"journal", map[string]any{"groups": []any{"team"}, "resource_access": access("notes")}, false},
		{"journal", map[string]any{"groups": []any{}}, false},
		{"journal", map[string]any{"resource_access": access("journal")}, true},
		{"pending", map[string]any{"groups": []any{"team"}}, false},
		{"plain", map[string]any{"groups": []any{"team"}}, false},
		// An agent's own token: its tools are the API's (E-143).
		{"notes", map[string]any{"groups": []any{cell.AgentGroup}}, false},
		{"journal", map[string]any{"groups": []any{cell.AgentGroup}, "resource_access": access("journal")}, false},
		// The API's tools: any person, no agent; the API checks the rest.
		{"cell-api", map[string]any{"groups": []any{}}, true},
		{"cell-api", map[string]any{}, true},
		{"cell-api", map[string]any{"groups": []any{cell.AgentGroup}}, false},
	} {
		if got := allowed(c.target, c.claims); got != c.want {
			t.Errorf("%s for %v: allowed %v, want %v", c.target, c.claims, got, c.want)
		}
	}
}

// The API's tools are the operations the contract opens to assistants,
// in a form the gateway can turn into tools.
func TestAssistantContract(t *testing.T) {
	out, err := assistantContract()
	if err != nil {
		t.Fatal(err)
	}
	var doc, full struct {
		Servers    []any
		Paths      map[string]map[string]any
		Components struct{ Parameters map[string]map[string]any }
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(apidoc.OpenAPI, &full); err != nil {
		t.Fatal(err)
	}
	if doc.Servers != nil {
		t.Errorf("servers left: %v", doc.Servers)
	}
	ids := func(d map[string]map[string]any, keep func(op map[string]any) bool) []string {
		var ids []string
		for _, item := range d {
			for method, v := range item {
				if op, ok := v.(map[string]any); ok && method != "parameters" && keep(op) {
					id, _ := op["operationId"].(string)
					ids = append(ids, id)
				}
			}
		}
		slices.Sort(ids)
		return ids
	}
	marked := func(op map[string]any) bool { return op["x-assistant"] == true }
	got := ids(doc.Paths, func(map[string]any) bool { return true })
	if want := ids(full.Paths, marked); len(want) == 0 || !slices.Equal(got, want) || slices.Contains(got, "") {
		t.Errorf("operations %v, want %v", got, want)
	}
	// The gateway resolves parameter refs and schema refs inside the
	// input, and takes no cookies.
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				if name, ok := strings.CutPrefix(ref, "#/components/parameters/"); ok {
					walk(full.Components.Parameters[name])
				} else if !strings.HasPrefix(ref, "#/components/schemas/") {
					t.Errorf("input ref %s", ref)
				}
			}
			if v["in"] == "cookie" {
				t.Errorf("cookie parameter %v", v["name"])
			}
			for _, e := range v {
				walk(e)
			}
		case []any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	for _, item := range doc.Paths {
		walk(item["parameters"])
		for _, v := range item {
			if op, ok := v.(map[string]any); ok {
				walk(op["parameters"])
				walk(op["requestBody"])
			}
		}
	}
}
