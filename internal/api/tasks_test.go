package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fieldpath "k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

func pendingTask(name string) *cellv1.Task {
	return &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cellv1.TaskSpec{Kind: "diagnose", App: "notes", Input: "Ready=False", Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}}}
}

func (h *harness) steps(task string) []string {
	h.t.Helper()
	var calls []string
	for _, s := range h.stepsOf(task) {
		calls = append(calls, s.Call)
	}
	return calls
}

// stepsOf are the steps of task, with their excerpts.
func (h *harness) stepsOf(task string) []store.Step {
	h.t.Helper()
	var t cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: task}, &t); err != nil {
		h.t.Fatal(err)
	}
	steps, err := h.server.Transcripts.Steps(context.Background(), string(t.UID), true)
	if err != nil {
		h.t.Fatal(err)
	}
	return steps
}

// Agents work only in tasks they claimed, and the API records every
// call of theirs as a step before it serves it; changes they propose name
// the task.
func TestAgentsWorkInTasks(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), pendingTask("notes-diagnose-1"), pendingTask("notes-diagnose-2"))

	h.agentTask = ""
	if code, body := h.do("GET", "/v0/apps/notes", "agent", nil); code != 400 || !strings.Contains(field(body, "error").(string), TaskHeader) {
		t.Errorf("agent outside a task: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/whoami", "agent", nil); code != 200 {
		t.Errorf("whoami outside a task: %d", code)
	}
	h.agentTask = "notes-diagnose-1"
	if code, _ := h.do("GET", "/v0/apps/notes", "agent", nil); code != 409 {
		t.Errorf("call in a task the agent has not claimed: %d", code)
	}
	if code, _ := h.do("POST", "/v0/tasks/notes-diagnose-2/claim", "admin", nil); code != 403 {
		t.Errorf("admin claimed a task: %d", code)
	}
	code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil)
	if code != 200 || field(body, "phase") != "Running" || field(body, "assignee") != opsAccount {
		t.Fatalf("claim: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 409 {
		t.Errorf("claimed twice: %d", code)
	}
	if code, _ := h.do("GET", "/v0/apps/notes?x=1", "agent", nil); code != 200 {
		t.Errorf("read in the task: %d", code)
	}
	code, body = h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.1"}, "reason": "fix"})
	if code != 202 || field(body, "task") != "notes-diagnose-1" {
		t.Fatalf("proposal in the task: %d %v", code, body)
	}
	change := field(body, "name").(string)
	if got, want := h.steps("notes-diagnose-1"), []string{"GET /v0/apps/notes?x=1", "PATCH /v0/apps/notes"}; !slices.Equal(got, want) {
		t.Errorf("steps %v, want %v", got, want)
	}
	// Proposals go only to the task's app; the refused call is a step too.
	if code, _ := h.do("PATCH", "/v0/apps/plain", "agent", map[string]any{"patch": map[string]any{"version": "9"}, "reason": "x"}); code != 403 {
		t.Errorf("proposal for another app: %d", code)
	}
	// A person's proposal names no task, whatever header it sends.
	_, body = h.do("PATCH", "/v0/apps/notes", "admin", map[string]any{"patch": map[string]any{"version": "1.2"}})
	if field(body, "task") != nil {
		t.Errorf("admin change names task %v", field(body, "task"))
	}

	// Parallel calls (the model asks for several tools at once) are all
	// recorded.
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("GET", h.srv.URL+"/v0/apps/notes/events", nil)
			req.Header.Set("Authorization", "Bearer agent")
			req.Header.Set(TaskHeader, "notes-diagnose-1")
			req.Header.Set(AttemptHeader, "0")
			if resp, err := h.srv.Client().Do(req); err == nil {
				codes[i] = resp.StatusCode
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if n := len(h.steps("notes-diagnose-1")); n != 11 || slices.ContainsFunc(codes, func(c int) bool { return c != 200 }) {
		t.Errorf("parallel calls: %v, %d steps", codes, n)
	}

	// Tasks hold what agents read (logs in results): for admins and agents only.
	for _, path := range []string{"/v0/tasks", "/v0/tasks/notes-diagnose-1"} {
		for _, role := range []string{"none", "viewer"} {
			if code, _ := h.do("GET", path, role, nil); code != 403 {
				t.Errorf("%s reads %s: %d", role, path, code)
			}
		}
	}
	_, body = h.do("GET", "/v0/tasks/notes-diagnose-1", "admin", nil)
	if ch := field(body, "changes").([]any); len(ch) != 1 || ch[0] != change || len(field(body, "steps").([]any)) != 11 {
		t.Errorf("task view %v", body)
	}
	if code, _ := h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "admin", map[string]any{"result": "x"}); code != 409 {
		t.Errorf("admin finished the agent's task: %d", code)
	}
	code, body = h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "agent", map[string]any{"result": "the version was wrong"})
	if code != 200 || field(body, "phase") != "Succeeded" || field(body, "result") != "the version was wrong" {
		t.Fatalf("finish: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/apps/notes", "agent", nil); code != 409 {
		t.Errorf("call in a finished task: %d", code)
	}
	if code, _ := h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "agent", map[string]any{"result": "again"}); code != 409 {
		t.Errorf("finished twice: %d", code)
	}
	h.do("POST", "/v0/tasks/notes-diagnose-2/claim", "agent", nil)
	h.agentTask = "notes-diagnose-2"
	code, body = h.do("POST", "/v0/tasks/notes-diagnose-2/finish", "agent", map[string]any{"result": "no model", "failed": true})
	if code != 200 || field(body, "phase") != "Failed" {
		t.Errorf("failed finish: %d %v", code, body)
	}
	_, body = h.do("GET", "/v0/tasks?phase=Running", "admin", nil)
	if names := names(body); !slices.Equal(names, []string{agentWork}) {
		t.Errorf("running tasks %v", names)
	}

	// A runaway agent stops at the step limit.
	full := pendingTask("notes-diagnose-3")
	full.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	if err := h.kube.Create(context.Background(), full); err != nil {
		t.Fatal(err)
	}
	for range maxSteps {
		if _, _, err := h.server.Transcripts.AddStep(context.Background(), string(full.UID), store.Step{Run: full.Status.Run(), Call: "GET /v0/apps"}, maxSteps, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.kube.Status().Update(context.Background(), full); err != nil {
		t.Fatal(err)
	}
	h.agentTask = full.Name
	if code, body := h.do("GET", "/v0/apps/notes", "agent", nil); code != 409 || !strings.Contains(field(body, "error").(string), "finish it") {
		t.Errorf("call past the step limit: %d %v", code, body)
	}
}

func names(list any) []string {
	var out []string
	for _, x := range list.([]any) {
		out = append(out, field(x, "name").(string))
	}
	return out
}

// A change's reason and message can quote an app's logs: an agent in an
// app's task reads only that app's changes.
func TestAgentChangeLogScope(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), pendingTask("notes-diagnose-1"))
	_, body := h.do("PATCH", "/v0/apps/plain", "admin", map[string]any{"patch": map[string]any{"version": "9"}, "reason": "plain logs say x"})
	other := field(body, "name").(string)
	h.do("PATCH", "/v0/apps/notes", "admin", map[string]any{"patch": map[string]any{"version": "2"}})
	h.agentTask = "notes-diagnose-1"
	h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil)

	if code, _ := h.do("GET", "/v0/changes?app=plain", "agent", nil); code != 403 {
		t.Errorf("agent lists another app's changes: %d", code)
	}
	if code, _ := h.do("GET", "/v0/changes/"+other, "agent", nil); code != 403 {
		t.Errorf("agent reads another app's change: %d", code)
	}
	code, body := h.do("GET", "/v0/changes", "agent", nil)
	if list, _ := body.([]any); code != 200 || len(list) != 1 || field(list[0], "app") != "notes" {
		t.Errorf("agent's change log: %d %v", code, body)
	}
	if _, body := h.do("GET", "/v0/changes", "viewer", nil); len(body.([]any)) != 2 {
		t.Errorf("viewer's change log %v", body)
	}
}

