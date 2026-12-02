//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/agent"
	"github.com/eigen-hq/eigen-platform/internal/agent/agenttest"
)

// cellAgent is agent name of the cell with its account and a scripted
// model: the run is repeatable and costs nothing, everything else is the
// real cell.
func (tc *testCell) cellAgent(t *testing.T, name string, script agenttest.Script) *agent.Agent {
	t.Helper()
	var s corev1.Secret
	if err := tc.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: "cell-agent-" + name}, &s); err != nil {
		t.Fatalf("the operator set up no agent account: %v", err)
	}
	model := agenttest.Serve(script)
	t.Cleanup(func() {
		model.Close()
		for _, err := range model.Errors() {
			t.Errorf("model: %v", err)
		}
	})
	return &agent.Agent{
		API: &agent.API{URL: "https://" + tc.cfg.Host("api"), TokenURL: "https://" + tc.cfg.Host("auth") + "/application/o/token/",
			ClientID: "cell-api", Username: string(s.Data["username"]), Password: string(s.Data["password"]), HTTP: tc.akHTTP},
		Model: &agent.Model{URL: model.URL, Key: "scripted", Name: "scripted", HTTP: http.DefaultClient},
		Log:   slog.Default(), Poll: time.Second,
	}
}

// agentAccount makes Agent name and returns a client with the account the
// operator makes for it (E-97). The Agent goes at the end of the test, and
// its account with it.
func (tc *testCell) agentAccount(t *testing.T, name string, spec cellv1.AgentSpec) *apiClient {
	t.Helper()
	ctx := context.Background()
	a := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	if err := tc.kube.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tc.kube.Delete(ctx, a); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete agent %s: %v", name, err)
		}
	})
	var s corev1.Secret
	waitFor(t, 2*time.Minute, func() error {
		return tc.kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-agent-" + name}, &s)
	})
	return &apiClient{tc: tc, username: string(s.Data["username"]), password: string(s.Data["password"])}
}

// pauseAgent stops agent name of the cell, which may have a real model
// key, for the length of the test.
func (tc *testCell) pauseAgent(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	scale := func(n int32) error {
		patch := fmt.Sprintf(`{"spec":{"paused":%t}}`, n == 0)
		return tc.kube.Patch(ctx, &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.RawPatch(types.MergePatchType, []byte(patch)))
	}
	running := func() error {
		var d appsv1.Deployment
		if err := tc.kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-agent-" + name}, &d); err != nil {
			return err
		}
		return check(d.Status.AvailableReplicas == 1 && d.Status.UpdatedReplicas == 1, "agent %s does not run: %+v", name, d.Status)
	}
	if err := running(); err != nil {
		t.Fatal(err)
	}
	if err := scale(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := scale(1); err != nil {
			t.Errorf("restart agent %s: %v", name, err)
			return
		}
		waitFor(t, 2*time.Minute, running)
	})
	waitFor(t, 2*time.Minute, func() error {
		var pods corev1.PodList
		if err := tc.kube.List(ctx, &pods, client.InNamespace("cell-system"), client.MatchingLabels{"app.kubernetes.io/name": "cell-agent-" + name}); err != nil {
			return err
		}
		if len(pods.Items) > 0 {
			return fmt.Errorf("%d agent pods left", len(pods.Items))
		}
		return nil
	})
}

// removed makes sure an app is gone with its data.
func (a *apiClient) removed(t *testing.T, name string) {
	t.Helper()
	if code, _ := a.call(t, http.MethodGet, "/v0/apps/"+name, nil); code == http.StatusNotFound {
		return
	}
	change := a.propose(t, a, http.MethodDelete, "/v0/apps/"+name+"?deleteData=true&reason=e2e", nil)
	a.waitChange(t, change, 10*time.Minute, "Succeeded")
}

func calls(task any) []string {
	var out []string
	for _, s := range field(task, "steps").([]any) {
		out = append(out, field(s, "call").(string))
	}
	return out
}

func check(cond bool, format string, args ...any) error {
	if cond {
		return nil
	}
	return fmt.Errorf(format, args...)
}

