package controller

import (
	"io/fs"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/catalog"
)

// Every catalog entry's source renders with the values the operator hands
// it, leaving no placeholder behind (Helm's tpl would read one).
func TestCatalogRenders(t *testing.T) {
	files, err := fs.Glob(catalog.FS, "*/manifest.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("manifests %v: %v", files, err)
	}
	for _, f := range files {
		raw, err := fs.ReadFile(catalog.FS, f)
		if err != nil {
			t.Fatal(err)
		}
		var app cellv1.App
		if err := yaml.UnmarshalStrict(raw, &app); err != nil {
			t.Fatal(err)
		}
		secrets := map[string]any{}
		for _, s := range app.Spec.Needs.Secrets {
			secrets[s] = "secret-" + s
		}
		data := map[string]any{
			"app":      map[string]any{"name": app.Name, "version": app.Spec.Version, "digest": "sha256:x", "namespace": Namespace(app.Name)},
			"cell":     map[string]any{"domain": "cell.test", "caConfigMap": caConfigMap, "address": "1.2.3.4"},
			"access":   map[string]any{"host": "x.cell.test", "url": "https://x.cell.test", "hosts": map[string]any{}},
			"secrets":  secrets,
			"database": map[string]any{"host": "db", "port": "5432", "name": "d", "user": "u", "secretName": "s", "scheme": "postgresql"},
			"bucket":   map[string]any{"url": bucketURL, "host": bucketHost, "port": "3900", "name": "b", "region": "us-east-1", "secretName": bucketSecret},
			"auth":     map[string]any{"issuer": "i", "discoveryUrl": "d", "authorizeUrl": "a", "tokenUrl": "t", "userinfoUrl": "u", "clientId": "c", "secretName": oidcSecret},
			"cache":    map[string]any{"host": "cache", "port": "6379", "secretName": "cache"},
		}
		out, err := render(app.Spec.Source, data)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		rendered, _ := yaml.Marshal(out)
		if strings.Contains(string(rendered), "{{") {
			t.Errorf("%s: a placeholder is left", f)
		}
	}
}
