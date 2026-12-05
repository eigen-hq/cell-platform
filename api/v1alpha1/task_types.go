package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Task is work for an agent that no rule covers: find out why an app or the
// cell needs attention, turn a Compose file into a manifest, or do what a person asked. An agent claims it,
// works only through the platform API, and the API records every call it
// makes as a step, so the task is the agent's part of the change log. What
// the agent wants changed it proposes as ChangeRequests that name the task.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.app`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Assignee",type=string,JSONPath=`.status.assignee`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Task struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TaskSpec   `json:"spec"`
	Status TaskStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a task is immutable; create a new one"
// +kubebuilder:validation:XValidation:rule="self.kind != 'package' || has(self.app)",message="a package task names its app"
type TaskSpec struct {
	// Kind: diagnose (find the cause of an app's trouble, or without App
	// the cell's, and propose the repair), package (make a manifest from Input and propose installing
	// it as App) or ask (do what a person asked in Input, about App if set).
	// +kubebuilder:validation:Enum=diagnose;package;ask
	Kind string `json:"kind"`
	// App to diagnose, the name the packaged app gets, or the app an ask is
	// about. A task without one is about the cell: it sees the cell, not
	// the inside of an app.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`
	App string `json:"app,omitempty"`
	// Input: what the operator saw (diagnose), the Compose file (package)
	// or the person's request (ask).
	// +kubebuilder:validation:MaxLength=65536
	Input     string    `json:"input,omitempty"`
	Requester Requester `json:"requester"`
	// Agent is the only agent that may take the task: the one a caller
	// addressed over A2A (E-145). Empty lets any agent that takes such
	// tasks claim it.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`
	Agent string `json:"agent,omitempty"`
	// Parent is the task whose agent asked for this one (E-165).
	// +kubebuilder:validation:MaxLength=253
	Parent string `json:"parent,omitempty"`
	// Ancestors are the agents of the tasks above this one, the nearest
	// last: a call is allowed only if each of them may make it too.
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:MaxLength=30
	Ancestors []string `json:"ancestors,omitempty"`
	// Effort is how hard the agent works on the task: how long the model
	// reasons, how many model calls it gets and how much it checks. Empty
	// is high. A child task gets its parent's (E-167).
	// +kubebuilder:validation:Enum=low;medium;high
	Effort string `json:"effort,omitempty"`
	// Model is the model the task asks for, by its name in the model
	// gateway: <provider>/<model> or a model the cell runs; empty for its
	// agent's (E-280).
	// +kubebuilder:validation:MaxLength=200
	Model string `json:"model,omitempty"`
	// Attachments are the files the person sent with an ask (E-209).
	// +kubebuilder:validation:MaxItems=4
	Attachments []TaskAttachment `json:"attachments,omitempty"`
}

// TaskAttachment is a file a person sent with a task or a reply (E-209);
// its data is in the platform database, where it stays 30 days.
type TaskAttachment struct {
	// +kubebuilder:validation:MaxLength=64
	ID string `json:"id"`
	// +kubebuilder:validation:MaxLength=256
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=image/png;image/jpeg;image/gif;image/webp;application/pdf;text/plain
	MediaType string `json:"mediaType"`
	// +kubebuilder:validation:Minimum=0
	Size int64 `json:"size"`
}