// Scenario A: a wrong configuration value makes an app
// unhealthy. The operator asks the agent, the agent finds the cause in the
// logs through the API and proposes the repair, an admin approves, the app
// is healthy again. Every step of the agent is in its task.
func TestAgentRepairsApp(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	admin := tc.adminAPI(t)
	tc.pauseAgent(t, "ops")
	admin.removed(t, "ailing")
	t.Cleanup(func() { admin.removed(t, "ailing") })
	install := admin.propose(t, admin, http.MethodPost, "/v0/apps", map[string]any{"catalog": "whoami", "name": "ailing", "subdomain": "ailing"})
	admin.waitChange(t, install, 5*time.Minute, "Succeeded")

	// The world: someone sets a wrong value past the platform.
	var app cellv1.App
	if err := tc.kube.Get(ctx, client.ObjectKey{Name: "ailing"}, &app); err != nil {
		t.Fatal(err)
	}
	app.Spec.Source.Image.Env = []corev1.EnvVar{{Name: "WHOAMI_PORT_NUMBER", Value: "8080"}}
	app.Spec.Health.TimeoutSeconds = 60
	injected := time.Now().Truncate(time.Second)
	if err := tc.kube.Update(ctx, &app); err != nil {
		t.Fatal(err)
	}
	t.Log("app ailing (whoami) installed, then WHOAMI_PORT_NUMBER=8080 set past the platform")

	var task string
	waitFor(t, 5*time.Minute, func() error {
		tasks := admin.do(t, http.MethodGet, "/v0/tasks?app=ailing&phase=Pending", nil, http.StatusOK).([]any)
		// Newest first; an earlier run may have left tasks for an earlier ailing.
		if len(tasks) == 0 {
			return fmt.Errorf("no diagnose task for ailing yet")
		}
		if created, err := time.Parse(time.RFC3339, field(tasks[0], "createdAt").(string)); err != nil || created.Before(injected) {
			return fmt.Errorf("no diagnose task for this ailing yet (newest %v, %v)", tasks[0], err)
		}
		task = field(tasks[0], "name").(string)
		return check(field(tasks[0], "requester", "kind") == "Operator", "task %v", tasks[0])
	})

	var change string
	a := tc.cellAgent(t, "ops", func(c agenttest.Conversation) (agenttest.Turn, error) {
		switch c.Turn {
		case 0:
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getApp", Input: map[string]any{"name": "ailing"}}, {Tool: "listPods", Input: map[string]any{"name": "ailing"}}}}, nil
		case 1:
			if err := check(len(c.Results) == 2 && strings.Contains(c.Results[0], "WHOAMI_PORT_NUMBER") && strings.Contains(c.Results[1], "ailing-"), "app and pods %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "appLogs", Input: map[string]any{"name": "ailing"}}}}, nil
		case 2:
			if err := check(len(c.Results) == 1 && strings.Contains(c.Results[0], "Starting up on port 8080"), "logs %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "updateApp", Input: map[string]any{"name": "ailing",
				"patch":  map[string]any{"source": map[string]any{"image": map[string]any{"env": nil}}},
				"reason": "WHOAMI_PORT_NUMBER=8080 moves whoami off port 80, where the platform routes and checks it (log: Starting up on port 8080)"}}}}, nil
		case 3:
			var cr struct{ Name string }
			if len(c.Results) != 1 || json.Unmarshal([]byte(c.Results[0]), &cr) != nil || cr.Name == "" {
				return agenttest.Turn{}, fmt.Errorf("proposal %q", c.Results)
			}
			change = cr.Name
			return agenttest.Turn{Text: "Cause: WHOAMI_PORT_NUMBER=8080. Proposed change " + cr.Name + "."}, nil
		case 4:
			if err := check(slices.Equal(c.Notes, []string{"Is ailing healthy now?"}) && len(c.Results) == 0, "reply %q, results %q", c.Notes, c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getApp", Input: map[string]any{"name": "ailing"}}}}, nil
		case 5:
			if err := check(len(c.Results) == 1 && strings.Contains(c.Results[0], "Ready"), "app %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Text: "Yes: ailing is Ready again."}, nil
		case 6:
			// The admin stops the task while the model thinks (E-101): the
			// restart of this turn never runs.
			if code, out := admin.call(t, http.MethodPost, "/v0/tasks/"+task+"/stop", nil); code != http.StatusOK {
				return agenttest.Turn{}, fmt.Errorf("stop: HTTP %d %v", code, out)
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "restartApp", Input: map[string]any{"name": "ailing", "reason": "e2e"}}}}, nil
		}
		return agenttest.Turn{}, fmt.Errorf("turn %d", c.Turn)
	})
	t.Logf("the operator handed ailing to the agent: task %s", task)
	if err := a.Take(ctx, task); err != nil {
		t.Fatal(err)
	}
	done := admin.do(t, http.MethodGet, "/v0/tasks/"+task, nil, http.StatusOK)
	t.Logf("agent (scripted model) read %v and answered: %v", calls(done), field(done, "result"))
	got := calls(done)
	slices.Sort(got[:min(2, len(got))])
	if field(done, "phase") != "Succeeded" || field(done, "assignee") != a.API.Username ||
		!slices.Equal(got, []string{"GET /v0/apps/ailing", "GET /v0/apps/ailing/pods", "GET /v0/apps/ailing/logs", "PATCH /v0/apps/ailing"}) ||
		!slices.Equal(field(done, "changes").([]any), []any{change}) || !strings.Contains(field(done, "result").(string), change) {
		t.Fatalf("task %v", done)
	}
	// The transcript in the platform database: the brief, four calls with
	// their outputs, the answer.
	var kinds []string
	items, _ := admin.do(t, http.MethodGet, "/v0/tasks/"+task+"/items", nil, http.StatusOK).([]any)
	for _, it := range items {
		kinds = append(kinds, field(it, "item", "type").(string))
	}
	// Each turn of the scripted model starts with its reasoning, passed back
	// unchanged.
	if !slices.Equal(kinds, []string{"message", "reasoning", "function_call", "function_call", "function_call_output", "function_call_output",
		"reasoning", "function_call", "function_call_output", "reasoning", "function_call", "function_call_output", "reasoning", "message"}) ||
		field(items[0], "item", "role") != "user" || field(items[13], "item", "role") != "assistant" {
		t.Errorf("transcript %v", items)
	}
	cr := admin.do(t, http.MethodGet, "/v0/changes/"+change, nil, http.StatusOK)
	if field(cr, "requester", "kind") != "Agent" || field(cr, "task") != task || field(cr, "risk") != "high" {
		t.Errorf("change %v", cr)
	}
	admin.do(t, http.MethodPost, "/v0/changes/"+change+"/approve", nil, http.StatusOK)
	admin.waitChange(t, change, 5*time.Minute, "Succeeded")
	waitFor(t, time.Minute, func() error {
		app := admin.do(t, http.MethodGet, "/v0/apps/ailing", nil, http.StatusOK)
		return check(field(app, "phase") == "Ready", "ailing is %v: %v", field(app, "phase"), field(app, "conditions"))
	})
	t.Logf("admin approved %s, ailing is healthy again", change)

	// A follow-up (E-99): the admin asks on, the same agent goes on from the
	// transcript with the reply as the next message.
	asked := admin.do(t, http.MethodPost, "/v0/tasks/"+task+"/reply", map[string]any{"text": "Is ailing healthy now?"}, http.StatusOK)
	if field(asked, "phase") != "Pending" || field(asked, "assignee") != a.API.Username {
		t.Fatalf("replied task %v", asked)
	}
	if err := a.Take(ctx, task); err != nil {
		t.Fatal(err)
	}
	done = admin.do(t, http.MethodGet, "/v0/tasks/"+task, nil, http.StatusOK)
	if got := calls(done); field(done, "phase") != "Succeeded" || field(done, "result") != "Yes: ailing is Ready again." || len(got) != 5 || got[4] != "GET /v0/apps/ailing" {
		t.Fatalf("follow-up %v", done)
	}
	items, _ = admin.do(t, http.MethodGet, "/v0/tasks/"+task+"/items", nil, http.StatusOK).([]any)
	if len(items) != 20 || field(items[14], "item", "role") != "user" || field(items[14], "item", "name") != field(asked, "reply", "by") ||
		field(items[19], "item", "role") != "assistant" {
		t.Errorf("transcript after the reply %v", items)
	}
	t.Logf("the admin asked on, the agent answered from the conversation: %v", field(done, "result"))

	// A stop (E-101): the admin asks for a restart and stops the task while
	// the model thinks. Nothing of that turn runs or enters the transcript,
	// and the agent leaves the task as the admin left it.
	admin.do(t, http.MethodPost, "/v0/tasks/"+task+"/reply", map[string]any{"text": "Restart ailing."}, http.StatusOK)
	if err := a.Take(ctx, task); err != nil {
		t.Fatal(err)
	}
	done = admin.do(t, http.MethodGet, "/v0/tasks/"+task, nil, http.StatusOK)
	if field(done, "phase") != "Failed" || field(done, "stopped", "by") != field(asked, "reply", "by") || len(calls(done)) != 5 {
		t.Fatalf("stopped task %v", done)
	}
	items, _ = admin.do(t, http.MethodGet, "/v0/tasks/"+task+"/items", nil, http.StatusOK).([]any)
	if len(items) != 21 || field(items[20], "item", "role") != "user" {
		t.Errorf("transcript after the stop %v", items)
	}
	t.Logf("the admin stopped the task while the model thought: %v", field(done, "result"))
}

