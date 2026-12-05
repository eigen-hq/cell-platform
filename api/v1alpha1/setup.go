package v1alpha1

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// DeploySetup is what the person chose for the app when they started its
// deploy, in the console's words (E-255): the building blocks the cell runs
// for it, how people sign in and reach it, its storage, its settings and
// the secrets they enter. The operator applies it to every manifest of the
// deploy, the found one and the packer's, before the personal profile; a
// deploy run again carries it on. A block left out keeps what the manifest
// has; a list entry adds to the manifest's or replaces its entry of the same
// key, and one marked remove takes it away.
type DeploySetup struct {
	// Database is a database of the app's own, PostgreSQL unless Engine
	// names mariadb or mysql (E-301); Env names the variable that gets its
	// URL (default DATABASE_URL).
	// +optional
	Database *SetupBlock `json:"database,omitempty"`
	// Cache is a Valkey (Redis protocol) of the app's own; Env names the
	// variable that gets its URL (default REDIS_URL).
	// +optional
	Cache *SetupBlock `json:"cache,omitempty"`
	// Bucket is an S3 bucket of the app's own (E-300): Env names the
	// variable that gets its endpoint (default AWS_ENDPOINT_URL); the
	// bucket's name goes to S3_BUCKET, the region to AWS_REGION and the key
	// to AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.
	// +optional
	Bucket *SetupBlock `json:"bucket,omitempty"`
	// Turn is the cell's TURN server for calls (E-252): Env gets the STUN
	// and TURN servers as a JSON list of RTCIceServer (default
	// TURN_ICE_SERVERS), KeyEnv the shared secret for time-limited
	// credentials (default TURN_SECRET).
	// +optional
	Turn *SetupBlock `json:"turn,omitempty"`
	// Models is the cell's model gateway with a key of the app's own: Env
	// gets its OpenAI-compatible URL (default OPENAI_BASE_URL), KeyEnv the
	// key (default OPENAI_API_KEY).
	// +optional
	Models *SetupBlock `json:"models,omitempty"`
	// Login is how people sign in: proxy (the cell's login in front of the
	// app), oidc (the app signs people in with the cell's accounts) or none
	// (open; the app has a login of its own or none).
	// +kubebuilder:validation:Enum=proxy;oidc;none
	// +optional
	Login string `json:"login,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Ports []SetupPort `json:"ports,omitempty"`
	// +kubebuilder:validation:MaxItems=4
	// +optional
	Hosts []SetupHost `json:"hosts,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Storage []SetupStorage `json:"storage,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Settings []SetupSetting `json:"settings,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Secrets []SetupSecret `json:"secrets,omitempty"`
}

// SetupBlock switches a building block on or off and names the variables
// the app reads it from.
type SetupBlock struct {
	Use bool `json:"use"`
	// Engine of the database block: postgres (default), mariadb or mysql.
	// +kubebuilder:validation:Enum=postgres;mariadb;mysql
	// +optional
	Engine string `json:"engine,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Env string `json:"env,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	KeyEnv string `json:"keyEnv,omitempty"`
}

// SetupPort is a port of the cell's address for the app (E-214).
type SetupPort struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +kubebuilder:validation:Enum=TCP;UDP
	// +kubebuilder:default=TCP
	Protocol corev1.Protocol `json:"protocol,omitempty"`
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Description string `json:"description,omitempty"`
	// +optional
	Remove bool `json:"remove,omitempty"`
}

// SetupHost is one more name of the cell's domain for the app (E-228).
type SetupHost struct {
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Subdomain string `json:"subdomain"`
	// +kubebuilder:validation:Enum=http;tcp
	// +kubebuilder:default=http
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
	// +optional
	Remove bool `json:"remove,omitempty"`
}

// SetupStorage is a folder of the app kept across restarts and backed up.
type SetupStorage struct {
	// +kubebuilder:validation:Pattern=`^/[^\x00]*$`
	// +kubebuilder:validation:MaxLength=200
	Path string `json:"path"`
	// Size, default 1Gi.
	// +optional
	Size resource.Quantity `json:"size,omitempty"`
	// +optional
	Remove bool `json:"remove,omitempty"`
}

// SetupSetting is a setting the app reads from its environment.
type SetupSetting struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Value string `json:"value,omitempty"`
	// +optional
	Remove bool `json:"remove,omitempty"`
}

// SetupSecret is a value only a person knows, entered write-only once the
// deploy started (E-199).
type SetupSecret struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Description string `json:"description,omitempty"`
	// +optional
	Remove bool `json:"remove,omitempty"`
}

