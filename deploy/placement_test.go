package deploy

import (
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const firstMachine = "node-role.kubernetes.io/control-plane"

// Load the platform carries anywhere: what it does not need to be used.
var anywhere = map[string]string{
	"cell-speech": "speech to text for the ask box, heavy on the CPU",
	"cell-tts":    "text to speech for the ask box, heavy on the CPU",
}

// Every platform workload and database runs on the first machine, with its
// data (E-233), so the platform keeps working when a joined machine dies
// (E-240).
func TestPlatformOnFirstMachine(t *testing.T) {
	files, err := filepath.Glob("base/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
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
				if _, ok := anywhere[name]; ok {
					seen[name] = true
					continue
				}
				selector = dig(o, "spec", "template", "spec", "nodeSelector")
			default:
				continue
			}
			if s, _ := selector.(map[string]any); s[firstMachine] != "true" {
				t.Errorf("%s: %s %s is not pinned to %s", f, o["kind"], name, firstMachine)
			}
		}
	}
	for name := range anywhere {
		if !seen[name] {
			t.Errorf("anywhere names %s, which no manifest has", name)
		}
	}
}

func dig(o any, path ...string) any {
	for _, p := range path {
		m, _ := o.(map[string]any)
		o = m[p]
	}
	return o
}
