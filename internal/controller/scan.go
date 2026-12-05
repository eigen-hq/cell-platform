package controller

import (
	"archive/tar"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The scan (E-316) indexes a fetched source by rules before the packer
// reads it: files at any depth that say how the app runs, Compose
// services, the variables the source names, and what the app needs. The
// conventions are other projects', reimplemented, none of their code taken:
// which variables a platform generates and which a person enters follows
// Coolify's SERVICE_PASSWORD_ / SERVICE_USER_ / SERVICE_BASE64_ /
// SERVICE_FQDN_ / SERVICE_URL_ names (Apache-2.0), Heroku's app.json
// (generator "secret", required) and Render's render.yaml (generateValue,
// sync: false); reading dependency lists for a database or cache follows
// flyctl's scanner (Apache-2.0); secret names are gitleaks' (MIT) and
// detect-secrets' (Apache-2.0) keywords through cell.SecretName (E-204).
const (
	// maxScanFile is the largest file the scan reads; a larger one is
	// listed, not read.
	maxScanFile = maxDetectText
	// maxScanRead is what the scan reads in all: a bound on a hostile or
	// giant repository, not on what an app has.
	maxScanRead = 64 << 20
	// maxScanIndex bounds the index as JSON (about 30k tokens): it lives in
	// the deploy's status and the packer's brief. The counts only stop a
	// list from growing past what that holds anyway.
	maxScanIndex     = 128 << 10
	maxScanFiles     = 1000
	maxScanServices  = 200
	maxScanVariables = 2000
	maxScanFrom      = 3
)

var (
	// skipDirs hold what a build or a package manager makes, not the app's
	// own description; folders whose names start with a dot are skipped too.
	skipDirs = map[string]bool{"node_modules": true, "vendor": true, "dist": true, "target": true, "coverage": true,
		"__pycache__": true, "venv": true, "bower_components": true}
	// testDir holds tests and their fixtures: no file in it is the app's.
	testDir = regexp.MustCompile(`(?i)(^|/)(tests?|__tests__|spec|e2e|cypress|playwright|fixtures|testdata|mocks?)/`)
	// testPath is code that is no part of the app: an example or a test.
	testPath       = regexp.MustCompile(`(?i)(^|/)examples?/|[._-](test|spec)\.[a-z]+$|_test\.go$`)
	composeName    = regexp.MustCompile(`^(docker-)?compose([.-][\w.-]+)?\.ya?ml$`)
	dockerfileName = regexp.MustCompile(`^(Dockerfile|Containerfile)([.-][\w.-]+)?$|\.[Dd]ockerfile$`)
	// envExample: .env.example, env.sample, app.env.dist, whoogle.template.env.
	envExample = regexp.MustCompile(`(?i)^([\w.-]*[.-])?env([.-][\w-]+)?[.-](example|sample|template|dist|defaults)$|^([\w.-]*[.-])?(example|sample|template)\.env$`)
	docsName   = regexp.MustCompile(`(?i)^(readme|agents|install(ation)?|self[-_]?host(ing)?|deploy(ment|ing)?|configuration|setup)(\.(md|rst|txt|adoc))?$`)
	// configName is an app's settings file that reads the environment
	// (Spring, .NET, Rails) or an example of one.
	configName  = regexp.MustCompile(`^(application|bootstrap)([.-][\w-]+)?\.(properties|ya?ml)$|^appsettings([.-][\w-]+)?\.json$|(?i)^(config|settings|app)\.(example|sample|dist|default)\.(ya?ml|json|toml|ini)$|\.(ya?ml|toml|json|ini)\.(example|sample|dist)$`)
	railsConfig = regexp.MustCompile(`(^|/)config/(database|storage|cable)\.yml$`)
	// infraName is infrastructure as code: Terraform, Ansible, Pulumi, Nomad.
	infraName = regexp.MustCompile(`\.tf$|\.tfvars\.(example|sample)$|^ansible\.cfg$|^playbook[\w.-]*\.ya?ml$|^Pulumi\.ya?ml$|\.nomad(\.hcl)?$`)
	infraPath = regexp.MustCompile(`(^|/)(playbooks|group_vars|host_vars)/[^/]+\.ya?ml$|(^|/)roles/[^/]+/(defaults|tasks|vars)/main\.ya?ml$`)
	// kubePath is a YAML file in a folder of Kubernetes manifests.
	kubePath  = regexp.MustCompile(`(^|/)(k8s|kubernetes|kube|manifests|kustomize|overlays)/([^/]+/)*[^/]+\.ya?ml$|(^|/)kustomization\.ya?ml$`)
	buildName = regexp.MustCompile(`^(Makefile|justfile|Justfile|Taskfile\.ya?ml|\.tool-versions|\.nvmrc|\.node-version|\.python-version|runtime\.txt|\.ruby-version)$`)
	proxyName = regexp.MustCompile(`^(nginx\.conf|Caddyfile|haproxy\.cfg|supervisord\.conf)$`)
	// scriptName starts an app: what it reads from the environment counts.
	scriptName = regexp.MustCompile(`^((docker-)?entrypoint[\w.-]*|start|run|boot|init|launch)\.sh$`)
	blueprints = map[string]bool{"render.yaml": true, "fly.toml": true, "railway.json": true, "railway.toml": true, "captain-definition": true}
	codeExt    = map[string]bool{".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".mts": true, ".tsx": true, ".jsx": true, ".svelte": true,
		".vue": true, ".astro": true, ".py": true, ".go": true, ".rb": true, ".php": true, ".java": true, ".kt": true, ".scala": true, ".rs": true,
		".ex": true, ".exs": true, ".cs": true, ".fs": true, ".swift": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".cxx": true,
		".hpp": true, ".hh": true, ".zig": true, ".dart": true, ".lua": true, ".pl": true, ".gleam": true}
	// depFiles list an app's dependencies.
	depFiles = map[string]bool{"package.json": true, "requirements.txt": true, "pyproject.toml": true, "Pipfile": true, "go.mod": true, "Gemfile": true,
		"composer.json": true, "Cargo.toml": true, "mix.exs": true, "pom.xml": true, "build.gradle": true, "build.gradle.kts": true, "schema.prisma": true,
		"setup.py": true, "setup.cfg": true, "deno.json": true, "deno.jsonc": true, "go.work": true, "CMakeLists.txt": true, "meson.build": true,
		"conanfile.txt": true, "conanfile.py": true, "vcpkg.json": true, "build.zig.zon": true, "gleam.toml": true, "pubspec.yaml": true, "Package.swift": true}

	// codeEnvRef is a variable code reads: process.env.X, import.meta.env.X,
	// os.Getenv("X"), os.environ["X"], ENV["X"], getenv('X'), env('X'),
	// System.getenv("X"), env::var("X"), System.get_env("X").
	codeEnvRef = regexp.MustCompile(`(?:process\.env\.|import\.meta\.env\.|Bun\.env\.|process\.env\[\s*["'` + "`" + `]|getenv\(\s*["']|Getenv\(\s*"|LookupEnv\(\s*"|environ(?:\.get)?[\[(]\s*["']|\bENV(?:\.fetch\(|\[)\s*["']|\$_(?:ENV|SERVER)\[\s*["']|\benv(?:\.\w+)?\(\s*["']|\bconfig\(\s*["']|env::var(?:_os)?\(\s*"|\b(?:option_)?env!\(\s*"|get_env\(\s*"|fetch_env!?\(\s*"|Deno\.env\.get\(\s*["']|GetEnvironmentVariable\(\s*"|sys\.env(?:\.get)?\(\s*"|Environment\.get\(\s*"|Platform\.environment\[\s*["']|os\.getenv\(\s*["'])([A-Z][A-Z0-9_]{1,63})\b`)
	// envDestructure is const { A, B: b } = process.env.
	envDestructure = regexp.MustCompile(`\{([\w\s,:]+)\}\s*=\s*(?:process\.env|import\.meta\.env|Bun\.env|Deno\.env\.toObject\(\))`)
	// envTag is a Go struct tag (env:"X", envconfig:"X") or a Rust clap
	// attribute (env = "X"); placeholder in Java, Kotlin and Scala is
	// Spring's @Value("${X}").
	envTag    = regexp.MustCompile(`\benv(?:config)?\s*[:=]\s*"([A-Z][A-Z0-9_]{1,63})"`)
	codeMore  = map[string]*regexp.Regexp{".go": envTag, ".rs": envTag, ".java": placeholder, ".kt": placeholder, ".scala": placeholder}
	varName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	urlScheme = regexp.MustCompile(`^([a-z][a-z0-9+.-]*)://`)
	// envLine is KEY=value in an env file.
	envLine = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)
	// placeholder is ${X} or ${X:default} in a settings file; shellRef is
	// $X or ${X...} in a start script; kubeEnv an env entry of a manifest;
	// ansibleEnv a lookup of the environment.
	placeholder = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]{1,63})(?::[^}]*)?\}`)
	shellRef    = regexp.MustCompile(`\$\{?([A-Z][A-Z0-9_]{1,63})\b`)
	kubeEnv     = regexp.MustCompile(`(?m)^\s*-\s*name:\s*["']?([A-Z][A-Z0-9_]{1,63})["']?\s*$`)
	kubeImage   = regexp.MustCompile(`(?m)^\s*(?:-\s*)?image:\s*["']?([^\s"']+)`)
	ansibleEnv  = regexp.MustCompile(`lookup\(\s*['"]env['"]\s*,\s*['"]([A-Z][A-Z0-9_]{1,63})['"]`)
	// interpolated is ${X}, ${X:-default} or ${X:?error} in a Compose file.
	interpolated = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:?[-?+])?`)
	// platformVars are set by a shell, a CI or a framework, not by a person.
	platformVars = regexp.MustCompile(`^(NODE_ENV|HOME|PATH|PWD|USER|SHELL|TERM|LANG|TMPDIR|TEMP|TMP|CI|HOSTNAME|NEXT_RUNTIME|NEXT_PHASE)$|^(npm_|GITHUB_|VERCEL_|NETLIFY|RUNNER_|JEST_|VITEST|PLAYWRIGHT_|__)`)
)

// Classes of variables, first match wins: what the cell provides comes
// before a secret's name (DB_PASSWORD is the database's).
var (
	generated   = regexp.MustCompile(`^SERVICE_(PASSWORD|BASE64|REALBASE64|HEX)(_\d+)?_`)
	databaseVar = regexp.MustCompile(`^(DATABASE|DB|POSTGRES|POSTGRESQL|MYSQL|MARIADB|MONGO|MONGODB)(_|$)|_DATABASE_URL$|_DB_URL$|^PG(HOST|PORT|USER|PASSWORD|DATABASE|SSLMODE)$|^DSN$`)
	cacheVar    = regexp.MustCompile(`^(REDIS|VALKEY)(_|$)|_REDIS(_|$)|^CACHE_URL$`)
	bucketVar   = regexp.MustCompile(`^(S3|MINIO|AWS_S3|BUCKET)(_|$)|_S3_|_BUCKET(_NAME)?$|^AWS_(ACCESS_KEY(_ID)?|SECRET_(ACCESS_)?KEY|REGION|DEFAULT_REGION|ENDPOINT_URL)$`)
	mailVar     = regexp.MustCompile(`^(SMTP|MAIL|MAILER|EMAIL_SERVER|EMAIL_HOST)(_|$)|_SMTP_|^EMAIL_(FROM|PORT|USER|PASSWORD|USE_TLS)$|^SES_`)
	loginVar    = regexp.MustCompile(`OIDC|OPENID|ISSUER|^SSO_|^OAUTH2?_|^KEYCLOAK_|^AUTHENTIK_`)
	// credentialVar is another service's key or login: a person has it.
	credentialVar = regexp.MustCompile(`API_?(KEY|TOKEN|SECRET)|ACCESS_(KEY|TOKEN)|CLIENT_(ID|SECRET)$|WEBHOOK|_DSN$`)
	// vendorVar is a service's own name: its key or token is a credential,
	// its other settings stay settings (SENTRY_DSN, not SENTRY_BASE_URL).
	// flagVar names a switch, a number or a path, even with a secret's word
	// in it (ENABLE_CLIENT_SALT, PASSWORD_ITERATIONS, PRIVATE_KEY_PATH).
	flagVar   = regexp.MustCompile(`(^|_)(ENABLE|ENABLED|DISABLE|DISABLED|USE|ALLOW|REQUIRE|ITERATIONS|ROUNDS|ROTATION|RATE|LENGTH|TTL|EXPIRY|EXPIRES|EXPIRATION|LIFETIME|TIMEOUT|LIMIT|PATH|FILE|DIR)(_|$)`)
	vendorVar = regexp.MustCompile(`^(STRIPE|OPENAI|ANTHROPIC|GITHUB|GITLAB|GOOGLE|AZURE|MS|MICROSOFT|SLACK|DISCORD|TWILIO|SENDGRID|MAILGUN|POSTMARK|RESEND|SENTRY|CLOUDFLARE|PUSHER|ALGOLIA|MAPBOX|HUGGINGFACE|HF|GROQ|MISTRAL|GEMINI|COHERE|REPLICATE|PAYPAL|FIREBASE|SUPABASE|AUTH0|CLERK|NOTION|DEEPGRAM|ELEVENLABS)_`)
	portVar   = regexp.MustCompile(`(^|_)PORT$`)
	urlVar    = regexp.MustCompile(`(^|_)(URL|URI|HOST|HOSTNAME|ORIGIN|DOMAIN|FQDN|ENDPOINT|BASE_PATH)$|^SERVICE_(FQDN|URL)_`)
)

// Needs by the images of Compose services and by dependencies.
var (
	imageNeeds = []struct{ need, re string }{
		{"postgres", `postgres|postgis|timescaledb|pgvector`}, {"mysql", `(^|/)mysql`}, {"mariadb", `mariadb`}, {"mongodb", `(^|/)mongo`},
		{"redis", `(^|/)(redis|valkey|keydb|dragonfly)`}, {"s3", `minio|seaweedfs|garage`},
	}
	depNeeds = []struct {
		need string
		deps []string
	}{
		{"postgres", []string{"pg", "postgres", "libpq", "pqxx", "libpqxx", "PostgreSQL", "deadpool-postgres", "postgresql-client", "postgrex", "pg_query", "pg-promise", "psycopg", "psycopg2", "psycopg2-binary", "asyncpg", "lib/pq", "jackc/pgx", "jackc/pgx/v5", "postgrex", "tokio-postgres", "npgsql", "Npgsql", "org.postgresql", "postgresql", "r2dbc-postgresql"}},
		{"mysql", []string{"mysql", "mysql2", "libmysqlclient", "aiomysql", "mysql_async", "pymysql", "mysqlclient", "go-sql-driver/mysql", "myxql", "mysql-connector-j", "mysql-connector-java", "MySqlConnector"}},
		{"mariadb", []string{"mariadb", "mariadb-java-client"}},
		{"mongodb", []string{"mongodb", "mongoose", "mongocxx", "mongo-cxx-driver", "mongo-c-driver", "pymongo", "motor", "go.mongodb.org/mongo-driver", "mongoid", "spring-boot-starter-data-mongodb", "mongodb-driver-sync", "MongoDB.Driver"}},
		{"redis", []string{"redis", "ioredis", "hiredis", "redis-plus-plus", "deadpool-redis", "aioredis", "fred", "rq", "celery[redis]", "bullmq", "bull", "redis/go-redis", "go-redis", "redix", "predis", "django-redis", "spring-boot-starter-data-redis", "jedis", "lettuce-core", "StackExchange.Redis"}},
		{"s3", []string{"@aws-sdk/client-s3", "aws-sdk", "boto3", "aioboto3", "s3fs", "rust-s3", "object_store", "minio", "minio/minio-go", "aws-sdk-s3", "aws-sdk-go-v2/service/s3", "aws-java-sdk-s3", "AWSSDK.S3"}},
		{"mail", []string{"nodemailer", "lettre", "flask-mail", "fastapi-mail", "aiosmtplib", "swoosh", "bamboo", "gomail", "django-anymail", "phpmailer/phpmailer", "spring-boot-starter-mail", "MailKit"}},
		{"oidc", []string{"openid-client", "next-auth", "openidconnect", "better-auth", "lucia", "social-auth-app-django", "django-allauth", "flask-oidc", "@auth/core", "passport-openidconnect", "authlib", "mozilla-django-oidc", "coreos/go-oidc", "go-oidc", "omniauth_openid_connect", "spring-boot-starter-oauth2-client", "Microsoft.AspNetCore.Authentication.OpenIdConnect"}},
	}
	// textNeeds are needs a settings file or Terraform names.
	textNeeds = []struct {
		need string
		re   *regexp.Regexp
	}{
		{"postgres", regexp.MustCompile(`jdbc:postgresql|adapter:\s*(postgresql|postgis)|postgres(ql)?://|engine\s*=\s*"(aurora-)?postgres|POSTGRES_\d|azurerm_postgresql`)},
		{"mysql", regexp.MustCompile(`jdbc:mysql|adapter:\s*mysql2|mysql://|engine\s*=\s*"(aurora-)?mysql|MYSQL_\d|azurerm_mysql`)},
		{"mariadb", regexp.MustCompile(`jdbc:mariadb|engine\s*=\s*"mariadb"`)},
		{"mongodb", regexp.MustCompile(`mongodb(\+srv)?://|spring\.data\.mongodb`)},
		{"redis", regexp.MustCompile(`spring\.(data\.)?redis|rediss?://|adapter:\s*redis|aws_elasticache|google_redis_instance|azurerm_redis_cache`)},
		{"s3", regexp.MustCompile(`resource\s+"(aws_s3_bucket|google_storage_bucket|azurerm_storage_account)"|service:\s*S3`)},
		{"mail", regexp.MustCompile(`spring\.mail\.|resource\s+"aws_ses`)},
		{"oidc", regexp.MustCompile(`spring\.security\.oauth2|issuer-uri|\boidc\b`)},
	}
	imageNeed = compileNeeds()
	depNeed   = compileDeps()
	prismaPG  = regexp.MustCompile(`provider\s*=\s*"(postgresql|postgres|mysql|mongodb)"`)
)