// The variables a block wires when the person names none.
const (
	DefaultDatabaseEnv = "DATABASE_URL"
	DefaultCacheEnv    = "REDIS_URL"
	DefaultBucketEnv   = "AWS_ENDPOINT_URL"
	DefaultTurnEnv     = "TURN_ICE_SERVERS"
	DefaultTurnKeyEnv  = "TURN_SECRET"
	DefaultModelsEnv   = "OPENAI_BASE_URL"
	DefaultModelsKey   = "OPENAI_API_KEY"
)

// secretRef reads key of the Secret a template names.
func secretRef(name, tmpl, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: tmpl}, Key: key}}}
}

// blockEnv is what a block hands the app: the variables it adds, in the
// order Kubernetes expands them (a password before the URL that uses it).
func blockEnv(block string, b *SetupBlock) []corev1.EnvVar {
	or := func(s, def string) string {
		if s != "" {
			return s
		}
		return def
	}
	switch block {
	case "database":
		return []corev1.EnvVar{
			secretRef("CELL_DATABASE_PASSWORD", "{{ .database.secretName }}", "password"),
			{Name: or(b.Env, DefaultDatabaseEnv), Value: "{{ .database.scheme }}://{{ .database.user }}:$(CELL_DATABASE_PASSWORD)@{{ .database.host }}:{{ .database.port }}/{{ .database.name }}"},
		}
	case "cache":
		return []corev1.EnvVar{
			secretRef("CELL_CACHE_PASSWORD", "{{ .cache.secretName }}", "password"),
			{Name: or(b.Env, DefaultCacheEnv), Value: "redis://:$(CELL_CACHE_PASSWORD)@{{ .cache.host }}:{{ .cache.port }}"},
		}
	case "bucket":
		return []corev1.EnvVar{
			{Name: or(b.Env, DefaultBucketEnv), Value: "{{ .bucket.url }}"},
			{Name: "S3_BUCKET", Value: "{{ .bucket.name }}"},
			{Name: "AWS_REGION", Value: "{{ .bucket.region }}"},
			secretRef("AWS_ACCESS_KEY_ID", "{{ .bucket.secretName }}", "accessKeyId"),
			secretRef("AWS_SECRET_ACCESS_KEY", "{{ .bucket.secretName }}", "secretAccessKey"),
		}
	case "turn":
		return []corev1.EnvVar{
			{Name: or(b.Env, DefaultTurnEnv), Value: "{{ .turn.iceServers }}"},
			secretRef(or(b.KeyEnv, DefaultTurnKeyEnv), "{{ .turn.secretName }}", "secret"),
		}
	case "models":
		return []corev1.EnvVar{
			{Name: or(b.Env, DefaultModelsEnv), Value: "{{ .models.openaiUrl }}"},
			secretRef(or(b.KeyEnv, DefaultModelsKey), "{{ .models.secretName }}", "apiKey"),
		}
	}
	return nil
}

// refersTo tells whether e reads the template values of a block.
func refersTo(e corev1.EnvVar, block string) bool {
	mark := "{{ ." + block + "."
	if strings.Contains(e.Value, mark) {
		return true
	}
	f := e.ValueFrom
	return f != nil && f.SecretKeyRef != nil && strings.Contains(f.SecretKeyRef.Name, mark) ||
		e.Name == "CELL_"+strings.ToUpper(block)+"_PASSWORD"
}