func TestCreateTask(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	compose := "services:\n  memo:\n    image: example/memo:1.0\n"
	for _, c := range []struct {
		token string
		req   map[string]any
		code  int
	}{
		{"viewer", map[string]any{"kind": "diagnose", "app": "notes"}, 403},
		{"agent", map[string]any{"kind": "diagnose", "app": "notes"}, 403},
		{"admin", map[string]any{"kind": "diagnose", "app": "gone"}, 404},
		{"admin", map[string]any{"kind": "package", "app": "memo"}, 400},
		{"admin", map[string]any{"kind": "package", "app": "notes", "input": compose}, 409},
		{"admin", map[string]any{"kind": "repair", "app": "notes"}, 400},
		{"admin", map[string]any{"kind": "ask", "input": " "}, 400},
		{"admin", map[string]any{"kind": "ask", "input": strings.Repeat("\u00e4", maxAsk+1)}, 400},
		{"admin", map[string]any{"kind": "ask", "app": "gone", "input": "why is it slow?"}, 404},
		{"viewer", map[string]any{"kind": "ask", "input": "why is it slow?"}, 403},
	} {
		if code, body := h.do("POST", "/v0/tasks", c.token, c.req); code != c.code {
			t.Errorf("%s %v: %d %v, want %d", c.token, c.req, code, body, c.code)
		}
	}
	code, body := h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "package", "app": "memo", "input": compose})
	if code != 201 || field(body, "phase") != "Pending" || field(body, "requester", "name") != "admin-user" || field(body, "input") != compose {
		t.Fatalf("package task: %d %v", code, body)
	}
	_, body = h.do("GET", "/v0/tasks?app=memo", "admin", nil)
	if len(body.([]any)) != 1 {
		t.Errorf("tasks of memo: %v", body)
	}
	// The limit counts characters, not bytes.
	if code, _ := h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "app": "notes", "input": strings.Repeat("\u00e4", maxAsk)}); code != 201 {
		t.Errorf("ask of %d two-byte characters: %d", maxAsk, code)
	}
	code, body = h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "app": "notes", "input": "why is notes slow?"})
	if code != 201 || !strings.HasPrefix(field(body, "name").(string), "notes-ask-") {
		t.Errorf("ask about an app: %d %v", code, body)
	}
	// An ask about the cell sees the cell, not the inside of an app.
	code, body = h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "input": "which machine is fullest?"})
	if code != 201 || field(body, "app") != "" || !strings.HasPrefix(field(body, "name").(string), "ask-") {
		t.Fatalf("ask about the cell: %d %v", code, body)
	}
	ask := field(body, "name").(string)
	if code, _ := h.do("POST", "/v0/tasks/"+ask+"/claim", "agent", nil); code != 200 {
		t.Fatalf("claim ask: %d", code)
	}
	h.agentTask = ask
	if code, _ := h.do("GET", "/v0/apps", "agent", nil); code != 200 {
		t.Errorf("ask lists apps: %d", code)
	}
	if code, _ := h.do("GET", "/v0/apps/notes/logs", "agent", nil); code != 403 {
		t.Errorf("ask about the cell reads an app's logs: %d", code)
	}
	if code, _ := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "2"}, "reason": "x"}); code != 403 {
		t.Errorf("ask about the cell proposes a change: %d", code)
	}
}