// Scenario B: the agent packages an app that is not in the
// catalog from its Compose file; the operator installs the manifest without
// rework. The manifest is the scripted model's; what is real is that the
// API checks it and the cell runs it.
func TestAgentPackagesApp(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	admin := tc.adminAPI(t)
	tc.pauseAgent(t, "packer")
	admin.removed(t, "memos")
	t.Cleanup(func() { admin.removed(t, "memos") })
	compose := `services:
  memos:
    image: neosmemo/memos:26.11.1
    container_name: memos
    ports:
      - 5230:5230
    volumes:
      - ./memos:/var/opt/memos
    restart: unless-stopped
`
	task := field(admin.do(t, http.MethodPost, "/v0/tasks", map[string]any{"kind": "package", "app": "memos", "input": compose}, http.StatusCreated), "name").(string)
	manifest := map[string]any{"title": "Memos", "version": "26.11.1",
		"source": map[string]any{"image": map[string]any{"repository": "neosmemo/memos"}},
		"needs":  map[string]any{"volumes": []any{map[string]any{"name": "data", "size": "1Gi", "mountPath": "/var/opt/memos"}}},
		"access": map[string]any{"subdomain": "memos", "port": 5230, "auth": map[string]any{"mode": "proxy"}},
		"health": map[string]any{"path": "/", "timeoutSeconds": 300}}
	var change string
	a := tc.cellAgent(t, "packer", func(c agenttest.Conversation) (agenttest.Turn, error) {
		switch c.Turn {
		case 0:
			if err := check(strings.Contains(c.Task, "neosmemo/memos:26.11.1"), "brief %q", c.Task); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getCatalogEntry", Input: map[string]any{"name": "whoami"}}}}, nil
		case 1:
			// A first try with a subdomain of the cell's: the cluster's own
			// rules refuse it before anyone approves.
			wrong := map[string]any{}
			for k, v := range manifest {
				wrong[k] = v
			}
			wrong["access"] = map[string]any{"subdomain": "api", "port": 5230, "auth": map[string]any{"mode": "proxy"}}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "installApp", Input: map[string]any{"name": "memos", "manifest": wrong, "reason": "e2e"}}}}, nil
		case 2:
			if err := check(len(c.Results) == 1 && strings.HasPrefix(c.Results[0], "ERROR") && strings.Contains(c.Results[0], "belong to the cell"), "refusal %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "installApp", Input: map[string]any{"name": "memos", "manifest": manifest,
				"reason": "Memos from its Compose file: one container, data in /var/opt/memos, behind the cell's login"}}}}, nil
		case 3:
			var cr struct{ Name string }
			if len(c.Results) != 1 || json.Unmarshal([]byte(c.Results[0]), &cr) != nil || cr.Name == "" {
				return agenttest.Turn{}, fmt.Errorf("proposal %q", c.Results)
			}
			change = cr.Name
			return agenttest.Turn{Text: "Packaged memos; proposed change " + cr.Name + "."}, nil
		}
		return agenttest.Turn{}, fmt.Errorf("turn %d", c.Turn)
	})
	if err := a.Take(ctx, task); err != nil {
		t.Fatal(err)
	}
	done := admin.do(t, http.MethodGet, "/v0/tasks/"+task, nil, http.StatusOK)
	if field(done, "phase") != "Succeeded" || !slices.Equal(calls(done), []string{"GET /v0/catalog/whoami", "POST /v0/apps", "POST /v0/apps"}) {
		t.Fatalf("task %v", done)
	}
	cr := admin.do(t, http.MethodGet, "/v0/changes/"+change, nil, http.StatusOK)
	if field(cr, "action") != "install" || field(cr, "risk") != "high" || field(cr, "task") != task {
		t.Errorf("change %v", cr)
	}
	admin.do(t, http.MethodPost, "/v0/changes/"+change+"/approve", nil, http.StatusOK)
	admin.waitChange(t, change, 10*time.Minute, "Succeeded")
	t.Logf("agent packaged memos from its Compose file (first try refused by the dry run); admin approved %s, memos is installed", change)
}

