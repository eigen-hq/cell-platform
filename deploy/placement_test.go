package deploy

import (
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const firstMachine = "node-role.kubernetes.io/control-plane"

// Every platform workload with a volume, and every platform database, runs
// on the first machine, so its data stays there (E-233).
func TestPlatformDataOnFirstMachine(t *testing.T) {
	files, err := filepath.Glob("base/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		for d := range strings.SplitSeq(read(t, f), "\n---\n") {
			var o map[string]any
			if err := yaml.Unmarshal([]byte(d), &o); err != nil || o == nil {
				continue
			}
			name, _ := dig(o, "metadata", "name").(string)
			var selector any
			switch o["kind"] {
			case "Cluster":
				selector = dig(o, "spec", "affinity", "nodeSelector")
			case "Deployment", "StatefulSet":
				if !hasVolume(o) {
					continue
				}
				selector = dig(o, "spec", "template", "spec", "nodeSelector")
			default:
				continue
			}
			if s, _ := selector.(map[string]any); s[firstMachine] != "true" {
				t.Errorf("%s: %s %s keeps data but is not pinned to %s", f, o["kind"], name, firstMachine)
			}
		}
	}
}

func hasVolume(o map[string]any) bool {
	if c, _ := dig(o, "spec", "volumeClaimTemplates").([]any); len(c) > 0 {
		return true
	}
	vs, _ := dig(o, "spec", "template", "spec", "volumes").([]any)
	for _, v := range vs {
		if m, _ := v.(map[string]any); m["persistentVolumeClaim"] != nil {
			return true
		}
	}
	return false
}

func dig(o any, path ...string) any {
	for _, p := range path {
		m, _ := o.(map[string]any)
		o = m[p]
	}
	return o
}