// The metrics API's usage lands on the container of the same pod and name.
func TestPodUsage(t *testing.T) {
	pods := []podView{{Name: "notes-0", Containers: []containerView{{Name: "notes"}, {Name: "proxy"}}}}
	cpu := map[string]float64{"notes-0/notes": 0.25, "notes-0/proxy": 0.1, "gone-0/notes": 1}
	mem := map[string]float64{"notes-0/notes": 100 << 20, "gone-0/notes": 1 << 30}
	podUsage(pods, cpu, mem)
	c := pods[0].Containers
	if c[0].CPUUsed == nil || *c[0].CPUUsed != 0.25 || c[0].MemoryUsed == nil || *c[0].MemoryUsed != 100<<20 {
		t.Errorf("notes: %+v", c[0])
	}
	if c[1].CPUUsed != nil || c[1].MemoryUsed != nil {
		t.Errorf("half-measured proxy: %+v", c[1])
	}
}

// What admins and agents look at when an app is in trouble.
func TestDiagnosisReads(t *testing.T) {
	old := metav1.NewTime(time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC))
	pod := func(name string, created metav1.Time) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-notes", CreationTimestamp: created},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "notes", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceCPU: resource.MustParse("500m")}}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
				Name: "notes", Image: "example/notes:1.0", RestartCount: 3,
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, FinishedAt: old}},
			}}}}
	}
	event := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "app-notes"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "notes-new", UID: "u-new"}, Type: "Warning", Reason: "BackOff",
		Message: "Back-off restarting failed container", Count: 5, LastTimestamp: old}
	other := event.DeepCopy()
	other.Namespace, other.Name = "app-other", "e2"
	// A pod gone: its probe output may hold a credential the app dropped.
	gone := event.DeepCopy()
	gone.Name, gone.InvolvedObject.Name, gone.InvolvedObject.UID, gone.Message = "e3", "notes-gone", "u-gone", "probe said hunter2"
	newPod := pod("notes-new", metav1.NewTime(old.Add(time.Hour)))
	newPod.UID = "u-new"
	h := newHarness(t, installed("notes", "oidc"), pod("notes-old", old), newPod, event, other, gone)

	if code, _ := h.do("GET", "/v0/apps/notes/pods", "none", nil); code != 403 {
		t.Errorf("no role reads pods: %d", code)
	}
	code, body := h.do("GET", "/v0/apps/notes/pods", "agent", nil)
	if code != 200 || len(body.([]any)) != 2 || field(body.([]any)[0], "name") != "notes-new" {
		t.Fatalf("pods: %d %v", code, body)
	}
	c := field(body.([]any)[0], "containers").([]any)[0]
	if field(c, "reason") != "CrashLoopBackOff" || field(c, "restarts") != 3.0 || field(c, "lastExit", "exitCode") != 1.0 ||
		field(c, "memoryRequest") != float64(64<<20) || field(c, "memoryLimit") != float64(128<<20) || field(c, "cpuLimit") != 0.5 || field(c, "cpuRequest") != nil {
		t.Errorf("container %v", c)
	}
	code, body = h.do("GET", "/v0/apps/notes/events", "admin", nil)
	if code != 200 || len(body.([]any)) != 2 || !strings.Contains(fmt.Sprint(body), "probe said hunter2") {
		t.Errorf("events: %d %v", code, body)
	}
	code, body = h.do("GET", "/v0/apps/notes/events", "agent", nil)
	if code != 200 || strings.Contains(fmt.Sprint(body), "hunter2") || !strings.Contains(fmt.Sprint(body), "Back-off restarting") {
		t.Errorf("events to an agent: %d %v", code, body)
	}
	// The fake clientset answers every log request with "fake logs".
	if code, body := h.do("GET", "/v0/apps/notes/logs?tail=10&previous=true", "agent", nil); code != 200 || body != "fake logs" {
		t.Errorf("logs: %d %v", code, body)
	}
	// A filter keeps the matching lines, in any case; a window needs a time.
	if code, body := h.do("GET", "/v0/apps/notes/logs?since=2026-01-02T15:04:05Z&contains=FAKE", "agent", nil); code != 200 || strings.TrimSpace(body.(string)) != "fake logs" {
		t.Errorf("filtered logs: %d %q", code, body)
	}
	if code, body := h.do("GET", "/v0/apps/notes/logs?contains=nothing", "agent", nil); code != 200 || body != "" {
		t.Errorf("no match: %d %q", code, body)
	}
	// An agent's filtered log loses a token the lines it filters out mark.
	token := "Zm9vYmFy" + "c2VjcmV0" + "dG9rZW4x" + "Qm9vMTIz"
	curl := "curl https://api.example.com/v1 \\\n  --header \"Authorization: Bearer " + token + "\"\n"
	if got := readLog(curl, "authorization", 10, true); strings.Contains(got, token) || !strings.Contains(got, "Authorization") {
		t.Errorf("readLog(curl) = %q", got)
	}
	// So does a structured log's message, where JSON escapes the quotes.
	structured := `{"level":"info","msg":"curl https://api.example.com/v1 -H \"Authorization: Bearer ` + token + `\""}` + "\n"
	if got := readLog(structured, "authorization", 10, true); strings.Contains(got, token) || !strings.Contains(got, "Authorization") {
		t.Errorf("readLog(structured) = %q", got)
	}
	// Its filter tells nothing of a withheld value.
	if got := readLog("connect password=hunter2\n", "password=h", 10, true); got != "" {
		t.Errorf("readLog matches a withheld value: %q", got)
	}
	for _, path := range []string{"/v0/apps/notes/logs?since=15m", "/v0/apps/notes/logs?contains=x&follow=true"} {
		if code, _ := h.do("GET", path, "admin", nil); code != 400 {
			t.Errorf("%s: %d, want 400", path, code)
		}
	}
	// People follow a log as it grows. A run that ended does not grow.
	if code, body := h.do("GET", "/v0/apps/notes/logs?follow=true", "admin", nil); code != 200 || body != "fake logs" {
		t.Errorf("followed log: %d %v", code, body)
	}
	// HEAD goes through the GET handler: a followed log would stay open behind its headers.
	head, _ := http.NewRequest("HEAD", h.srv.URL+"/v0/apps/notes/logs?follow=true", nil)
	head.Header.Set("Authorization", "Bearer admin")
	if resp, err := h.srv.Client().Do(head); err != nil {
		t.Fatal(err)
	} else if _ = resp.Body.Close(); resp.StatusCode != 400 {
		t.Errorf("HEAD of a followed log: %d", resp.StatusCode)
	}
	for path, want := range map[string]int{"/v0/apps/notes/logs?follow=true&previous=true": 400, "/v0/apps/notes/logs?follow=maybe": 400} {
		if code, _ := h.do("GET", path, "admin", nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	for path, want := range map[string]int{
		"/v0/apps/notes/logs?pod=nope": 404, "/v0/apps/notes/logs?tail=0": 400,
		"/v0/apps/notes/logs?previous=maybe": 400,
		// An agent's call must end: it reads the end of a log.
		"/v0/apps/notes/logs?follow=true": 400,
		// Only the app the agent's task is about.
		"/v0/apps/gone/logs": 403, "/v0/apps/other/pods": 403, "/v0/apps/other/events": 403, "/v0/apps/other": 403,
	} {
		if code, _ := h.do("GET", path, "agent", nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}

// An app from elsewhere (an agent packaged it) installs from its
// manifest. The cluster checks it first, with a dry run, so a wrong
// manifest is refused before anyone approves it.
func TestInstallFromManifest(t *testing.T) {
	var created []string
	h := newHarnessWith(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		app, ok := obj.(*cellv1.App)
		if !ok {
			return c.Create(ctx, obj, opts...)
		}
		o := &client.CreateOptions{}
		o.ApplyOptions(opts)
		if !slices.Contains(o.DryRun, metav1.DryRunAll) {
			created = append(created, app.Name)
		}
		if app.Spec.Access.Subdomain == "api" {
			return apierrors.NewInvalid(schema.GroupKind{Group: "cell.internal", Kind: "App"}, app.Name,
				fieldpath.ErrorList{fieldpath.Invalid(fieldpath.NewPath("spec", "access"), "api", "subdomains auth and api belong to the cell")})
		}
		return c.Create(ctx, obj, opts...)
	}}, installed("notes", "oidc"), &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "memo-package-1"},
		Spec:   cellv1.TaskSpec{Kind: "package", App: "memo", Input: "services: {}", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}})
	h.agentTask = "memo-package-1"
	spec := map[string]any{"version": "1.0", "source": map[string]any{"image": map[string]any{"repository": "example/memo"}},
		"needs":  map[string]any{"volumes": []any{map[string]any{"name": "data", "size": "1Gi", "mountPath": "/data"}}},
		"access": map[string]any{"subdomain": "memo", "port": 5230, "auth": map[string]any{"mode": "proxy"}}}
	bad := func(mutate func(map[string]any)) map[string]any {
		m := map[string]any{}
		for k, v := range spec {
			m[k] = v
		}
		mutate(m)
		return m
	}
	for name, req := range map[string]map[string]any{
		"both":          {"catalog": "notes", "manifest": spec, "name": "memo"},
		"neither":       {"name": "memo"},
		"no name":       {"manifest": spec},
		"unknown field": {"manifest": bad(func(m map[string]any) { m["ports"] = []any{"5230:5230"} }), "name": "memo"},
		"cluster rule": {"manifest": bad(func(m map[string]any) {
			m["access"] = map[string]any{"subdomain": "api", "port": 80, "auth": map[string]any{"mode": "none"}}
		}), "name": "memo"},
	} {
		if code, body := h.do("POST", "/v0/apps", "agent", req); code != 400 {
			t.Errorf("%s: %d %v", name, code, body)
		}
	}
	code, body := h.do("POST", "/v0/apps", "agent", map[string]any{"manifest": spec, "name": "memo"})
	if code != 202 || field(body, "risk") != "high" || field(body, "action") != "install" ||
		field(body, "patch", "access", "port") != 5230.0 || !strings.Contains(field(body, "reason").(string), "not in the catalog") {
		t.Fatalf("install from a manifest: %d %v", code, body)
	}
	// A manifest file as people write it: the name comes from its
	// metadata, the spec goes through the same checks.
	file := "apiVersion: cell.internal/v1alpha1\nkind: App\nmetadata:\n  name: memo2\nspec:\n  version: \"1.0\"\n" +
		"  source:\n    image:\n      repository: example/memo\n  access:\n    subdomain: memo2\n    port: 5230\n    auth:\n      mode: proxy\n"
	for name, req := range map[string]map[string]any{
		"both":                             {"manifest": spec, "manifestYaml": file},
		"not yaml":                         {"manifestYaml": "spec: [unclosed"},
		"not an app":                       {"manifestYaml": "services:\n  memo:\n    image: example/memo\n"},
		"no spec":                          {"manifestYaml": "apiVersion: cell.internal/v1alpha1\nkind: App\nmetadata:\n  name: memo2\n"},
		"unknown spec":                     {"manifestYaml": file + "  ports: [\"5230:5230\"]\n"},
		"repeated key":                     {"manifestYaml": file + "  access:\n    subdomain: memo3\n    port: 5230\n"},
		"two documents":                    {"manifestYaml": file + "---\n" + file},
		"two documents, old Mac line ends": {"manifestYaml": strings.ReplaceAll(file+"---\n"+file, "\n", "\r")},
		"unknown top key":                  {"manifestYaml": file + "health:\n  path: /health\n"},
		"unknown metadata":                 {"manifestYaml": strings.Replace(file, "  name: memo2\n", "  name: memo2\n  lables: {a: b}\n", 1)},
	} {
		if code, body := h.do("POST", "/v0/apps", "admin", req); code != 400 {
			t.Errorf("%s: %d %v", name, code, body)
		}
	}
	code, body = h.do("POST", "/v0/apps", "admin", map[string]any{"manifestYaml": file})
	if code != 202 || field(body, "app") != "memo2" || field(body, "risk") != "high" || field(body, "patch", "access", "port") != 5230.0 {
		t.Fatalf("install from a manifest file: %d %v", code, body)
	}
	// An App as kubectl prints it installs: labels, status and the rest.
	exported := strings.NewReplacer("name: memo2", "name: memo4\n  labels: {team: ops}\n  resourceVersion: \"7\"", "subdomain: memo2", "subdomain: memo4").Replace(file) + "status:\n  phase: Ready\n"
	if code, body := h.do("POST", "/v0/apps", "admin", map[string]any{"manifestYaml": exported}); code != 202 {
		t.Fatalf("install from an exported App: %d %v", code, body)
	}
	// A date as the version stays the text it was, as kubectl reads it.
	dated := strings.NewReplacer("name: memo2", "name: memo3", "subdomain: memo2", "subdomain: memo3", `version: "1.0"`, "version: 2026-11-27").Replace(file)
	code, body = h.do("POST", "/v0/apps", "admin", map[string]any{"manifestYaml": dated})
	if code != 202 || field(body, "patch", "version") != "2026-11-27" {
		t.Fatalf("install from a manifest file with a date as version: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/apps", "admin", map[string]any{"catalog": "notes", "name": "notes2", "subdomain": "notes2"}); code != 202 {
		t.Errorf("catalog install: %d", code)
	}
	if len(created) != 0 {
		t.Errorf("the API created apps: %v", created)
	}
}