type TaskStatus struct {
	// Pending until an agent claims it, Running while it works, then
	// Succeeded, Failed, or WaitingForInput when the agent asked the person
	// something. A reply makes it Pending again, for the same agent (E-99).
	// A stop makes it Failed (E-101). News of a change the task proposed
	// makes an answered task Pending again too (E-109).
	Phase      RunPhase     `json:"phase,omitempty"`
	Assignee   string       `json:"assignee,omitempty"`
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// From is the position in the task's transcript where the current run
	// starts: an agent that restarts takes the run up again from there
	// (E-184).
	// +kubebuilder:validation:Minimum=0
	From *int32 `json:"from,omitempty"`
	// Attempts counts how often an agent took a run of the task up again
	// after it restarted (E-184), over the task's life.
	Attempts int32 `json:"attempts,omitempty"`
	// For is the role of the person the task works for at its first claim
	// (E-234): what its conversation holds was read with that role, so a
	// later claim or model call under a lower one stops it.
	For string `json:"for,omitempty"`
	// Private says the task read what only the person it works for reads
	// (E-236): it writes no note, calls no outside tool and messages no
	// remote agent, and only that person replies to it.
	Private bool `json:"private,omitempty"`
	// Result is the agent's answer: the cause it found and what it
	// proposed, or why it could not. With an Answer it is the answer as
	// plain text.
	// +kubebuilder:validation:MaxLength=16384
	Result string `json:"result,omitempty"`
	// Answer is the agent's answer in parts, when it gave one (E-100):
	// what it understood, what it found with the steps that show it, and
	// the options with the one it recommends.
	Answer *TaskAnswer `json:"answer,omitempty"`
	// Reply is the last reply: a person's answer to the agent's question
	// or follow-up, or the platform's news of a change the task proposed
	// (E-109). The agent adds it to the task's transcript, which keeps
	// every reply, and goes on (E-99).
	Reply *TaskReply `json:"reply,omitempty"`
	// Queued are people's messages sent while the agent works (E-218),
	// oldest first: the agent reads them before its next model call, and
	// the API drops each as the agent adds it to the transcript. A run that
	// ends with messages queued goes on with the first as its reply.
	// +kubebuilder:validation:MaxItems=8
	Queued []TaskReply `json:"queued,omitempty"`
	// Proposal is a setting of the cell the agent proposed in the task
	// (E-202): a person approves it there and enters its credentials. A
	// later proposal replaces it, a reply drops it.
	Proposal *TaskProposal `json:"proposal,omitempty"`
	// Stopped tells who stopped the task and when (E-101); a reply clears
	// it.
	Stopped *TaskStop `json:"stopped,omitempty"`
	// Received is, by change, the news a receipt answered (E-109): the API
	// records it as it accepts the receipt, and a later answer or reply
	// leaves it.
	Received map[string]string `json:"received,omitempty"`
	// Runs are the task's ended runs, oldest first: a reply to an answered
	// task starts a new run, and A2A shows each run as a task of its own
	// (E-145). Only the last MaxRuns are kept.
	// +kubebuilder:validation:MaxItems=20
	Runs []TaskRun `json:"runs,omitempty"`
}

// MaxRuns is the most ended runs a task keeps (status.runs MaxItems).
const MaxRuns = 20

