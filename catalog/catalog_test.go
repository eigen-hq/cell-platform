package catalog

import (
	"io/fs"
	"path"
	"testing"

	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// Every entry reads as the API reads it, under its folder's name.
func TestManifests(t *testing.T) {
	files, err := fs.Glob(FS, "*/manifest.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("manifests %v: %v", files, err)
	}
	for _, f := range files {
		data, err := fs.ReadFile(FS, f)
		if err != nil {
			t.Fatal(err)
		}
		var app cellv1.App
		if err := yaml.UnmarshalStrict(data, &app); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if app.Name != path.Dir(f) || app.Spec.Digests[app.Spec.Version] == "" {
			t.Errorf("%s: name %q, version %q without a digest", f, app.Name, app.Spec.Version)
		}
		if app.Annotations[cellv1.AnnotationDescription] == "" || app.Annotations[cellv1.AnnotationCategory] == "" {
			t.Errorf("%s: the catalog shows a description and a category", f)
		}
	}
}