// An update that restores a value the agent read withheld runs on the app
// as read, or not at all: a rotation before it applies stays.
func TestAgentUpdatePinsRestoredValue(t *testing.T) {
	notes := installed("notes", "oidc")
	notes.Spec.Source.Image.Env = []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "hunter2"}, {Name: "PORT", Value: "80"}}
	h := newHarness(t, notes, pendingTask("notes-diagnose-1"))
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}
	update := func(port string) *cellv1.ChangeRequest {
		t.Helper()
		env := []any{map[string]any{"name": "DB_PASSWORD", "value": "<withheld>"}, map[string]any{"name": "PORT", "value": port}}
		if port == "" {
			env = env[1:]
		}
		code, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"reason": "port",
			"patch": map[string]any{"source": map[string]any{"image": map[string]any{"repository": "example/notes", "env": env}}}})
		if code != 202 {
			t.Fatalf("update: %d %v", code, body)
		}
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: field(body, "name").(string)}, &cr); err != nil {
			t.Fatal(err)
		}
		return &cr
	}
	var app cellv1.App
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "notes"}, &app); err != nil {
		t.Fatal(err)
	}
	if cr := update("81"); !strings.Contains(string(cr.Spec.Patch.Raw), "hunter2") ||
		cr.Annotations[cellv1.AnnotationAppGeneration] != fmt.Sprint(app.Generation) || cr.Annotations[cellv1.AnnotationAppUID] != string(app.UID) {
		t.Errorf("restored and pinned: %s %v", cr.Spec.Patch.Raw, cr.Annotations)
	}
	if cr := update(""); cr.Annotations != nil {
		t.Errorf("nothing restored, nothing pinned: %v", cr.Annotations)
	}
}

