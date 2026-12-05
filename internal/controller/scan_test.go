package controller

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// walkOf walks files as a source artifact's tar, names rooted at /.
func walkOf(files map[string]string) func(func(string, *tar.Header, io.Reader) error) error {
	return func(fn func(string, *tar.Header, io.Reader) error) error {
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			h := &tar.Header{Name: n, Typeflag: tar.TypeReg, Size: int64(len(files[n]))}
			if err := fn("/"+n, h, strings.NewReader(files[n])); err != nil {
				return err
			}
		}
		return nil
	}
}

// A repository of the usual shape: a Dockerfile at the top, the stack in a
// Compose file below, settings in an example file, an app in a folder.
// The scan finds them at any depth, classes the variables, keeps no
// secret's value and leaves out tests and fetched packages (E-316).
func TestScanSource(t *testing.T) {
	scan, err := scanSource(walkOf(map[string]string{
		"Dockerfile": "FROM node\n",
		"README.md":  "# Office",
		".env.example": "# The port\nPORT=3000\nOFFICE_SECRET=change-me\nOFFICE_URL=http://localhost:3000\n" +
			"GOOGLE_CLIENT_ID=\nGOOGLE_CLIENT_SECRET=\nOIDC_ISSUER=\nUNSPLASH_ACCESS_KEY=\nDATABASE_URL=postgres://office:hunter2@db/office\n",
		"deploy/docker-compose.yml": `services:
  office:
    build: {context: .., dockerfile: Dockerfile}
    ports: ["3000:3000"]
    environment:
      DATABASE_URL: postgres://office:${POSTGRES_PASSWORD:?set it}@postgres/office
      LIVEKIT_API_KEY: ${LIVEKIT_API_KEY}
    depends_on: [postgres]
  postgres:
    image: postgres:17
    volumes: [pg:/var/lib/postgresql/data]
  livekit:
    image: livekit/livekit-server:v1.13
    ports: [{target: 7882, published: 7882, protocol: udp}]
`,
		"a/b/c/d/e/f/compose.yaml":             "services:\n  deep:\n    image: nginx\n",
		"apps/api/package.json":                `{"dependencies": {"ioredis": "5", "express": "4"}}`,
		"apps/api/src/mail.ts":                 `const host = process.env.MAIL_RELAY_HOST; const k = process.env["STRIPE_SECRET_KEY"]`,
		"apps/api/src/mail.test.ts":            `process.env.ONLY_IN_TESTS`,
		"node_modules/x/.env.example":          "LEFT_OUT=1\n",
		".github/workflows/docker-compose.yml": "services:\n  ci:\n    image: alpine\n",
		"apps/web/src/index.tsx":               `import.meta.env.VITE_TITLE; process.env.NODE_ENV; process.env.ENABLE_CLIENT_SALT; process.env.PASSWORD_ITERATIONS; process.env.SSL_PRIVATE_KEY_PATH`,
		"playwright/.env.template":             "TEST_USER_PASSWORD=x\n",
		"e2e/docker-compose.yml":               "services:\n  fixture:\n    image: alpine\n",
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, f := range scan.Files {
		files = append(files, f.Kind+":"+f.Path)
	}
	if want := []string{"env:.env.example", "dockerfile:Dockerfile", "docs:README.md", "compose:deploy/docker-compose.yml",
		"language:apps/api/package.json", "compose:a/b/c/d/e/f/compose.yaml"}; !reflect.DeepEqual(files, want) {
		t.Errorf("files %v, want %v", files, want)
	}
	if len(scan.Services) != 4 || scan.Services[0].Name != "livekit" || scan.Services[1].Name != "office" || scan.Services[1].Build != "." ||
		scan.Services[0].Ports[0] != "7882:7882/udp" || scan.Services[3].Name != "deep" {
		t.Errorf("services %+v", scan.Services)
	}
	class := map[string]cellv1.ScanVariable{}
	for _, v := range scan.Variables {
		class[v.Name] = v
	}
	for name, want := range map[string]string{
		"PORT": "port", "OFFICE_SECRET": "secret", "OFFICE_URL": "url", "GOOGLE_CLIENT_ID": "credential",
		"GOOGLE_CLIENT_SECRET": "credential", "OIDC_ISSUER": "login", "UNSPLASH_ACCESS_KEY": "credential",
		"DATABASE_URL": "database", "POSTGRES_PASSWORD": "database", "LIVEKIT_API_KEY": "secret",
		"MAIL_RELAY_HOST": "mail", "STRIPE_SECRET_KEY": "credential", "VITE_TITLE": "setting",
		"ENABLE_CLIENT_SALT": "setting", "PASSWORD_ITERATIONS": "setting", "SSL_PRIVATE_KEY_PATH": "setting",
	} {
		if got := class[name].Class; got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	for _, gone := range []string{"ONLY_IN_TESTS", "LEFT_OUT", "NODE_ENV", "TEST_USER_PASSWORD"} {
		if _, ok := class[gone]; ok {
			t.Errorf("%s is in the scan", gone)
		}
	}
	// An example file names it first; Compose demands it.
	if v := class["DATABASE_URL"]; v.From[0] != ".env.example" || v.Example != "" {
		t.Errorf("DATABASE_URL %+v", v)
	}
	if v := class["POSTGRES_PASSWORD"]; !v.Required {
		t.Errorf("POSTGRES_PASSWORD %+v", v)
	}
	if class["PORT"].Example != "3000" || class["OFFICE_SECRET"].Example != "" {
		t.Errorf("examples %+v %+v", class["PORT"], class["OFFICE_SECRET"])
	}
	// No secret's value anywhere in the index.
	raw, _ := json.Marshal(scan)
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "change-me") {
		t.Errorf("a secret's value in the scan: %s", raw)
	}
	if want := []string{"mail", "oidc", "postgres", "redis"}; !reflect.DeepEqual(scan.Needs, want) {
		t.Errorf("needs %v, want %v", scan.Needs, want)
	}
	if scan.Partial {
		t.Error("partial")
	}

	// Heroku's app.json and a folder of a monorepo.
	scan, err = scanSource(walkOf(map[string]string{
		"README.md":        "outside the folder",
		"svc/app.json":     `{"env": {"SECRET_KEY_BASE": {"generator": "secret"}, "WEB_CONCURRENCY": {"value": "2", "required": false}}, "addons": ["heroku-postgresql"]}`,
		"svc/Procfile":     "web: bin/rails s",
		"other/app.json":   `{"expo": {"name": "x"}}`,
		"svc/sub/app.json": `{"expo": {"name": "x"}}`,
	}), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Files) != 2 || scan.Files[0].Kind != "procfile" || scan.Files[1].Kind != "appjson" ||
		len(scan.Variables) != 2 || scan.Variables[0].Class != "secret" || !scan.Variables[0].Required ||
		scan.Variables[1].Required || scan.Variables[1].Example != "2" || !slices.Equal(scan.Needs, []string{"postgres"}) {
		t.Errorf("app.json %+v", scan)
	}
}

// Other stacks say what an app reads and needs in their own files: Spring
// and Rails settings, Maven and .NET dependencies, Kubernetes manifests,
// Terraform, Ansible and a start script (E-316).
func TestScanStacks(t *testing.T) {
	scan, err := scanSource(walkOf(map[string]string{
		"pom.xml": "<dependency><artifactId>spring-boot-starter-data-redis</artifactId></dependency>\n" +
			"<dependency><groupId>org.postgresql</groupId><artifactId>postgresql</artifactId></dependency>",
		"src/main/resources/application.yml":  "spring:\n  datasource:\n    url: ${JDBC_URL:jdbc:postgresql://db/app}\n  mail:\n    host: ${MAIL_HOST}\nserver:\n  port: ${server.port:8080}\n",
		"api/Api.csproj":                      `<PackageReference Include="MongoDB.Driver" Version="3.0" />`,
		"k8s/deployment.yaml":                 "apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: api\n          image: ghcr.io/x/api:1\n          env:\n            - name: FEATURE_FLAGS\n              value: a\n        - name: cache\n          image: valkey/valkey:8\n",
		"k8s/notes.yaml":                      "just: notes\n",
		"infra/main.tf":                       "resource \"aws_s3_bucket\" \"files\" {}\nresource \"aws_db_instance\" \"db\" {\n  engine = \"mysql\"\n}\n",
		"ansible/playbook.yml":                "- hosts: all\n  vars:\n    token: \"{{ lookup('env', 'DEPLOY_TOKEN') }}\"\n",
		"ansible/roles/app/defaults/main.yml": "app_port: 8080\n",
		"docker/entrypoint.sh":                "#!/bin/sh\nexec app --listen \"$LISTEN_ADDR\" --data ${DATA_PATH:-/data} --home $HOME\n",
		"Makefile":                            "build:\n\tgo build\n",
		"native/CMakeLists.txt":               "find_package(PostgreSQL REQUIRED)\n",
		"native/main.cpp":                     "auto a = std::getenv(\"CPP_VAR\"); auto b = secure_getenv(\"CPP_SECURE\");",
		"dotnet/Program.cs":                   "var v = Environment.GetEnvironmentVariable(\"DOTNET_VAR\");",
		"svc/config.go":                       "type C struct { A string `env:\"GO_TAG_VAR\"` }",
		"cli/main.rs":                         "#[arg(long, env = \"RUST_CLAP\")] x: String, const V: &str = env!(\"RUST_BUILD\");",
		"web/env.ts":                          "const { JS_A, JS_B: b } = process.env; Bun.env.BUN_VAR",
		"py/settings.py":                      "SECRET = config(\"PY_DECOUPLE\")",
		"whoogle.template.env":                "SENTRY_BASE_URL=https://x\nSENTRY_DSN=\nSENTRY_AUTH_TOKEN=\nAWS_SECRET_KEY=\n",
		"lib/pkg/README.md":                   "a package",
		"nginx.conf":                          "server {}\n",
		"config/database.yml":                 "production:\n  adapter: postgresql\n  url: <%= ENV['RAILS_DB_URL'] %>\n",
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, f := range scan.Files {
		kinds[f.Path] = f.Kind
	}
	for p, want := range map[string]string{
		"src/main/resources/application.yml": "config", "config/database.yml": "config", "api/Api.csproj": "language",
		"k8s/deployment.yaml": "kubernetes", "infra/main.tf": "infra", "ansible/playbook.yml": "infra",
		"ansible/roles/app/defaults/main.yml": "infra", "docker/entrypoint.sh": "script", "Makefile": "build", "nginx.conf": "proxy",
	} {
		if kinds[p] != want {
			t.Errorf("%s is %q, want %q", p, kinds[p], want)
		}
	}
	if kinds["whoogle.template.env"] != "env" || kinds["lib/pkg/README.md"] != "" {
		t.Errorf("kinds %v", kinds)
	}
	class := map[string]string{}
	for _, v := range scan.Variables {
		class[v.Name] = v.Class
	}
	if class["SENTRY_BASE_URL"] != "url" || class["SENTRY_DSN"] != "credential" || class["SENTRY_AUTH_TOKEN"] != "credential" || class["AWS_SECRET_KEY"] != "bucket" {
		t.Errorf("classes %v", class)
	}
	if _, ok := kinds["k8s/notes.yaml"]; ok {
		t.Error("a YAML file that is no manifest is listed")
	}
	names := map[string]bool{}
	for _, v := range scan.Variables {
		names[v.Name] = true
	}
	for _, n := range []string{"JDBC_URL", "MAIL_HOST", "FEATURE_FLAGS", "DEPLOY_TOKEN", "LISTEN_ADDR", "DATA_PATH", "RAILS_DB_URL",
		"CPP_VAR", "CPP_SECURE", "DOTNET_VAR", "GO_TAG_VAR", "RUST_CLAP", "RUST_BUILD", "JS_A", "JS_B", "BUN_VAR", "PY_DECOUPLE"} {
		if !names[n] {
			t.Errorf("%s is not in the scan", n)
		}
	}
	if names["HOME"] {
		t.Error("HOME is in the scan")
	}
	if want := []string{"mail", "mongodb", "mysql", "postgres", "redis", "s3"}; !reflect.DeepEqual(scan.Needs, want) {
		t.Errorf("needs %v, want %v", scan.Needs, want)
	}
}

// The index keeps within its budget whatever a repository names: the
// code's variables go first, and it says it stopped (E-316).
func TestScanBudget(t *testing.T) {
	files := map[string]string{".env.example": "PORT=8080\n"}
	var code strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&code, "process.env.SOME_LONG_VARIABLE_NAME_OF_THE_APP_%05d\n", i)
	}
	for i := range 40 {
		files[fmt.Sprintf("src/m%02d/index.js", i)] = code.String()
	}
	scan, err := scanSource(walkOf(files), "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(scan)
	if len(raw) > maxScanIndex || !scan.Partial || scan.Variables[0].Name != "PORT" || len(scan.Variables) < 500 {
		t.Errorf("index of %d bytes, partial %v, %d variables, first %s", len(raw), scan.Partial, len(scan.Variables), scan.Variables[0].Name)
	}
}