// TaskRun is how one run of a task ended.
type TaskRun struct {
	// +kubebuilder:validation:Minimum=1
	Number     int32        `json:"number"`
	Phase      RunPhase     `json:"phase"`
	Stopped    bool         `json:"stopped,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// Result is the start of the run's result.
	// +kubebuilder:validation:MaxLength=4096
	Result string `json:"result,omitempty"`
}

// Run is the number of the task's current run, from 1.
func (s *TaskStatus) Run() int32 {
	if len(s.Runs) == 0 {
		return 1
	}
	return s.Runs[len(s.Runs)-1].Number + 1
}

// Approving tells whether a person approves the task's proposal at now.
func (s *TaskStatus) Approving(now time.Time) bool {
	p := s.Proposal
	return p != nil && p.ApprovingUntil != nil && now.Before(p.ApprovingUntil.Time)
}

// MaxQueued is the most messages a task queues (status.queued MaxItems).
const MaxQueued = 8

// GoOn ends the run and starts the next with the oldest queued message,
// after r is queued, if set: a reply never overtakes one queued before
// it (E-218). The task must have a message queued or r.
func (s *TaskStatus) GoOn(r *TaskReply) {
	if r != nil {
		s.Queued = append(s.Queued, *r)
	}
	s.EndRun()
	next := s.Queued[0]
	s.Phase, s.FinishedAt, s.Stopped, s.Reply, s.Queued = RunPending, nil, nil, &next, s.Queued[1:]
	if len(s.Queued) == 0 {
		s.Queued = nil
	}
}

// EndRun keeps how the current run ended before a reply starts the next:
// a run that waits for input goes on instead. It drops the oldest run past
// MaxRuns.
func (s *TaskStatus) EndRun() {
	if s.Phase != RunSucceeded && s.Phase != RunFailed {
		return
	}
	result := []rune(s.Result)
	if len(result) > 4096 {
		result = result[:4096]
	}
	s.Runs = append(s.Runs, TaskRun{Number: s.Run(), Phase: s.Phase, Stopped: s.Stopped != nil, FinishedAt: s.FinishedAt, Result: string(result)})
	if len(s.Runs) > MaxRuns {
		s.Runs = s.Runs[len(s.Runs)-MaxRuns:]
	}
}

// MaxSteps is the most steps a run of a task holds (E-245): it keeps a
// runaway agent from going on without end. The steps live in the platform
// database.
const MaxSteps = 200

type TaskStop struct {
	By string      `json:"by"`
	At metav1.Time `json:"at"`
}

// TaskAnswer is an agent's answer in the parts a consultant's has (E-100).
type TaskAnswer struct {
	// Summary is the answer in a few sentences.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2000
	Summary string `json:"summary"`
	// Understood is what the agent took the task to be.
	// +kubebuilder:validation:MaxLength=1000
	Understood string `json:"understood,omitempty"`
	// +kubebuilder:validation:MaxItems=12
	Findings []TaskFinding `json:"findings,omitempty"`
	// +kubebuilder:validation:MaxItems=4
	Options []TaskOption `json:"options,omitempty"`
	// Receipt is the agent's verdict on a change the task proposed, once
	// the change ended (E-109).
	Receipt *TaskReceipt `json:"receipt,omitempty"`
	// Blocks show readings of the task's steps with the console's own
	// components (E-126).
	// +kubebuilder:validation:MaxItems=6
	Blocks []TaskBlock `json:"blocks,omitempty"`
	// Affected, Healthy and Unchecked are the scope of the answer: what
	// the problem touches, what the agent checked and found healthy, and
	// what it did not check (E-173).
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=200
	Affected []string `json:"affected,omitempty"`
	// +kubebuilder:validation:MaxItems=8
	Healthy []TaskChecked `json:"healthy,omitempty"`
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=200
	Unchecked []string `json:"unchecked,omitempty"`
}

// TaskChecked is one thing the agent checked and found healthy, with the
// steps of the task whose results show it.
type TaskChecked struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	What string `json:"what"`
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:Minimum=1
	Steps []int32 `json:"steps,omitempty"`
}

// TaskBlock is one component of the answer in the A2UI shape: an id, the
// component from the catalog and its properties. It shows what one step
// of the task read; the console reads it again with the viewer's rights.
type TaskBlock struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]{0,31}$`
	ID string `json:"id"`
	// +kubebuilder:validation:Enum=UsageChart;AppState;Containers;LogExcerpt;Events;Change
	Component string `json:"component"`
	// Step is the number of the step (from 1) whose reading the block shows.
	// +kubebuilder:validation:Minimum=1
	Step int32 `json:"step"`
	// +kubebuilder:validation:MaxLength=120
	Title string `json:"title,omitempty"`
	// Figure is what a UsageChart draws.
	// +kubebuilder:validation:Enum=memory;cpu
	Figure string `json:"figure,omitempty"`
	// Container narrows Containers to one container.
	// +kubebuilder:validation:MaxLength=63
	Container string `json:"container,omitempty"`
	// Find marks the lines of a LogExcerpt or the events of Events that
	// contain it.
	// +kubebuilder:validation:MaxLength=200
	Find string `json:"find,omitempty"`
	// Call and At are the step's call and when it ran, set by the API as it
	// accepts the answer: the steps live in the platform database (E-245).
	// +kubebuilder:validation:MaxLength=1024
	Call string       `json:"call,omitempty"`
	At   *metav1.Time `json:"at,omitempty"`
}

// TaskReceipt says whether a change did what the agent proposed it for:
// worked, didNotWork, or unclear while the evidence does not tell yet.
// The answer's findings carry the evidence.
type TaskReceipt struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Change string `json:"change"`
	// +kubebuilder:validation:Enum=worked;didNotWork;unclear
	Outcome string `json:"outcome"`
}

// TaskFinding is one thing the agent found, with the steps of the task
// whose results show it.
type TaskFinding struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1000
	Claim string `json:"claim"`
	// +kubebuilder:validation:Enum=confirmed;suspected;ruledOut
	Status string `json:"status"`
	// Steps are numbers of the task's steps (from 1).
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:Minimum=1
	Steps []int32 `json:"steps,omitempty"`
	// Quote is the figure or line the claim rests on, word for word from
	// the result of one of its steps: the API finds it there (E-247).
	// +kubebuilder:validation:MaxLength=300
	Quote string `json:"quote,omitempty"`
}