// Apply writes the setup into spec. Variables go to an image app only (a
// chart reads its values from templates of its own); a variable the
// manifest sets already stays as the manifest has it.
func (s *DeploySetup) Apply(spec *AppSpec) {
	if s == nil {
		return
	}
	img := spec.Source.Image
	wire := func(block string, b *SetupBlock, on func(bool)) {
		if b == nil {
			return
		}
		on(b.Use)
		if img == nil {
			return
		}
		if !b.Use {
			img.Env = slices.DeleteFunc(img.Env, func(e corev1.EnvVar) bool { return refersTo(e, block) })
			return
		}
		for _, e := range blockEnv(block, b) {
			if !slices.ContainsFunc(img.Env, func(x corev1.EnvVar) bool { return x.Name == e.Name }) {
				img.Env = append(img.Env, e)
			}
		}
	}
	wire("database", s.Database, func(on bool) {
		switch {
		case !on:
			spec.Needs.Database = nil
		case spec.Needs.Database == nil:
			spec.Needs.Database = &Database{Engine: cmp.Or(s.Database.Engine, "postgres")}
		case s.Database.Engine != "":
			spec.Needs.Database.Engine = s.Database.Engine
		}
	})
	wire("bucket", s.Bucket, func(on bool) { spec.Needs.Bucket = on })
	wire("cache", s.Cache, func(on bool) {
		if !on {
			spec.Needs.Cache = nil
		} else if spec.Needs.Cache == nil {
			spec.Needs.Cache = &Cache{}
		}
	})
	wire("turn", s.Turn, func(on bool) { spec.Needs.Turn = on })
	wire("models", s.Models, func(on bool) {
		if !on {
			spec.Needs.Models = ""
		} else if spec.Needs.Models == "" {
			spec.Needs.Models = "default"
		}
	})
	if s.Login != "" {
		spec.Access.Auth.Mode = s.Login
	}
	for _, p := range s.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = corev1.ProtocolTCP
		}
		at := slices.IndexFunc(spec.Access.Ports, func(x Port) bool {
			return x.Port == p.Port && (x.Protocol == proto || x.Protocol == "" && proto == corev1.ProtocolTCP)
		})
		port := Port{Name: strings.ToLower(string(proto)) + "-" + fmt.Sprint(p.Port), Port: p.Port, Protocol: proto, Description: p.Description}
		spec.Access.Ports = put(spec.Access.Ports, at, port, p.Remove, func(old Port) Port {
			old.Description = p.Description
			return old
		})
	}
	for _, h := range s.Hosts {
		at := slices.IndexFunc(spec.Access.Hosts, func(x Host) bool { return x.Subdomain == h.Subdomain })
		kind := h.Kind
		if kind == "" {
			kind = "http"
		}
		host := Host{Name: hostName(h.Subdomain, spec.Access.Hosts), Subdomain: h.Subdomain, Kind: kind, Port: h.Port}
		spec.Access.Hosts = put(spec.Access.Hosts, at, host, h.Remove, func(old Host) Host {
			old.Kind, old.Port = kind, h.Port
			return old
		})
	}
	for _, v := range s.Storage {
		at := slices.IndexFunc(spec.Needs.Volumes, func(x Volume) bool { return x.MountPath == v.Path })
		size := v.Size
		if size.IsZero() {
			size = resource.MustParse("1Gi")
		}
		vol := Volume{Name: volumeName(v.Path, spec.Needs.Volumes), Size: size, MountPath: v.Path}
		spec.Needs.Volumes = put(spec.Needs.Volumes, at, vol, v.Remove, func(old Volume) Volume {
			// The size of a volume stays (resizing is not supported).
			return old
		})
	}
	for _, c := range s.Secrets {
		at := slices.IndexFunc(spec.Needs.Credentials, func(x Credential) bool { return x.Name == c.Name })
		spec.Needs.Credentials = put(spec.Needs.Credentials, at, Credential{Name: c.Name, Description: c.Description}, c.Remove, func(old Credential) Credential {
			old.Description = c.Description
			return old
		})
	}
	if img == nil {
		return
	}
	for _, e := range s.Settings {
		at := slices.IndexFunc(img.Env, func(x corev1.EnvVar) bool { return x.Name == e.Name })
		img.Env = put(img.Env, at, corev1.EnvVar{Name: e.Name, Value: e.Value}, e.Remove, func(corev1.EnvVar) corev1.EnvVar {
			return corev1.EnvVar{Name: e.Name, Value: e.Value}
		})
	}
}

// put adds item to list, replaces the entry at with keep(entry), or takes
// it away.
func put[T any](list []T, at int, item T, remove bool, keep func(T) T) []T {
	switch {
	case remove && at >= 0:
		return slices.Delete(list, at, at+1)
	case remove:
		return list
	case at >= 0:
		list[at] = keep(list[at])
		return list
	}
	return append(list, item)
}

var notName = regexp.MustCompile(`[^a-z0-9]+`)

