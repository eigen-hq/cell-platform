package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/agent/agenttest"
)

// The agent works with what its Agent gives it (E-97): only the tools it
// names and its instructions after the prompt. A name that is no tool of
// the API fails the task instead of leaving the tool out unseen.
func TestAgentSpec(t *testing.T) {
	for _, tc := range []struct {
		tools  []string
		result string
	}{
		{[]string{"getApp", "appLogs"}, "Fine."},
		{[]string{"getApp", "readMinds"}, "tools: the agent's Agent names readMinds, which is no tool of the API"},
	} {
		pending := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "board-diagnose-1"},
			Spec: cellv1.TaskSpec{Kind: "diagnose", App: "board", Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}}}
		ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"},
			Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"board"}, Tools: tc.tools, Instructions: "Answer in one word."}}
		c := newCell(t, func(conv agenttest.Conversation) (agenttest.Turn, error) {
			if err := want(slices.Equal(conv.Tools, []string{"appLogs", "getApp", "answer", "ask"}) && strings.HasSuffix(conv.System, "\n\n## Instructions of this cell\n\nAnswer in one word.\n"),
				"tools %q, prompt ends %q", conv.Tools, conv.System[max(0, len(conv.System)-80):]); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Text: "Fine."}, nil
		}, pending, ops)
		if err := c.agent.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, _ := c.task(t, "board-diagnose-1"); got.Status.Result != tc.result {
			t.Errorf("tools %q: task %+v", tc.tools, got.Status)
		}
	}
}

// A task's effort (E-167) sets the model's reasoning effort, what the
// prompt asks the agent to check, and how many model calls it gets.
func TestEffort(t *testing.T) {
	pending := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "board-diagnose-1"},
		Spec: cellv1.TaskSpec{Kind: "diagnose", App: "board", Effort: "low", Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}}}
	turns := 0
	c := newCell(t, func(conv agenttest.Conversation) (agenttest.Turn, error) {
		if err := want(conv.Effort == "low" && strings.Contains(conv.System, "## Effort: quick"), "effort %q, prompt %q", conv.Effort, conv.System); err != nil {
			return agenttest.Turn{}, err
		}
		turns++
		return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getApp", Input: map[string]any{"name": "board"}}}}, nil
	}, pending)
	if err := c.agent.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.task(t, "board-diagnose-1"); turns != 15 || got.Status.Result != "stopped before an answer (15 model calls at low effort)" {
		t.Errorf("%d turns: task %+v", turns, got.Status)
	}
}

// An agent with a model of its own asks the gateway for it (E-201).
func TestAgentModel(t *testing.T) {
	pending := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "board-diagnose-1"},
		Spec: cellv1.TaskSpec{Kind: "diagnose", App: "board", Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}}}
	ops := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops", UID: "ops-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"*"}, Tools: []string{"*"}, Model: "claude-sonnet-5-5"}}
	// An admin changes the model mid-task: the next call asks for the new one.
	var c *cell
	models := []string{}
	c = newCell(t, func(conv agenttest.Conversation) (agenttest.Turn, error) {
		models = append(models, conv.Model)
		if len(models) == 1 {
			patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"model":"claude-haiku-5-5"}}`))
			if err := c.kube.Patch(context.Background(), &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops"}}, patch); err != nil {
				return agenttest.Turn{}, err
			}
			return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getApp", Input: map[string]any{"name": "board"}}}}, nil
		}
		return agenttest.Turn{Text: "Nothing wrong."}, nil
	}, pending, ops)
	if err := c.agent.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.task(t, "board-diagnose-1"); got.Status.Result != "Nothing wrong." {
		t.Errorf("task %+v", got.Status)
	}
	if !slices.Equal(models, []string{"claude-sonnet-5-5", "claude-haiku-5-5"}) {
		t.Errorf("models asked for: %v", models)
	}
}

// An agent asks before each model call whether it reached its budget
// (E-169): each call here costs 1 USD, and ops may spend 3.
func TestBudget(t *testing.T) {
	pending := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "board-diagnose-1"},
		Spec: cellv1.TaskSpec{Kind: "diagnose", App: "board", Requester: cellv1.Requester{Kind: "Operator", Name: "cell-operator"}}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-budget"},
		Data: map[string]string{"budget.json": `{"currency":"USD","agents":{"ops":3},"prices":{"scripted":{"input":1000000,"output":0}}}`}}
	turns := 0
	c := newCell(t, func(conv agenttest.Conversation) (agenttest.Turn, error) {
		turns++
		return agenttest.Turn{Calls: []agenttest.Call{{Tool: "getApp", Input: map[string]any{"name": "board"}}}}, nil
	}, pending, budget)
	if err := c.agent.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.task(t, "board-diagnose-1"); turns != 3 || got.Status.Result != "budget reached: agent ops spent 3.00 of its 3.00 USD this month" {
		t.Errorf("%d turns: task %+v", turns, got.Status)
	}
}