// A followed log that breaks after its first lines must not end like a
// whole one, and no error text may land in it.
func TestBrokenLogStream(t *testing.T) {
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = s.live(r.Context(), w, r, io.MultiReader(strings.NewReader("one\n"), iotest.ErrReader(errors.New("upstream broke"))))
	}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err == nil || string(body) != "one\n" {
		t.Errorf("broken stream read as %q, %v; want the first line and an error", body, err)
	}
}

// A followed log ends when its time is up, cleanly: the client asks again.
// A line the log had buffered by then stays unsent.
func TestFollowedLogTimesOut(t *testing.T) {
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	read := make(chan struct{}) // the client has the first line
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, timeUp := context.WithCancel(r.Context())
		defer timeUp()
		pr, pw := io.Pipe()
		defer func() { _ = pr.Close() }()
		go func() {
			_, _ = pw.Write([]byte("one\n"))
			select {
			case <-read:
			case <-ctx.Done():
			}
			timeUp()
			_, _ = pw.Write([]byte("late\n"))
			_ = pw.CloseWithError(ctx.Err())
		}()
		_ = s.live(ctx, w, r, pr)
	}))
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 10 * time.Second
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	close(read)
	if err != nil || first != "one\n" {
		t.Fatalf("first line: %q, %v", first, err)
	}
	if rest, err := io.ReadAll(br); err != nil || len(rest) > 0 {
		t.Errorf("after the time was up: %q, %v; want nothing and a clean end", rest, err)
	}
}

