package v1alpha1

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// A port reaches past the departments when it opens or moves, also onto the
// pods of another service it inherits; closing or redescribing one does not.
func TestOpensPorts(t *testing.T) {
	rtc := Port{Name: "rtc", Port: 7881, Protocol: corev1.ProtocolTCP, TargetPort: 7881}
	media := Port{Name: "media", Port: 7882, Protocol: corev1.ProtocolUDP}
	before := Access{Service: "web", Ports: []Port{rtc, media}}
	implicit := rtc
	implicit.Protocol, implicit.TargetPort, implicit.Description = "", 0, "for calls"
	moved := rtc
	moved.Port = 7883
	for name, c := range map[string]struct {
		after Access
		want  bool
	}{
		"same":             {before, false},
		"closes one":       {Access{Service: "web", Ports: []Port{media}}, false},
		"closes all":       {Access{Service: "web"}, false},
		"defaults spelled": {Access{Service: "web", Ports: []Port{implicit, media}}, false},
		"opens one":        {Access{Service: "web", Ports: []Port{rtc, media, {Name: "turn", Port: 5349, Protocol: corev1.ProtocolTCP}}}, true},
		"moves one":        {Access{Service: "web", Ports: []Port{moved, media}}, true},
		"other service":    {Access{Service: "admin", Ports: []Port{rtc, media}}, true},
		"named by the app": {Access{Service: "{{ .app.name }}", Ports: []Port{rtc, media}}, false},
		"one by the app":   {Access{Service: "web", Ports: []Port{{Name: "rtc", Port: 7881, Service: "{{ .app.name }}"}, media}}, false},
	} {
		if got := OpensPorts("web", before, c.after); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// An extra host skips the cell login like a port: adding or moving one
// needs an admin, renaming or dropping one does not.
func TestOpensHosts(t *testing.T) {
	call := Host{Name: "call", Subdomain: "call", Port: 7880}
	before := Access{Service: "web", Port: 80, Hosts: []Host{call}}
	spelled := Host{Name: "signal", Subdomain: "call", Kind: "http", Port: 7880, Service: "{{ .app.name }}"}
	for name, c := range map[string]struct {
		after Access
		want  bool
	}{
		"same":             {before, false},
		"drops it":         {Access{Service: "web", Port: 80}, false},
		"defaults spelled": {Access{Service: "web", Port: 80, Hosts: []Host{spelled}}, false},
		"adds one":         {Access{Service: "web", Port: 80, Hosts: []Host{call, {Name: "turn", Subdomain: "turn", Kind: "tcp"}}}, true},
		"moves subdomain":  {Access{Service: "web", Port: 80, Hosts: []Host{{Name: "call", Subdomain: "rtc", Port: 7880}}}, true},
		"tcp now":          {Access{Service: "web", Port: 80, Hosts: []Host{{Name: "call", Subdomain: "call", Kind: "tcp", Port: 7880}}}, true},
		"other service":    {Access{Service: "admin", Port: 80, Hosts: []Host{call}}, true},
	} {
		if got := OpensPorts("web", before, c.after); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// A service name reads the app's name only: a change, say of the version,
// cannot move it onto other pods.
func TestServiceName(t *testing.T) {
	for tmpl, want := range map[string]string{"": "git", "web": "web", "{{ .app.name }}-http": "git-http", "{{ .app.namespace }}": "app-git", "{{ .app.version }}": ""} {
		got, err := ServiceName(tmpl, "git")
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v; want %q", tmpl, got, err, want)
		}
	}
}
