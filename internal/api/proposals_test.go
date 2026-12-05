package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An agent proposes a setting of the cell instead of setting it (E-202).
// It never sends a credential; a person approves the proposal in the task
// and enters the credentials, which reach only the setting.
func TestProposals(t *testing.T) {
	ctx := context.Background()
	work := pendingTask("work")
	work.UID = "u-work"
	work.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	h := newHarness(t, work)
	h.agentTask = "work"
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Actions = mem, mem
	brief := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}
	if err := mem.Append(ctx, "u-work", 0, brief); err != nil {
		t.Fatal(err)
	}
	checked := 0
	h.server.CheckMail = func(context.Context, keycloak.Mail) error { checked++; return nil }
	task := func() *cellv1.Task {
		var tk cellv1.Task
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "work"}, &tk); err != nil {
			t.Fatal(err)
		}
		return &tk
	}
	phase := func(p cellv1.RunPhase) {
		tk := task()
		tk.Status.Phase = p
		if err := h.kube.Status().Update(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "s3cret-pass"

	code, body := h.do("PUT", "/v0/mail", "agent", map[string]any{"host": "smtp.example.com", "username": "cell", "password": secret, "from": "cell@example.com"})
	if code != 400 || strings.Contains(fmt.Sprint(body), secret) || !strings.Contains(fmt.Sprint(body), "password: a credential only a person enters") {
		t.Errorf("credential from the agent: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/mail", "agent", map[string]any{"host": "smtp.example.com", "from": "not an address"}); code != 400 || !strings.Contains(fmt.Sprint(body), "from:") {
		t.Errorf("checked as proposed: %d %v", code, body)
	}
	code, body = h.do("PUT", "/v0/mail", "agent", map[string]any{"host": "smtp.example.com", "username": "cell", "from": "cell@example.com"})
	if code != 202 || field(body, "operation") != "setMail" || fmt.Sprint(field(body, "credentials")) != "[password]" ||
		field(body, "values", "port") != float64(587) || field(body, "values", "password") != nil {
		t.Fatalf("proposal: %d %v", code, body)
	}
	step := field(body, "step")
	// The agent reads the setting in its task, as a step.
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false {
		t.Errorf("getModels in the task: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/models", "agent", map[string]any{"model": "claude-sonnet-5-5"}); code != 409 || !strings.Contains(fmt.Sprint(body), "holds your proposal setMail") {
		t.Errorf("a second setting at once: %d %v", code, body)
	}
	var s corev1.Secret
	if err := h.kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &s); !apierrors.IsNotFound(err) || checked != 0 {
		t.Fatalf("a proposal set mail: %v, %d checks", err, checked)
	}

	approve := func(token string, step any, creds map[string]any) (int, any) {
		t.Helper()
		return h.do("POST", "/v0/tasks/work/proposal/approve", token, map[string]any{"step": step, "credentials": creds})
	}
	if code, body := approve("admin", step, nil); code != 409 || !strings.Contains(fmt.Sprint(body), "when the agent has answered or asked") {
		t.Errorf("while the agent runs: %d %v", code, body)
	}
	phase(cellv1.RunWaitingForInput)
	for _, token := range []string{"manager:sales", "assistant", "agent", "viewer"} {
		if code, _ := approve(token, step, map[string]any{"password": secret}); code != 403 {
			t.Errorf("%s approves: %d", token, code)
		}
	}
	if code, _ := approve("admin", 99, map[string]any{"password": secret}); code != 409 {
		t.Errorf("another step: %d", code)
	}
	if code, body := approve("admin", step, map[string]any{"apiKey": secret}); code != 400 || strings.Contains(fmt.Sprint(body), secret) {
		t.Errorf("a credential it does not name: %d %v", code, body)
	}
	// The operator sees the approval while it runs, and no more after.
	marked := false
	h.server.CheckMail = func(context.Context, keycloak.Mail) error {
		marked = task().Status.Proposal.ApprovingUntil != nil
		return errors.New("535 login refused")
	}
	if code, _ := approve("admin", step, map[string]any{"password": secret}); code != 400 || task().Status.Proposal == nil ||
		!marked || task().Status.Proposal.ApprovingUntil != nil {
		t.Errorf("failed check: %d, marked %v, proposal %v", code, marked, task().Status.Proposal)
	}
	// A task the platform reopened while the setting applied keeps what
	// its agent proposed since.
	h.server.CheckMail = func(context.Context, keycloak.Mail) error {
		tk := task()
		tk.Status.Proposal.Step++
		if err := h.kube.Status().Update(ctx, tk); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	if code, body := approve("admin", step, map[string]any{"password": secret}); code != 409 || !strings.Contains(fmt.Sprint(body), "moved on meanwhile") ||
		task().Status.Proposal == nil {
		t.Errorf("moved on while it applied: %d %v", code, body)
	}
	back := task()
	back.Status.Proposal.Step--
	if err := h.kube.Status().Update(ctx, back); err != nil {
		t.Fatal(err)
	}
	// A stop while the setting applies holds.
	h.server.CheckMail = func(context.Context, keycloak.Mail) error {
		if code, body := h.do("POST", "/v0/tasks/work/stop", "admin", nil); code != 200 {
			t.Errorf("stop: %d %v", code, body)
		}
		return nil
	}
	if code, body := approve("admin", step, map[string]any{"password": secret}); code != 409 || !strings.Contains(fmt.Sprint(body), "stopped meanwhile") ||
		task().Status.Stopped == nil || task().Status.Phase != cellv1.RunFailed {
		t.Errorf("stopped while it applied: %d %v, %v", code, body, task().Status.Phase)
	}
	h.server.CheckMail = func(context.Context, keycloak.Mail) error { checked++; return nil }
	code, body = approve("admin", step, map[string]any{"password": secret})
	if code != 200 || field(body, "proposal") != nil || field(body, "phase") != "Pending" ||
		!strings.HasPrefix(fmt.Sprint(field(body, "reply", "text")), "Approved your proposal of step") {
		t.Fatalf("approve: %d %v", code, body)
	}
	if err := h.kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &s); err != nil ||
		string(s.Data["password"]) != secret || string(s.Data["host"]) != "smtp.example.com" || checked != 1 {
		t.Fatalf("mail: %v %v, %d checks", err, s.Data, checked)
	}
	// The credential is in no record.
	tk, _ := json.Marshal(task())
	actions, err := mem.Actions(ctx, store.ActionFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := json.Marshal(actions)
	items, err := mem.Items(ctx, "u-work")
	if err != nil {
		t.Fatal(err)
	}
	said, _ := json.Marshal(items)
	for what, b := range map[string][]byte{"task": tk, "action record": rec, "transcript": said} {
		if strings.Contains(string(b), secret) {
			t.Errorf("%s holds the credential: %s", what, b)
		}
	}
	if !strings.Contains(string(rec), `"approveProposal"`) || !strings.Contains(string(rec), "applied setMail") {
		t.Errorf("action record: %s", rec)
	}

	// A reply rejects a proposal.
	phase(cellv1.RunRunning)
	// What it leaves out is shown as it applies.
	if code, body := h.do("PUT", "/v0/models", "agent", map[string]any{"name": "main"}); code != 202 || fmt.Sprint(field(body, "credentials")) != "[apiKey]" ||
		field(body, "values", "provider") != cell.ProviderAnthropic || field(body, "values", "name") != "main" || field(body, "values", "model") != cell.DefaultModel ||
		field(body, "values", "baseUrl") != "https://api.anthropic.com" {
		t.Fatalf("models proposal: %d %v", code, body)
	}
	phase(cellv1.RunWaitingForInput)
	// A person who answers it right now holds it.
	release, err := claim("work")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("POST", "/v0/tasks/work/reply", "admin", map[string]any{"text": "No."}); code != 409 {
		t.Errorf("reply while another answers: %d", code)
	}
	if code, _ := approve("admin", step, map[string]any{"apiKey": secret}); code != 409 {
		t.Errorf("approve while another answers: %d", code)
	}
	release()
	if code, _ := h.do("POST", "/v0/tasks/work/reply", "admin", map[string]any{"text": "No.", "proposal": 99}); code != 409 || task().Status.Proposal == nil {
		t.Errorf("rejecting another proposal: %d", code)
	}
	if code, body := h.do("POST", "/v0/tasks/work/reply", "admin", map[string]any{"text": "No.", "proposal": task().Status.Proposal.Step}); code != 200 || field(body, "proposal") != nil {
		t.Errorf("reply: %d %v", code, body)
	}
}

// Every setting an agent may call is one it only proposes, with the
// contract's credentials (x-credential).
func TestProposable(t *testing.T) {
	h := newHarness(t)
	for op := range granted[RoleAgent] {
		if _, ok := proposable[op]; !ok {
			t.Errorf("%s is granted to agents but not proposable", op)
		}
	}
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range h.server.routes() {
		key := rt.method + " " + rt.path
		sp, ok := proposable[key]
		if !ok {
			continue
		}
		op := doc.Paths.Find(rt.path).GetOperation(rt.method)
		var creds []string
		for name, p := range op.RequestBody.Value.Content.Get("application/json").Schema.Value.Properties {
			if p.Value.Extensions["x-credential"] == true {
				creds = append(creds, name)
			}
		}
		slices.Sort(creds)
		want := slices.Sorted(slices.Values(sp.credentials))
		if op.OperationID != sp.op || !slices.Equal(creds, want) {
			t.Errorf("%s: operation %s, credentials %v; contract %s, %v", key, sp.op, want, op.OperationID, creds)
		}
	}
}

// A backup target counts once its check passed: a failed check keeps the
// proposal, for the person to enter the credentials again.
func TestBackupProposal(t *testing.T) {
	ctx := context.Background()
	work := pendingTask("work")
	work.UID = "u-work"
	work.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	// The fake cluster gives no UID: each backup request gets the next one.
	requests := 0
	h := newHarnessWith(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if obj.GetName() == cell.BackupTargetRequest {
			requests++
			obj.SetUID(types.UID(fmt.Sprint("req-", requests)))
		}
		return c.Create(ctx, obj, opts...)
	}}, work)
	h.agentTask = "work"
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Actions = mem, mem
	if err := mem.Append(ctx, "u-work", 0, []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}); err != nil {
		t.Fatal(err)
	}
	code, body := h.do("PUT", "/v0/backup-target", "agent", map[string]any{"endpoint": "https://s3.test", "bucket": "backups"})
	if code != 202 {
		t.Fatalf("propose: %d %v", code, body)
	}
	step := field(body, "step")
	var tk cellv1.Task
	phase := func(p cellv1.RunPhase) {
		t.Helper()
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "work"}, &tk); err != nil {
			t.Fatal(err)
		}
		tk.Status.Phase = p
		if err := h.kube.Status().Update(ctx, &tk); err != nil {
			t.Fatal(err)
		}
	}
	phase(cellv1.RunWaitingForInput)
	// What the operator tells about a request (the next by default), and
	// that request gone.
	checked := func(state, msg string, request ...int) {
		t.Helper()
		raw, _ := json.Marshal(cell.BackupTarget{Check: &cell.BackupCheck{State: state, Message: msg, At: h.server.now()}})
		answered := append(request, requests+1)[0]
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus},
			Data: map[string]string{cell.BackupTargetStatusKey: string(raw), cell.BackupTargetStatusRequestKey: fmt.Sprint("req-", answered)}}
		if err := h.kube.Delete(ctx, cm); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		if err := h.kube.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
		req := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetRequest}}
		if err := h.kube.Delete(ctx, req); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	approve := func() (int, any) {
		t.Helper()
		return h.do("POST", "/v0/tasks/work/proposal/approve", "admin", map[string]any{"step": step,
			"credentials": map[string]any{"accessKey": "AK", "secretKey": "SK"}})
	}
	proposal := func() *cellv1.TaskProposal {
		t.Helper()
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "work"}, &tk); err != nil {
			t.Fatal(err)
		}
		return tk.Status.Proposal
	}

	checked(cell.CheckFailed, "403 Forbidden")
	if code, body := approve(); code != 400 || !strings.Contains(fmt.Sprint(body), "403 Forbidden") || proposal() == nil {
		t.Errorf("failed check: %d %v", code, body)
	}
	// A check that does not end in time keeps it too, as does the result of
	// another request.
	checked(cell.CheckPassed, "", requests)
	wait := backupWait
	backupWait = 10 * time.Millisecond
	code, body = approve()
	backupWait = wait
	if code != 504 || proposal() == nil {
		t.Errorf("check still running: %d %v", code, body)
	}
	checked(cell.CheckPassed, "")
	if code, body := approve(); code != 200 || !strings.Contains(fmt.Sprint(field(body, "reply", "text")), "its check passed") || proposal() != nil {
		t.Errorf("passed check: %d %v", code, body)
	}
	// A check that passed and waits for running backups to switch fails no more.
	phase(cellv1.RunRunning)
	if code, body = h.do("PUT", "/v0/backup-target", "agent", map[string]any{"endpoint": "https://s3.test", "bucket": "backups"}); code != 202 {
		t.Fatalf("propose again: %d %v", code, body)
	}
	step = field(body, "step")
	phase(cellv1.RunWaitingForInput)
	checked(cell.CheckRunning, cell.CheckSwitching+"switching once 1 running backups, restores or changes are done")
	if code, body := approve(); code != 200 || !strings.Contains(fmt.Sprint(field(body, "reply", "text")), "check passed; switching once 1") || proposal() != nil {
		t.Errorf("passed, switching: %d %v", code, body)
	}
}

// A proposal of the cell's own model asks for no key.
func TestProposeCellModel(t *testing.T) {
	if _, need, err := proposeModels([]byte(`{"provider":"cell"}`)); err != nil || len(need) != 0 {
		t.Errorf("cell model proposal: %v, %v", need, err)
	}
}
