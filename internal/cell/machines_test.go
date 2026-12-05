package cell

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// An app runs on a machine of its architecture and site, a sensitive one
// only on a trusted machine, a personal one never on a trusted machine
// (E-350).
func TestAllows(t *testing.T) {
	arm := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelArchStable: "arm64"}}}
	fraTrusted, fra, none := Machine{Site: "fra", Trusted: true}, Machine{Site: "fra"}, Machine{}
	for _, c := range []struct {
		name string
		spec cellv1.AppSpec
		m    Machine
		want bool
	}{
		{"anything anywhere", cellv1.AppSpec{}, none, true},
		{"its site", cellv1.AppSpec{Placement: cellv1.Placement{Site: "fra"}}, fra, true},
		{"another site", cellv1.AppSpec{Placement: cellv1.Placement{Site: "hel"}}, fra, false},
		{"no site set", cellv1.AppSpec{Placement: cellv1.Placement{Site: "fra"}}, none, false},
		{"sensitive on trusted", cellv1.AppSpec{Placement: cellv1.Placement{Sensitive: true}}, fraTrusted, true},
		{"sensitive on untrusted", cellv1.AppSpec{Placement: cellv1.Placement{Sensitive: true}}, fra, false},
		{"personal on trusted", cellv1.AppSpec{Owner: "alice"}, fraTrusted, false},
		{"personal on untrusted", cellv1.AppSpec{Owner: "alice"}, fra, true},
		{"company app on trusted", cellv1.AppSpec{}, fraTrusted, true},
		{"its architecture", cellv1.AppSpec{Architectures: []cellv1.Architecture{"arm64"}}, none, true},
		{"another architecture", cellv1.AppSpec{Architectures: []cellv1.Architecture{"amd64"}}, none, false},
	} {
		if got := Allows(&c.spec, arm, c.m); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