// TaskOption is one way to go on. At most one option of an answer is
// recommended. Options that name changes exclude each other: approving one
// closes the others (E-247).
type TaskOption struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	Title string `json:"title"`
	// +kubebuilder:validation:MaxLength=1000
	Why string `json:"why,omitempty"`
	// Change is the ChangeRequest the agent proposed in the task for it.
	// +kubebuilder:validation:MaxLength=253
	Change      string `json:"change,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	// Risk, Effort and Done let a person weigh options at a glance
	// (E-220): what can go wrong, what it takes, and the check that says
	// it worked. Risk is the change's, set by the API (E-247): an option
	// without a change has none.
	// +kubebuilder:validation:Enum=low;medium;high
	Risk string `json:"risk,omitempty"`
	// +kubebuilder:validation:MaxLength=200
	Effort string `json:"effort,omitempty"`
	// +kubebuilder:validation:MaxLength=300
	Done string `json:"done,omitempty"`
}

type TaskReply struct {
	By string `json:"by"`
	// ByID is the account id of the person who sent it: a private task
	// keeps only its requester's messages (E-236).
	ByID string `json:"byID,omitempty"`
	// Via is "a2a" when an outside agent sent it with the person's token:
	// a private task drops it as well (E-236); ViaPlatform when the platform
	// wrote it for the person, such as the confirmation of their decision.
	Via string      `json:"via,omitempty"`
	At  metav1.Time `json:"at"`
	// +kubebuilder:validation:MaxLength=16384
	Text string `json:"text"`
	// Change is set when the reply is the platform's news of that change
	// (E-109): the answer to it carries a receipt for it.
	// +kubebuilder:validation:MaxLength=253
	Change string `json:"change,omitempty"`
	// Attachments are the files the person sent with the reply (E-209).
	// +kubebuilder:validation:MaxItems=4
	Attachments []TaskAttachment `json:"attachments,omitempty"`
}

// TaskProposal is a setting or an outside call an agent proposed instead
// of doing it (E-202, E-203). It never holds a credential.
type TaskProposal struct {
	// Operation is the setting's operationId, such as setBackupTarget.
	// +kubebuilder:validation:Enum=setBackupTarget;setMail;setModels;setCellModel;callMCPTool;createDeploy
	Operation string `json:"operation"`
	// Values are the request's fields as the agent gave them, as JSON.
	// +kubebuilder:validation:MaxLength=16384
	Values string `json:"values"`
	// Credentials are the fields a person enters as they approve.
	// +kubebuilder:validation:MaxItems=8
	Credentials []string `json:"credentials,omitempty"`
	// Step is the agent's call that proposed it; an approval names it.
	// +kubebuilder:validation:Minimum=1
	Step int32       `json:"step"`
	At   metav1.Time `json:"at"`
	// ApprovingUntil bounds a person's approval that runs now: the platform
	// tells the task no news before it ends.
	ApprovingUntil *metav1.Time `json:"approvingUntil,omitempty"`
	// Sent is when the approved request went out of the cell (E-203): it
	// does not go again, and a reply ends the proposal.
	Sent *metav1.Time `json:"sent,omitempty"`
	// Outcome is what the sent call answered, or how it failed, when the
	// agent did not hear of it: a person passes it on in a reply.
	Outcome string `json:"outcome,omitempty"`
}

// +kubebuilder:object:root=true
type TaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Task `json:"items"`
}

func init() {
	register(&Task{}, &TaskList{})
}

// IsPrivate says the task read what only its requester reads, or was asked
// for by a task that did: its input may hold it (E-236).
func (t *Task) IsPrivate() bool {
	return t.Status.Private || t.Annotations[PrivateAnnotation] == "true"
}

// PrivateAnnotation marks a child of a private task (E-236).
var PrivateAnnotation = GroupVersion.Group + "/private"

// ViaPlatform marks a reply the platform writes for a person, such as the
// confirmation of a decision they made: not another person's words, so a
// private task keeps it (E-236).
const ViaPlatform = "platform"
