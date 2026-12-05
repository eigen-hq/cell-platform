package v1alpha1

import (
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func envNames(env []corev1.EnvVar) []string {
	var out []string
	for _, e := range env {
		out = append(out, e.Name)
	}
	return out
}

// A setup switches blocks with their variables, keeps what the manifest
// sets, and adds, replaces and removes list entries by their key (E-255).
func TestSetupApply(t *testing.T) {
	spec := AppSpec{
		Source: Source{Image: &ImageSource{Repository: "example/app", Env: []corev1.EnvVar{
			{Name: "DATABASE_URL", Value: "kept"},
			{Name: "REDIS_HOST", Value: "{{ .cache.host }}"},
			{Name: "REDIS_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "{{ .cache.secretName }}"}, Key: "password"}}},
			{Name: "TZ", Value: "UTC"},
			{Name: "OLD", Value: "1"},
		}}},
		Needs:  Needs{Cache: &Cache{}, Volumes: []Volume{{Name: "data", Size: resource.MustParse("1Gi"), MountPath: "/data"}}},
		Access: Access{Auth: Auth{Mode: "proxy"}, Ports: []Port{{Name: "media", Port: 7882, Protocol: corev1.ProtocolUDP}}},
	}
	(&DeploySetup{
		Database: &SetupBlock{Use: true},
		Cache:    &SetupBlock{Use: false},
		Turn:     &SetupBlock{Use: true, Env: "ICE"},
		Login:    "oidc",
		Ports:    []SetupPort{{Port: 7882, Protocol: corev1.ProtocolUDP, Remove: true}, {Port: 2222, Description: "ssh"}},
		Storage:  []SetupStorage{{Path: "/data", Size: resource.MustParse("9Gi")}, {Path: "/var/lib/app", Size: resource.MustParse("2Gi")}},
		Settings: []SetupSetting{{Name: "TZ", Value: "Europe/Berlin"}, {Name: "OLD", Remove: true}, {Name: "NEW", Value: "x"}},
		Secrets:  []SetupSecret{{Name: "SMTP_PASSWORD", Description: "mail"}},
	}).Apply(&spec)

	if spec.Needs.Database == nil || spec.Needs.Database.Engine != "postgres" || spec.Needs.Cache != nil || !spec.Needs.Turn || spec.Needs.Models != "" {
		t.Errorf("needs %+v", spec.Needs)
	}
	// The manifest's DATABASE_URL stays; the password comes before what
	// reads it; the cache's variables go with the cache.
	want := []string{"DATABASE_URL", "TZ", "CELL_DATABASE_PASSWORD", "ICE", "TURN_SECRET", "NEW"}
	if got := envNames(spec.Source.Image.Env); !reflect.DeepEqual(got, want) {
		t.Errorf("env %v, want %v", got, want)
	}
	if e := spec.Source.Image.Env; e[0].Value != "kept" || e[1].Value != "Europe/Berlin" || e[3].Value != "{{ .turn.iceServers }}" || e[4].ValueFrom.SecretKeyRef.Key != "secret" {
		t.Errorf("env %+v", e)
	}
	if spec.Access.Auth.Mode != "oidc" {
		t.Errorf("login %q", spec.Access.Auth.Mode)
	}
	if want := []Port{{Name: "tcp-2222", Port: 2222, Protocol: corev1.ProtocolTCP, Description: "ssh"}}; !reflect.DeepEqual(spec.Access.Ports, want) {
		t.Errorf("ports %+v", spec.Access.Ports)
	}
	// A volume keeps its size (no resizing); a new one gets a name of its own.
	if v := spec.Needs.Volumes; len(v) != 2 || v[0].Size.String() != "1Gi" || v[1].Name != "var-lib-app" || v[1].Size.String() != "2Gi" || v[1].MountPath != "/var/lib/app" {
		t.Errorf("volumes %+v", v)
	}
	if c := spec.Needs.Credentials; len(c) != 1 || c[0].Name != "SMTP_PASSWORD" {
		t.Errorf("credentials %+v", c)
	}

	// The setup a manifest makes holds only what a person typed.
	got := SetupOf(&spec)
	if !got.Database.Use || got.Cache.Use || !got.Turn.Use || got.Login != "oidc" {
		t.Errorf("setup %+v", got)
	}
	var settings []string
	for _, s := range got.Settings {
		settings = append(settings, s.Name)
	}
	if !reflect.DeepEqual(settings, []string{"DATABASE_URL", "TZ", "NEW"}) {
		t.Errorf("settings %v", settings)
	}

	// Switching a block off again takes its need and variables away.
	(&DeploySetup{Database: &SetupBlock{Use: false}, Turn: &SetupBlock{Use: false}}).Apply(&spec)
	if spec.Needs.Database != nil || spec.Needs.Turn || slices.Contains(envNames(spec.Source.Image.Env), "CELL_DATABASE_PASSWORD") || slices.Contains(envNames(spec.Source.Image.Env), "ICE") {
		t.Errorf("after off: needs %+v env %v", spec.Needs, envNames(spec.Source.Image.Env))
	}

	// A chart reads its values from its own templates: needs change, no env.
	chart := AppSpec{Source: Source{Helm: &HelmSource{}}}
	(&DeploySetup{Database: &SetupBlock{Use: true}, Settings: []SetupSetting{{Name: "X", Value: "1"}}}).Apply(&chart)
	if chart.Needs.Database == nil || chart.Source.Image != nil {
		t.Errorf("chart %+v", chart)
	}
	// No setup changes nothing.
	(*DeploySetup)(nil).Apply(&chart)
}

// The bucket block wires the S3 variables; the database block picks its
// engine, also of a database the manifest has.
func TestSetupBucketAndEngine(t *testing.T) {
	spec := AppSpec{Source: Source{Image: &ImageSource{Repository: "example/app"}}}
	(&DeploySetup{Database: &SetupBlock{Use: true, Engine: "mariadb"}, Bucket: &SetupBlock{Use: true}}).Apply(&spec)
	if !spec.Needs.Bucket || spec.Needs.Database.Engine != "mariadb" {
		t.Errorf("needs %+v", spec.Needs)
	}
	want := []string{"CELL_DATABASE_PASSWORD", "DATABASE_URL", "AWS_ENDPOINT_URL", "S3_BUCKET", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}
	if got := envNames(spec.Source.Image.Env); !reflect.DeepEqual(got, want) {
		t.Errorf("env %v, want %v", got, want)
	}
	if got := SetupOf(&spec); !got.Bucket.Use || got.Database.Engine != "mariadb" {
		t.Errorf("setup %+v %+v", got.Bucket, got.Database)
	}
	(&DeploySetup{Database: &SetupBlock{Use: true, Engine: "mysql"}, Bucket: &SetupBlock{Use: false}}).Apply(&spec)
	if spec.Needs.Bucket || spec.Needs.Database.Engine != "mysql" || slices.Contains(envNames(spec.Source.Image.Env), "S3_BUCKET") {
		t.Errorf("needs %+v, env %v", spec.Needs, envNames(spec.Source.Image.Env))
	}
}

// A scan switches on only what it is sure of (E-319): one engine and a URL
// variable an example sets; never two engines, a variable only code reads,
// or the login.
func TestScanSetup(t *testing.T) {
	example := []ScanFile{{Path: ".env.example", Kind: "env"}, {Path: "src/db.ts", Kind: "code"}}
	sure := &DeployScan{Files: example, Needs: []string{"postgres", "redis", "oidc"}, Variables: []ScanVariable{
		{Name: "DB_DSN", Class: "database", From: []string{".env.example"}},
		{Name: "DATABASE_URL", Class: "database", From: []string{".env.example"}},
		{Name: "CACHE_URL", Class: "cache", From: []string{".env.example"}},
		{Name: "OIDC_ISSUER", Class: "login", From: []string{".env.example"}},
	}}
	got := sure.Setup()
	if got == nil || got.Database == nil || got.Database.Engine != "postgres" || got.Database.Env != "DATABASE_URL" ||
		got.Cache == nil || got.Cache.Env != "CACHE_URL" || got.Login != "" {
		t.Fatalf("sure scan: %+v", got)
	}
	for name, s := range map[string]*DeployScan{
		"two engines": {Files: example, Needs: []string{"postgres", "mysql"}, Variables: sure.Variables},
		"code only":   {Files: example, Needs: []string{"postgres"}, Variables: []ScanVariable{{Name: "DATABASE_URL", Class: "database", From: []string{"src/db.ts"}}}},
		"no URL":      {Files: example, Needs: []string{"postgres"}, Variables: []ScanVariable{{Name: "DB_HOST", Class: "database", From: []string{".env.example"}}}},
		"none":        nil,
	} {
		if got := s.Setup(); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// An adjusted start keeps what was chosen before under what it changes.
func TestSetupMerged(t *testing.T) {
	before := &DeploySetup{Cache: &SetupBlock{Use: true}, Login: "oidc",
		Settings: []SetupSetting{{Name: "TZ", Value: "UTC"}, {Name: "LANG", Value: "en"}}}
	got := before.Merged(&DeploySetup{Database: &SetupBlock{Use: true, Engine: "mariadb"}, Settings: []SetupSetting{{Name: "TZ", Value: "Europe/Berlin"}}})
	if got.Cache == nil || got.Database.Engine != "mariadb" || got.Login != "oidc" ||
		!reflect.DeepEqual(got.Settings, []SetupSetting{{Name: "LANG", Value: "en"}, {Name: "TZ", Value: "Europe/Berlin"}}) {
		t.Errorf("merged %+v", got)
	}
	if len(before.Settings) != 2 || before.Settings[0].Value != "UTC" {
		t.Errorf("the setup before changed: %+v", before.Settings)
	}
	var none *DeploySetup
	if none.Merged(nil) != nil || none.Merged(before) != before || before.Merged(nil) != before {
		t.Error("a missing side")
	}
}
