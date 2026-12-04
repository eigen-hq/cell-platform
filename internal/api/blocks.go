package api

import (
	"context"
	"fmt"
	"github.com/eigen-hq/eigen-platform/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// Answer blocks (E-126): an answer shows what its task's steps read with
// the console's own components, in the A2UI component shape (an id, the
// component, its properties). The catalog says which operations each
// component shows and which property it takes besides title.
var catalog = map[string]struct {
	ops  []string
	prop string
}{
	"UsageChart": {[]string{"appUsage", "nodeUsage"}, "figure"},
	"AppState":   {[]string{"getApp"}, ""},
	"Containers": {[]string{"listPods"}, "container"},
	"LogExcerpt": {[]string{"appLogs"}, "find"},
	"Events":     {[]string{"appEvents"}, "find"},
	"Change":     {[]string{"getChange"}, ""},
}

// The A2UI id rule (UAX #31), short.
var blockID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)

type blockRead struct {
	Operation string            `json:"operation"`
	Params    map[string]string `json:"params"`
	At        time.Time         `json:"at"`
}

type blockView struct {
	cellv1.TaskBlock
	// Read is what the step read, for the console to read again.
	Read *blockRead `json:"read,omitempty"`
}

type answerView struct {
	*cellv1.TaskAnswer
	Blocks []blockView `json:"blocks,omitempty"`
}

func viewAnswer(t *cellv1.Task) *answerView {
	a := t.Status.Answer
	if a == nil {
		return nil
	}
	v := &answerView{TaskAnswer: a}
	for _, b := range a.Blocks {
		bv := blockView{TaskBlock: b}
		if b.Call != "" && b.At != nil {
			bv.Read = readOf(b.Call, b.At.Time)
			bv.Call, bv.At = "", nil // shown as read, not twice
		}
		v.Blocks = append(v.Blocks, bv)
	}
	return v
}

// readOf is the operation a step read with its path and query values, or
// nil for a step that read nothing.
func readOf(call string, at time.Time) *blockRead {
	method, uri, _ := strings.Cut(call, " ")
	u, err := url.ParseRequestURI(uri)
	if method != http.MethodGet || err != nil {
		return nil
	}
	ops, err := operations()
	if err != nil {
		return nil
	}
	got := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	var best *blockRead
	most := -1
	for key, op := range ops {
		path, ok := strings.CutPrefix(key, "GET ")
		if !ok {
			continue
		}
		want := strings.Split(strings.Trim(path, "/"), "/")
		if len(want) != len(got) {
			continue
		}
		params, literal := map[string]string{}, 0
		for i, seg := range want {
			val, err := url.PathUnescape(got[i])
			if err != nil {
				literal = -1
				break
			}
			if name, ok := strings.CutPrefix(seg, "{"); ok {
				params[strings.TrimSuffix(name, "}")] = val
			} else if seg == val {
				literal++
			} else {
				literal = -1
				break
			}
		}
		// A literal segment beats a wildcard: /v0/apps/x/usage is no
		// /v0/apps/{name}/{y}.
		if literal > most {
			most, best = literal, &blockRead{Operation: op.ID, Params: params}
		}
	}
	if best == nil {
		return nil
	}
	for k, v := range u.Query() {
		if _, ok := best.Params[k]; !ok && len(v) > 0 {
			best.Params[k] = v[0]
		}
	}
	best.At = at.UTC()
	return best
}

// checkBlocks checks that each block shows a step of the task that read
// what its component shows, about the task's app.
// It keeps each block's call and time with it, so the answer shows without
// its steps.
func (s *Server) checkBlocks(ctx context.Context, t *cellv1.Task, blocks []cellv1.TaskBlock, steps []store.Step) error {
	bad := func(format string, args ...any) error { return errorf(http.StatusBadRequest, format, args...) }
	if len(blocks) > 6 {
		return bad("an answer has at most 6 blocks")
	}
	seen := map[string]bool{}
	for i, b := range blocks {
		if !blockID.MatchString(b.ID) {
			return bad("block %d: an id is a letter or _ and up to 31 letters, digits or _", i+1)
		}
		if seen[b.ID] {
			return bad("the answer has id %s twice", b.ID)
		}
		seen[b.ID] = true
		c, ok := catalog[b.Component]
		if !ok {
			return bad("block %s: component must be one of %s", b.ID, strings.Join(slices.Sorted(maps.Keys(catalog)), ", "))
		}
		for _, p := range []struct{ name, value string }{{"figure", b.Figure}, {"container", b.Container}, {"find", b.Find}} {
			if p.value != "" && p.name != c.prop {
				return bad("block %s: %s takes no %s", b.ID, b.Component, p.name)
			}
		}
		for _, f := range []struct {
			name, value string
			most        int
		}{{"title", b.Title, 120}, {"container", b.Container, 63}, {"find", b.Find, 200}} {
			if n := utf8.RuneCountInString(f.value); n > f.most {
				return bad("block %s: the %s has %d characters, at most %d", b.ID, f.name, n, f.most)
			}
		}
		if b.Figure != "" && b.Figure != "memory" && b.Figure != "cpu" {
			return bad("block %s: figure must be memory or cpu", b.ID)
		}
		if b.Step < 1 || int(b.Step) > len(steps) {
			return bad("block %s names step %d; the task has steps 1 to %d", b.ID, b.Step, len(steps))
		}
		st := steps[b.Step-1]
		read := readOf(st.Call, st.At)
		if read == nil {
			return bad("block %s: step %d reads nothing", b.ID, b.Step)
		}
		if !slices.Contains(c.ops, read.Operation) {
			return bad("block %s: %s shows %s, step %d is %s", b.ID, b.Component, strings.Join(c.ops, " or "), b.Step, read.Operation)
		}
		// Checked before anything is looked up: a refused step must not
		// tell what the agent was refused.
		if code := st.Code; code < 200 || code > 299 {
			return bad("block %s: step %d did not succeed (status %d): show a reading that did", b.ID, b.Step, code)
		}
		// The same rule as for the agent's calls: what one app's
		// readings say must not end up in another's answer.
		switch read.Operation {
		case "nodeUsage":
		case "getChange":
			var cr cellv1.ChangeRequest
			err := s.Kube.Get(ctx, client.ObjectKey{Name: read.Params["name"]}, &cr)
			if apierrors.IsNotFound(err) || apierrors.IsInvalid(err) {
				return bad("block %s: step %d reads change %s, which does not exist", b.ID, b.Step, read.Params["name"])
			}
			if err != nil {
				return err
			}
			if t.Spec.App != "" && cr.Spec.App != t.Spec.App {
				return bad("block %s: step %d reads change %s of app %s; the task is about %s", b.ID, b.Step, cr.Name, cr.Spec.App, t.Spec.App)
			}
		default:
			if app := read.Params["name"]; app != t.Spec.App {
				return bad("block %s: step %d reads app %s; the task is about %s", b.ID, b.Step, app, t.Spec.App)
			}
		}
		at := metav1.NewTime(st.At)
		blocks[i].Call, blocks[i].At = st.Call, &at
	}
	return nil
}

func renderBlocks(b *strings.Builder, blocks []cellv1.TaskBlock) {
	if len(blocks) > 0 {
		b.WriteString("\n\nShown:")
	}
	for _, bl := range blocks {
		name := bl.Title
		if name == "" {
			name = bl.Component
		}
		fmt.Fprintf(b, "\n- %s (step %d)", name, bl.Step)
	}
}