// Memory across tasks (E-105): what the agent notes in one task is in the
// prompt of the next; an admin's correction replaces it there, and the agent
// cannot change a person's note. The notes are about the whole cell and go
// for good at the end.
func TestAgentRemembers(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	admin := tc.adminAPI(t)
	tc.pauseAgent(t, "ops")
	mark := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	var ids []string
	t.Cleanup(func() {
		// Live notes are forgotten first, then deleted for good.
		for _, id := range ids {
			if code, body := admin.call(t, http.MethodDelete, "/v0/notes/"+id, nil); code != http.StatusNoContent && code != http.StatusConflict {
				t.Errorf("forget note %s: %d %v", id, code, body)
			}
			if code, body := admin.call(t, http.MethodPost, "/v0/notes/"+id+"/purge", nil); code != http.StatusNoContent {
				t.Errorf("delete note %s: %d %v", id, code, body)
			}
		}
	})
	ask := func(q string) string {
		return field(admin.do(t, http.MethodPost, "/v0/tasks", map[string]any{"kind": "ask", "input": q}, http.StatusCreated), "name").(string)
	}
	var person string
	a := tc.cellAgent(t, "ops", func(c agenttest.Conversation) (agenttest.Turn, error) {
		first := strings.Contains(c.Task, mark+" first")
		switch {
		case first && c.Turn == 0:
			if err := check(!strings.Contains(c.System, mark), "a note before it was kept: %q", c.System); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "createNote", Input: map[string]any{"text": mark + ": the backups run at 02:00 (step 1)."}}}}, nil
		case first:
			if err := check(len(c.Results) == 1 && strings.Contains(c.Results[0], `"writerKind":"agent"`), "note %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Text: "Noted when the backups run."}, nil
		case c.Turn == 0:
			if err := check(strings.Contains(c.System, mark+": the backups run at 03:00, a person says.") && !strings.Contains(c.System, mark+": the backups run at 02:00"),
				"the next task's notes: %q", c.System); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "updateNote", Input: map[string]any{"id": person, "text": mark + ": 04:00."}}}}, nil
		case c.Turn == 1:
			if err := check(len(c.Results) == 1 && strings.HasPrefix(c.Results[0], "ERROR"), "a change of a person's note: %q", c.Results); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Text: "The backups run at 03:00."}, nil
		}
		return agenttest.Turn{}, fmt.Errorf("turn %d of %q", c.Turn, c.Task)
	})
	first := ask(mark + " first: when do the backups run?")
	if err := a.Take(ctx, first); err != nil {
		t.Fatal(err)
	}
	var kept any
	for _, n := range admin.do(t, http.MethodGet, "/v0/notes", nil, http.StatusOK).([]any) {
		if strings.HasPrefix(field(n, "text").(string), mark) {
			kept = n
		}
	}
	if kept == nil || field(kept, "writerKind") != "agent" || field(kept, "task") != first || field(kept, "scope", "kind") != "cell" {
		t.Fatalf("the agent's note: %v", kept)
	}
	ids = append(ids, field(kept, "id").(string))
	fixed := admin.do(t, http.MethodPut, "/v0/notes/"+ids[0], map[string]any{"text": mark + ": the backups run at 03:00, a person says."}, http.StatusOK)
	person = field(fixed, "id").(string)
	ids = append(ids, person)
	next := ask(mark + " next: and now?")
	if err := a.Take(ctx, next); err != nil {
		t.Fatal(err)
	}
	if done := admin.do(t, http.MethodGet, "/v0/tasks/"+next, nil, http.StatusOK); field(done, "phase") != "Succeeded" ||
		!slices.Equal(calls(done), []string{"PUT /v0/notes/" + person}) {
		t.Fatalf("task %v", done)
	}
	t.Logf("the agent kept a note in %s; an admin corrected it, and %s started with the correction and could not change it", first, next)
}

// The API's account checks apps with dry runs but cannot create them: the
// operator installs apps, after approval (E-30).
func TestAPICannotCreateApps(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	cfg, err := ctrl.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Impersonate.UserName = "system:serviceaccount:cell-system:cell-api"
	api, err := client.New(cfg, client.Options{Scheme: tc.kube.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	app := &cellv1.App{}
	app.Name = "sneaky"
	app.Spec = cellv1.AppSpec{Version: "1", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "x"}},
		Access: cellv1.Access{Subdomain: "sneaky", Port: 80, Auth: cellv1.Auth{Mode: "none"}}}
	if err := api.Create(ctx, app.DeepCopy(), client.DryRunAll); err != nil {
		t.Errorf("dry run as the API: %v", err)
	}
	if err := api.Create(ctx, app.DeepCopy()); err == nil || !strings.Contains(err.Error(), "only checks apps") {
		t.Errorf("the API's account created an app: %v", err)
		_ = tc.kube.Delete(ctx, app)
	}
}