// A client that stops reading cannot keep a followed log open past its time.
func TestFollowedLogStalledReader(t *testing.T) {
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 50*time.Millisecond)
		defer cancel()
		done <- s.live(ctx, w, r, endless{})
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: cell\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select { // the client never reads
	case err := <-done:
		if err != nil {
			t.Errorf("live: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled reader held the followed log open")
	}
}

// A GET has no body. One that announces a body and never sends it is
// refused at once, before its login: Go would wait for that body first.
func TestWithheldBody(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	for _, auth := range []string{"Authorization: Bearer admin\r\n", ""} {
		conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.WriteString(conn, "GET /v0/apps/notes/logs?follow=true HTTP/1.1\r\nHost: cell\r\n"+auth+"Content-Length: 10\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if status, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
			t.Errorf("%q: no answer while the body is withheld: %v", auth, err)
		} else if !strings.HasPrefix(status, "HTTP/1.1 400") {
			t.Errorf("%q: %q, want 400", auth, status)
		}
	}
}

// endless is a log that never stops growing.
type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// A change to an app goes past the cluster's rules first, with a dry run,
// so a port the cell cannot open is refused before anyone approves it.
func TestUpdateChecksManifest(t *testing.T) {
	var updated []string
	conflicts, respec := 0, false
	h := newHarnessWith(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		app, ok := obj.(*cellv1.App)
		if !ok {
			return c.Update(ctx, obj, opts...)
		}
		o := &client.UpdateOptions{}
		o.ApplyOptions(opts)
		if !slices.Contains(o.DryRun, metav1.DryRunAll) {
			updated = append(updated, app.Name)
		}
		// The operator wrote the app's status since the API read it.
		if conflicts > 0 {
			conflicts--
			// Or someone changed its spec.
			if respec {
				var live cellv1.App
				if err := c.Get(ctx, client.ObjectKeyFromObject(app), &live); err != nil {
					return err
				}
				live.Generation++
				if err := c.Update(ctx, &live); err != nil {
					return err
				}
			}
			return apierrors.NewConflict(schema.GroupResource{Group: "cell.internal", Resource: "apps"}, app.Name, errors.New("the object has been modified"))
		}
		for _, p := range app.Spec.Access.Ports {
			if p.Port >= 30000 && p.Port <= 32767 {
				return apierrors.NewInvalid(schema.GroupKind{Group: "cell.internal", Kind: "App"}, app.Name,
					fieldpath.ErrorList{fieldpath.Invalid(fieldpath.NewPath("spec", "access", "ports"), p.Port, "the cell keeps 30000-32767 for itself")})
			}
		}
		return c.Update(ctx, obj, opts...)
	}}, installed("notes", "oidc"))
	port := func(n int) map[string]any {
		return map[string]any{"patch": map[string]any{"access": map[string]any{"ports": []any{map[string]any{"name": "media", "port": n, "protocol": "UDP"}}}}}
	}
	if code, body := h.do("PATCH", "/v0/apps/notes", "admin", port(30080)); code != 400 || !strings.Contains(field(body, "error").(string), "30000-32767") {
		t.Errorf("a port the cell keeps: %d %v", code, body)
	}
	conflicts = 1
	if code, body := h.do("PATCH", "/v0/apps/notes", "admin", port(7882)); code != 202 {
		t.Errorf("a free port: %d %v", code, body)
	}
	conflicts, respec = 1, true
	if code, body := h.do("PATCH", "/v0/apps/notes", "admin", port(7882)); code != 409 {
		t.Errorf("a spec changed meanwhile: %d %v", code, body)
	}
	if len(updated) != 0 {
		t.Errorf("the API updated apps: %v", updated)
	}
}