// volumeName is a name for the volume at path that no other volume has.
func volumeName(path string, vols []Volume) string {
	base := strings.Trim(notName.ReplaceAllString(strings.ToLower(path), "-"), "-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "data-" + base
	}
	base = strings.TrimRight(base[:min(len(base), 56)], "-")
	name := base
	for i := 2; slices.ContainsFunc(vols, func(v Volume) bool { return v.Name == name }); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// hostName is a template name for the host at subdomain that no other host
// of the app has: letters and digits, at most 15.
func hostName(sub string, hosts []Host) string {
	base := strings.ReplaceAll(sub, "-", "")
	base = base[:min(len(base), 13)]
	name := base
	for i := 2; slices.ContainsFunc(hosts, func(h Host) bool { return h.Name == name }); i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	return name
}

// SetupOf describes spec in the setup's words, so a person starts from what
// the manifest has: its blocks, login, ports, hosts, storage, plain
// settings and secrets.
func SetupOf(spec *AppSpec) *DeploySetup {
	s := &DeploySetup{
		Database: &SetupBlock{Use: spec.Needs.Database != nil},
		Cache:    &SetupBlock{Use: spec.Needs.Cache != nil},
		Bucket:   &SetupBlock{Use: spec.Needs.Bucket},
		Turn:     &SetupBlock{Use: spec.Needs.Turn},
		Models:   &SetupBlock{Use: spec.Needs.Models != ""},
		Login:    spec.Access.Auth.Mode,
	}
	if db := spec.Needs.Database; db != nil {
		s.Database.Engine = db.Engine
	}
	for _, p := range spec.Access.Ports {
		s.Ports = append(s.Ports, SetupPort{Port: p.Port, Protocol: p.Protocol, Description: p.Description})
	}
	for _, h := range spec.Access.Hosts {
		s.Hosts = append(s.Hosts, SetupHost{Subdomain: h.Subdomain, Kind: h.Kind, Port: h.Port})
	}
	for _, v := range spec.Needs.Volumes {
		if v.MountPath != "" {
			s.Storage = append(s.Storage, SetupStorage{Path: v.MountPath, Size: v.Size})
		}
	}
	if img := spec.Source.Image; img != nil {
		for _, e := range img.Env {
			// Only what a person typed: no wiring of a block, no secret.
			if e.ValueFrom == nil && !strings.Contains(e.Value, "{{") && !strings.Contains(e.Value, "$(") {
				s.Settings = append(s.Settings, SetupSetting{Name: e.Name, Value: e.Value})
			}
		}
	}
	for _, c := range spec.Needs.Credentials {
		s.Secrets = append(s.Secrets, SetupSecret{Name: c.Name, Description: c.Description})
	}
	return s
}

// scanURLVar names a variable that takes a whole connection URL.
var scanURLVar = regexp.MustCompile(`(^|_)(URL|URI|DSN)$`)

// Setup is what a scan says for sure an app built from its source needs
// (E-319): a database only when the source names one engine and an example
// or Compose file sets a URL variable of the database, a cache likewise.
// Never the login: a source that can sign in with OpenID Connect still runs
// behind the cell's login until the packer or a person wires it.
func (s *DeployScan) Setup() *DeploySetup {
	if s == nil {
		return nil
	}
	described := map[string]bool{}
	for _, f := range s.Files {
		switch f.Kind {
		case "env", "appjson", "blueprint", "compose", "config":
			described[f.Path] = true
		}
	}
	urlOf := func(class string) string {
		found := ""
		for _, v := range s.Variables {
			if v.Class == class && scanURLVar.MatchString(v.Name) && slices.ContainsFunc(v.From, func(p string) bool { return described[p] }) {
				if v.Name == "DATABASE_URL" || v.Name == "REDIS_URL" {
					return v.Name
				}
				found = cmp.Or(found, v.Name)
			}
		}
		return found
	}
	var out DeploySetup
	var engines []string
	for _, n := range s.Needs {
		if n == "postgres" || n == "mysql" || n == "mariadb" {
			engines = append(engines, n)
		}
	}
	if env := urlOf("database"); len(engines) == 1 && env != "" {
		out.Database = &SetupBlock{Use: true, Engine: engines[0], Env: env}
	}
	if env := urlOf("cache"); slices.Contains(s.Needs, "redis") && env != "" {
		out.Cache = &SetupBlock{Use: true, Env: env}
	}
	if out.Database == nil && out.Cache == nil {
		return nil
	}
	return &out
}

// Merged is s with over on top (E-319): a block or the login over names
// replaces s's, and a list entry over names replaces s's of the same port,
// subdomain, path or name. An adjusted start keeps what was chosen before.
func (s *DeploySetup) Merged(over *DeploySetup) *DeploySetup {
	if s == nil {
		return over
	}
	if over == nil {
		return s
	}
	out := *s
	out.Database, out.Cache, out.Bucket = cmp.Or(over.Database, s.Database), cmp.Or(over.Cache, s.Cache), cmp.Or(over.Bucket, s.Bucket)
	out.Turn, out.Models, out.Login = cmp.Or(over.Turn, s.Turn), cmp.Or(over.Models, s.Models), cmp.Or(over.Login, s.Login)
	out.Ports = mergeBy(s.Ports, over.Ports, func(p SetupPort) string { return fmt.Sprint(p.Port, "/", cmp.Or(p.Protocol, corev1.ProtocolTCP)) })
	out.Hosts = mergeBy(s.Hosts, over.Hosts, func(h SetupHost) string { return h.Subdomain })
	out.Storage = mergeBy(s.Storage, over.Storage, func(v SetupStorage) string { return v.Path })
	out.Settings = mergeBy(s.Settings, over.Settings, func(e SetupSetting) string { return e.Name })
	out.Secrets = mergeBy(s.Secrets, over.Secrets, func(e SetupSecret) string { return e.Name })
	return &out
}

func mergeBy[T any](old, over []T, key func(T) string) []T {
	out := slices.DeleteFunc(slices.Clone(old), func(o T) bool {
		return slices.ContainsFunc(over, func(n T) bool { return key(n) == key(o) })
	})
	return append(out, over...)
}