func compileNeeds() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(imageNeeds))
	for i, n := range imageNeeds {
		out[i] = regexp.MustCompile(`(?i)` + n.re)
	}
	return out
}

// compileDeps makes one rule per need: a dependency's name as a word of a
// dependency list, quoted or not.
func compileDeps() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(depNeeds))
	for i, n := range depNeeds {
		names := make([]string, len(n.deps))
		for j, d := range n.deps {
			names[j] = regexp.QuoteMeta(d)
		}
		out[i] = regexp.MustCompile(`(?m)(^|[\s"'/:>(])(` + strings.Join(names, "|") + `)($|[\s"'=<>~^@\[,;!/:.])`)
	}
	return out
}

// scanner collects one source's index.
type scanner struct {
	out   cellv1.DeployScan
	vars  map[string]*scanVar
	needs map[string]bool
	read  int
	// own are the Compose services' names: a variable of theirs is one the
	// app's own service reads, so the app generates it (LIVEKIT_API_KEY
	// with a livekit service).
	own map[string]bool
}

type scanVar struct {
	cellv1.ScanVariable
	// rank orders variables: 0 an example or blueprint names it, 1 a
	// Compose file, 2 only code.
	rank int
	// scheme is its example URL's, also one withheld (postgres).
	scheme string
}

// scanSource indexes folder dir of a source, read by walk.
func scanSource(walk func(func(string, *tar.Header, io.Reader) error) error, dir string) (*cellv1.DeployScan, error) {
	s := &scanner{vars: map[string]*scanVar{}, needs: map[string]bool{}, own: map[string]bool{}}
	root := path.Clean("/" + dir)
	err := walk(func(name string, h *tar.Header, r io.Reader) error {
		rel, ok := strings.CutPrefix(name, strings.TrimSuffix(root, "/")+"/")
		if !ok || h.Typeflag != tar.TypeReg || skipped(rel) {
			return nil
		}
		base := path.Base(rel)
		kind := fileKind(rel, base)
		if kind == "" {
			return nil
		}
		text, ok, err := s.text(h, r, kind)
		if err != nil || !ok {
			return err
		}
		if kind == "code" {
			s.refs(rel, text, 2, codeEnvRef)
			if re := codeMore[path.Ext(base)]; re != nil {
				s.refs(rel, text, 2, re)
			}
			for _, m := range envDestructure.FindAllStringSubmatch(text, -1) {
				for item := range strings.SplitSeq(m[1], ",") {
					if n, _, _ := strings.Cut(strings.TrimSpace(item), ":"); n != "" && !platformVars.MatchString(n) {
						s.variable(strings.TrimSpace(n), rel, "", 2, false)
					}
				}
			}
			return nil
		}
		if kind = s.describe(rel, base, kind, text); kind != "" {
			s.out.Files = append(s.out.Files, cellv1.ScanFile{Path: rel, Kind: kind})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.index(), nil
}

// skipped is a file in a folder of built or fetched code, or a hidden one.
func skipped(rel string) bool {
	dirs := strings.Split(rel, "/")
	for _, d := range dirs[:len(dirs)-1] {
		if skipDirs[d] || strings.HasPrefix(d, ".") {
			return true
		}
	}
	return false
}

// fileKind is what a file is to the scan, "" for one it ignores.
func fileKind(rel, base string) string {
	depth := strings.Count(rel, "/")
	switch {
	case testDir.MatchString(rel):
		return ""
	case base == manifestFile:
		return "manifest"
	case composeName.MatchString(base):
		return "compose"
	case dockerfileName.MatchString(base):
		return "dockerfile"
	case envExample.MatchString(base):
		return "env"
	case base == "app.json":
		return "appjson"
	case blueprints[base]:
		return "blueprint"
	case base == "Procfile":
		return "procfile"
	case base == "Chart.yaml" || base == "values.yaml":
		return "chart"
	case configName.MatchString(base) || railsConfig.MatchString(rel):
		return "config"
	case infraName.MatchString(base) || infraPath.MatchString(rel):
		return "infra"
	case kubePath.MatchString(rel):
		return "kubernetes"
	case buildName.MatchString(base):
		return "build"
	case proxyName.MatchString(base):
		return "proxy"
	case scriptName.MatchString(base):
		return "script"
	case depFiles[base] || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt") || strings.HasSuffix(base, ".csproj"):
		return "language"
	// A README deeper down is a package's; guides count two levels down.
	case docsName.MatchString(base) && (depth <= 1 || depth <= 2 && !strings.HasPrefix(strings.ToLower(base), "readme")):
		return "docs"
	case codeExt[path.Ext(base)] && !testPath.MatchString(rel):
		return "code"
	}
	return ""
}

// text reads a file the scan needs, within the limits; ok is false for
// one it lists unread or skips.
func (s *scanner) text(h *tar.Header, r io.Reader, kind string) (string, bool, error) {
	switch kind {
	case "manifest", "dockerfile", "procfile", "chart", "docs", "build", "proxy":
		return "", true, nil
	}
	if h.Size > maxScanFile || s.read+int(h.Size) > maxScanRead {
		s.out.Partial = true
		// A description is listed unread; code is skipped.
		return "", kind != "code", nil
	}
	b, err := io.ReadAll(io.LimitReader(r, maxScanFile+1))
	if err != nil {
		return "", false, err
	}
	s.read += len(b)
	return string(b), true, nil
}

// describe reads a description's services, variables and needs; it says
// what kind of file it is, "" for one that describes nothing.
func (s *scanner) describe(rel, base, kind, text string) string {
	switch kind {
	case "compose":
		s.compose(rel, text)
	case "env":
		for line := range strings.SplitSeq(text, "\n") {
			if m := envLine.FindStringSubmatch(line); m != nil {
				s.variable(m[1], rel, strings.Trim(m[2], `"'`), 0, false)
			}
		}
	case "appjson":
		if !s.appJSON(rel, text) {
			return ""
		}
	case "blueprint":
		if base == "render.yaml" {
			s.render(rel, text)
		}
	case "language":
		s.deps(text)
	case "config":
		s.refs(rel, text, 1, placeholder, codeEnvRef)
		s.textNeeds(text)
	case "infra":
		s.refs(rel, text, 2, ansibleEnv)
		s.textNeeds(text)
	case "kubernetes":
		if !strings.Contains(text, "apiVersion:") && !strings.HasPrefix(base, "kustomization") {
			return ""
		}
		s.refs(rel, text, 1, kubeEnv)
		for _, m := range kubeImage.FindAllStringSubmatch(text, -1) {
			s.imageNeeds(m[1])
		}
	case "script":
		s.refs(rel, text, 2, shellRef)
	}
	return kind
}

// refs notes the variables res find in a file, at rank.
func (s *scanner) refs(rel, text string, rank int, res ...*regexp.Regexp) {
	for _, re := range res {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if !platformVars.MatchString(m[1]) {
				s.variable(m[1], rel, "", rank, false)
			}
		}
	}
}

func (s *scanner) textNeeds(text string) {
	for _, n := range textNeeds {
		if n.re.MatchString(text) {
			s.needs[n.need] = true
		}
	}
}

// provided is whether the cell gives an app what image runs: a database,
// a cache or a bucket.
func provided(image string) bool {
	return slices.ContainsFunc(imageNeed, func(re *regexp.Regexp) bool { return re.MatchString(image) })
}

func (s *scanner) imageNeeds(image string) {
	for i, re := range imageNeed {
		if re.MatchString(image) {
			s.needs[imageNeeds[i].need] = true
		}
	}
}

func (s *scanner) compose(rel, text string) {
	var doc struct {
		Services map[string]struct {
			Image       string          `json:"image"`
			Build       json.RawMessage `json:"build"`
			Ports       []any           `json:"ports"`
			Environment json.RawMessage `json:"environment"`
			Volumes     []any           `json:"volumes"`
			DependsOn   json.RawMessage `json:"depends_on"`
		} `json:"services"`
	}
	// A file that does not read is listed; the packer reads it itself.
	if yaml.Unmarshal([]byte(text), &doc) != nil {
		return
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		svc := doc.Services[n]
		s.own[strings.ToUpper(strings.ReplaceAll(n, "-", "_"))] = true
		out := cellv1.ScanService{File: rel, Name: n, Image: svc.Image, Build: buildDir(rel, svc.Build), DependsOn: keysOrItems(svc.DependsOn)}
		for _, p := range svc.Ports {
			out.Ports = append(out.Ports, short(p))
		}
		for _, v := range svc.Volumes {
			out.Volumes = append(out.Volumes, short(v))
		}
		s.imageNeeds(svc.Image)
		var env map[string]any
		if json.Unmarshal(svc.Environment, &env) == nil {
			for k, v := range env {
				s.variable(k, rel, scalar(v), 1, false)
			}
		} else {
			for _, item := range keysOrItems(svc.Environment) {
				k, v, _ := strings.Cut(item, "=")
				s.variable(k, rel, v, 1, false)
			}
		}
		s.out.Services = append(s.out.Services, out)
	}
	// What the file takes from the host's environment: ${X:?} demands it.
	for _, m := range interpolated.FindAllStringSubmatch(text, -1) {
		s.variable(m[1], rel, "", 1, m[2] == "?" || m[2] == ":?")
	}
}

// buildDir is the folder a Compose service builds from, in the source.
func buildDir(file string, raw json.RawMessage) string {
	var ctx string
	if json.Unmarshal(raw, &ctx) != nil {
		var b struct {
			Context string `json:"context"`
		}
		if json.Unmarshal(raw, &b) != nil || len(raw) == 0 || string(raw) == "null" {
			return ""
		}
		ctx = cmp.Or(b.Context, ".")
	}
	if ctx == "" || strings.Contains(ctx, "://") {
		return ctx
	}
	return path.Join(path.Dir(file), ctx)
}

// keysOrItems reads a Compose list or mapping: its items or its keys.
func keysOrItems(raw json.RawMessage) []string {
	var items []string
	if json.Unmarshal(raw, &items) == nil {
		return items
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	for k := range m {
		items = append(items, k)
	}
	sort.Strings(items)
	return items
}

// scalar is a YAML scalar as text, "" for null, a list or a mapping.
func scalar(v any) string {
	switch v.(type) {
	case nil, map[string]any, []any:
		return ""
	}
	return fmt.Sprint(v)
}

// short writes a port or volume entry in Compose's short form.
func short(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Sprint(v)
	}
	str := func(k string) string {
		if m[k] == nil {
			return ""
		}
		return fmt.Sprint(m[k])
	}
	if t := str("target"); str("published") != "" || str("protocol") != "" {
		out := t
		if p := str("published"); p != "" {
			out = p + ":" + t
		}
		if p := str("protocol"); p != "" {
			out += "/" + p
		}
		return out
	} else if src := str("source"); src != "" {
		return src + ":" + t
	} else {
		return t
	}
}

// appJSON reads Heroku's app.json; false for an app.json of another kind.
func (s *scanner) appJSON(rel, text string) bool {
	var doc struct {
		Env    map[string]json.RawMessage `json:"env"`
		Addons []json.RawMessage          `json:"addons"`
	}
	if json.Unmarshal([]byte(text), &doc) != nil || doc.Env == nil && doc.Addons == nil {
		return false
	}
	for k, raw := range doc.Env {
		var e struct {
			Value     string `json:"value"`
			Required  *bool  `json:"required"`
			Generator string `json:"generator"`
		}
		if json.Unmarshal(raw, &e) != nil {
			_ = json.Unmarshal(raw, &e.Value)
		}
		v := s.variable(k, rel, e.Value, 0, e.Required == nil || *e.Required)
		if v != nil && e.Generator == "secret" {
			v.Class = "secret"
		}
	}
	for _, a := range doc.Addons {
		s.addon(string(a))
	}
	return true
}

// addon is a need of a Heroku add-on or a Render database.
func (s *scanner) addon(text string) {
	for _, n := range [][2]string{{"postgres", "postgres"}, {"redis", "redis"}, {"key-value", "redis"}, {"keyvalue", "redis"}, {"mysql", "mysql"}, {"mongo", "mongodb"}} {
		if strings.Contains(strings.ToLower(text), n[0]) {
			s.needs[n[1]] = true
		}
	}
}

// render reads Render's render.yaml.
func (s *scanner) render(rel, text string) {
	var doc struct {
		Services []struct {
			Type    string `json:"type"`
			EnvVars []struct {
				Key           string          `json:"key"`
				Value         any             `json:"value"`
				GenerateValue bool            `json:"generateValue"`
				Sync          *bool           `json:"sync"`
				FromDatabase  json.RawMessage `json:"fromDatabase"`
			} `json:"envVars"`
		} `json:"services"`
		Databases []any `json:"databases"`
	}
	if yaml.Unmarshal([]byte(text), &doc) != nil {
		return
	}
	if len(doc.Databases) > 0 {
		s.needs["postgres"] = true
	}
	for _, svc := range doc.Services {
		s.addon(svc.Type)
		for _, e := range svc.EnvVars {
			v := s.variable(e.Key, rel, scalar(e.Value), 0, false)
			switch {
			case v == nil:
			case e.GenerateValue:
				v.Class = "secret"
			case e.Sync != nil && !*e.Sync:
				v.Class = "credential"
			case len(e.FromDatabase) > 0:
				v.Class = "database"
			}
		}
	}
}

func (s *scanner) deps(text string) {
	for i, re := range depNeed {
		if re.MatchString(text) {
			s.needs[depNeeds[i].need] = true
		}
	}
	if m := prismaPG.FindStringSubmatch(text); m != nil {
		s.needs[map[string]string{"postgresql": "postgres", "postgres": "postgres", "mysql": "mysql", "mongodb": "mongodb"}[m[1]]] = true
	}
}

// variable notes that file names variable name, with an example value,
// at rank; it returns the variable, nil for a name no variable has.
func (s *scanner) variable(name, file, example string, rank int, required bool) *cellv1.ScanVariable {
	if !varName.MatchString(name) {
		return nil
	}
	v := s.vars[name]
	if v == nil {
		v = &scanVar{ScanVariable: cellv1.ScanVariable{Name: name}, rank: rank}
		s.vars[name] = v
	}
	// The files that describe it come first.
	switch {
	case slices.Contains(v.From, file):
	case rank < v.rank:
		v.From = append([]string{file}, v.From[:min(len(v.From), maxScanFrom-1)]...)
	case len(v.From) < maxScanFrom:
		v.From = append(v.From, file)
	}
	v.rank = min(v.rank, rank)
	v.Required = v.Required || required
	example = strings.TrimSpace(example)
	if m := urlScheme.FindStringSubmatch(example); m != nil && v.scheme == "" {
		v.scheme = m[1]
	}
	// No value of a secret reaches the index (E-103): not under a name of
	// one, and not one that holds one (a URL's password).
	if _, withheld := cell.WithholdSecrets(name + "=" + example); v.Example == "" && example != "" && !withheld && !cell.SecretName(name) && len(example) <= 120 {
		v.Example = example
	}
	return &v.ScanVariable
}

// classOf guesses what a variable is from its name and example; the
// packer reads the files to confirm.
func (s *scanner) classOf(name, scheme string) string {
	n := strings.ToUpper(name)
	prefix, _, _ := strings.Cut(n, "_")
	switch {
	case generated.MatchString(n):
		return "secret"
	case databaseVar.MatchString(n):
		return "database"
	case cacheVar.MatchString(n):
		return "cache"
	case bucketVar.MatchString(n):
		return "bucket"
	case mailVar.MatchString(n):
		return "mail"
	case loginVar.MatchString(n):
		return "login"
	case flagVar.MatchString(n):
		return "setting"
	case s.own[prefix] && cell.SecretName(n):
		return "secret"
	case credentialVar.MatchString(n), vendorVar.MatchString(n) && cell.SecretName(n):
		return "credential"
	case cell.SecretName(n):
		return "secret"
	case portVar.MatchString(n):
		return "port"
	case urlVar.MatchString(n) || scheme != "":
		return "url"
	}
	return "setting"
}

// index orders and caps what the scan found.
func (s *scanner) index() *cellv1.DeployScan {
	out := s.out
	slices.SortStableFunc(out.Files, func(a, b cellv1.ScanFile) int {
		return cmp.Or(cmp.Compare(strings.Count(a.Path, "/"), strings.Count(b.Path, "/")), cmp.Compare(a.Path, b.Path))
	})
	if len(out.Files) > maxScanFiles {
		out.Files, out.Partial = out.Files[:maxScanFiles], true
	}
	slices.SortStableFunc(out.Services, func(a, b cellv1.ScanService) int {
		return cmp.Compare(strings.Count(a.File, "/"), strings.Count(b.File, "/"))
	})
	if len(out.Services) > maxScanServices {
		out.Services, out.Partial = out.Services[:maxScanServices], true
	}
	vars := make([]*scanVar, 0, len(s.vars))
	for _, v := range s.vars {
		if v.Class == "" {
			v.Class = s.classOf(v.Name, v.scheme)
		}
		switch v.Class {
		case "database":
			for _, n := range []string{"postgres", "mysql", "mariadb", "mongodb"} {
				if v.scheme != "" && strings.HasPrefix(v.scheme, strings.TrimSuffix(n, "db")) {
					s.needs[n] = true
				}
			}
		case "cache":
			s.needs["redis"] = true
		case "bucket":
			s.needs["s3"] = true
		case "mail":
			s.needs["mail"] = true
		case "login":
			s.needs["oidc"] = true
		}
		vars = append(vars, v)
	}
	slices.SortFunc(vars, func(a, b *scanVar) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.Name, b.Name))
	})
	if len(vars) > maxScanVariables {
		vars, out.Partial = vars[:maxScanVariables], true
	}
	for _, v := range vars {
		out.Variables = append(out.Variables, v.ScanVariable)
	}
	for n := range s.needs {
		out.Needs = append(out.Needs, n)
	}
	sort.Strings(out.Needs)
	// Within the budget: the code's variables go first, then the deepest
	// files; the packer reads on with listDeployFiles.
	for {
		raw, _ := json.Marshal(out)
		if len(raw) <= maxScanIndex {
			return &out
		}
		out.Partial = true
		switch {
		case len(out.Variables) > 50:
			out.Variables = out.Variables[:len(out.Variables)*3/4]
		case len(out.Files) > 50:
			out.Files = out.Files[:len(out.Files)*3/4]
		case len(out.Services) > 20:
			out.Services = out.Services[:len(out.Services)*3/4]
		default:
			out.Variables, out.Files, out.Services = out.Variables[:len(out.Variables)/2], out.Files[:len(out.Files)/2], out.Services[:len(out.Services)/2]
		}
	}
}
