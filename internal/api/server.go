// Package api is the platform API: the only door into a cell for the UI,
// the CLI and agents. It is a thin layer over the cell's resources and its
// identity. Everything that changes an app becomes a ChangeRequest, which
// an admin approves in a call of its own. The contract is api/openapi.yaml.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/oci"
)

// Roles, from identity groups. An account in none of the groups logs in
// but has no role: the identity also holds everyone who only uses apps.
const (
	RoleAdmin   = "admin"
	RoleManager = "manager"
	RoleAuditor = "auditor"
	RoleAgent   = "agent"
	RoleViewer  = "viewer"
	RoleNone    = "none"

	GroupAdmins   = cell.AdminGroup
	GroupManagers = "cell-managers"
	GroupAuditors = "cell-auditors"
	GroupViewers  = "cell-viewers"
	GroupAgents   = cell.AgentGroup
)

// Managers and auditors read what viewers read, and more on the routes in
// granted: an auditor reads who may do what and what was done, a manager
// decides on changes to their departments' apps (decider says which).
// Neither changes anything else.
var rank = map[string]int{RoleNone: 0, RoleViewer: 1, RoleManager: 1, RoleAuditor: 1, RoleAgent: 2, RoleAdmin: 3}

var granted = map[string]map[string]bool{
	RoleAuditor: {"GET /v0/users": true, "GET /v0/groups": true, "GET /v0/security": true, "GET /v0/login-policy": true, "GET /v0/actions": true, "GET /v0/sso-clients": true},
	RoleManager: {"POST /v0/changes/{name}/approve": true, "POST /v0/changes/{name}/reject": true},
	// An agent's call to a setting is only a proposal (E-202).
	RoleAgent: {"PUT /v0/backup-target": true, "PUT /v0/mail": true, "PUT /v0/models": true, "PUT /v0/models/cell/{name}": true, "POST /v0/deploys": true},
}

// Caller is the authenticated user of a request.
type Caller struct {
	// ID is the account's id, which a later account of the same name does
	// not get.
	ID       string   `json:"-"`
	Username string   `json:"username"`
	Role     string   `json:"role"`
	Groups   []string `json:"groups"`
	// Via is ViaAssistant for a call of the person's own assistant.
	Via string `json:"via,omitempty"`
	// Checked is when the identity last vouched for the login; zero when not known.
	Checked time.Time `json:"-"`
	// For is the role of the person an agent's task works for, when that
	// person is no admin: the agent reads as they would (E-234).
	For string `json:"-"`
}

// ViaAssistant marks a call a person's assistant makes through the MCP
// gateway (E-141).
const ViaAssistant = "assistant"

// ViaA2A marks what an outside agent sends through A2A (E-99): its words,
// not the person's whose token it holds.
const ViaA2A = "a2a"

// RoleOf maps identity groups to an API role: admins may do everything,
// managers decide on their departments' changes, auditors read the record,
// agents read and propose changes, viewers read, everyone else nothing. A
// person in more than one group gets the role that may do most; one among
// the people's roles stays one also in cell-agents: agents are the
// platform's own accounts, and a person reads outside of tasks.
func RoleOf(groups []string) string {
	switch {
	case slices.Contains(groups, GroupAdmins):
		return RoleAdmin
	case slices.Contains(groups, GroupManagers):
		return RoleManager
	case slices.Contains(groups, GroupAuditors):
		return RoleAuditor
	case slices.Contains(groups, GroupViewers):
		return RoleViewer
	case slices.Contains(groups, GroupAgents):
		return RoleAgent
	}
	return RoleNone
}

// Identity is what the API needs from the identity provider.
type Identity interface {
	ListUsers(ctx context.Context) ([]keycloak.User, error)
	CreateUser(ctx context.Context, u keycloak.User, password string) (keycloak.User, error)
	RemoveUser(ctx context.Context, username string) error
	UpdateUser(ctx context.Context, username string, name, email *string) (keycloak.User, error)
	CheckPerson(ctx context.Context, username string) error
	LockUser(ctx context.Context, username string) (keycloak.User, error)
	RemoveLater(ctx context.Context, username string, at time.Time, dropMailbox bool) (keycloak.User, error)
	UnlockUser(ctx context.Context, username string) (keycloak.User, error)
	EndSessions(ctx context.Context, username string) (int, error)
	ResetSecondFactor(ctx context.Context, username string) (int, error)
	SecondFactors(ctx context.Context) (map[string]int, error)
	LoginPolicy(ctx context.Context) (keycloak.LoginPolicy, error)
	SetLoginPolicy(ctx context.Context, p keycloak.LoginPolicy) (keycloak.LoginPolicy, error)
	CreateAppPassword(ctx context.Context, username string) (string, error)
	ListGroups(ctx context.Context) ([]keycloak.Group, error)
	CreateGroup(ctx context.Context, g keycloak.Group) (keycloak.Group, error)
	SetGroupStructure(ctx context.Context, name, kind, parent string) (keycloak.Group, error)
	ChangeGroupMembers(ctx context.Context, group string, add, remove []string) (keycloak.Group, error)
	GetMail(ctx context.Context) (*keycloak.Mail, error)
	InviteUser(ctx context.Context, username string, valid time.Duration) (keycloak.Invite, error)
	CheckAccess(ctx context.Context, app, username string) (bool, error)
	AssistantSignIns(ctx context.Context, username, client string) (int, error)
	SignOutAssistants(ctx context.Context, username, client string) (int, error)
	ListSSO(ctx context.Context) ([]keycloak.SSOClient, error)
	CreateSSO(ctx context.Context, c keycloak.SSOClient) (string, error)
	UpdateSSO(ctx context.Context, c keycloak.SSOClient) error
	RemoveSSO(ctx context.Context, name string) error
	// AdminChanges are changes to who may do what made in the identity
	// itself, not through the platform (E-264).
	AdminChanges(ctx context.Context, since time.Time) ([]keycloak.AdminChange, error)
}

type Server struct {
	Kube client.WithWatch
	// Pods reads container logs (the controller-runtime client cannot).
	Pods     corev1client.PodsGetter
	Identity Identity
	// Authenticate turns a bearer token into a caller.
	Authenticate func(ctx context.Context, token string) (*Caller, error)
	// Transcripts keeps what agents and models said in tasks (E-98); nil
	// answers 503.
	Transcripts Transcripts
	// Notes keeps what agents learn across tasks (E-105); nil answers 503,
	// and tasks start without notes.
	Notes Notes
	// Actions records every changing call and what the operator ran; nil
	// records nothing.
	Actions Actions
	// Registry takes uploaded sources (E-188); nil answers 503.
	Registry *oci.Registry
	// ContextIndex keeps what people share with people and agents (E-147);
	// nil answers 503.
	ContextIndex ContextIndex
	// Usage keeps the tokens of agents' model calls for their budget
	// (E-169); nil records nothing and bounds nothing priced.
	Usage Usage
	// Attachments keeps the files people send to agents (E-209); nil
	// answers 503.
	Attachments Attachments
	// mcpLast keeps how each outside MCP server's last call went, by the
	// endpoint ID of its save.
	mcpLast sync.Map
	// SearchURL is the cell's search engine (E-359); empty means its
	// Service. Fetch reads pages for agents; nil means a client that
	// reaches public addresses only.
	SearchURL string
	Fetch     *http.Client
	// webSeen keeps the addresses each agent task may read (E-359).
	webSeen sync.Map
	// ModelsHost is where clients outside the cell reach its model gateway
	// (E-231); empty leaves the addresses out of a new key's answer.
	ModelsHost string
	// Catalog holds <app>/manifest.yaml files.
	Catalog fs.FS
	OpenAPI []byte
	// Login describes the identity login of first-party clients
	// (GET /v0/login); Console, if set, is served on its own host.
	Login   *Login
	Console *Console
	// A2A, if set, serves each agent's A2A card (E-145).
	A2A *A2A
	// Join, if set, lets more machines join the cell; a local cell has none.
	Join *Join
	// CheckMail checks a mail server before it is taken; nil means a real
	// SMTP check.
	CheckMail func(ctx context.Context, m keycloak.Mail) error
	// CheckDelivery checks that the cell's own mail server can reach the
	// mail servers of the given domains; nil means a real connection.
	CheckDelivery func(ctx context.Context, domains []string) error
	// DNS looks up the own mail server's records; nil means the system's.
	DNS Resolver
	// Mailboxes keeps people's mailboxes on the own mail server (E-120);
	// nil answers 409.
	Mailboxes Mailboxes
	// CheckModels checks a model provider's key before it is taken; nil
	// means a real request to the provider.
	CheckModels func(ctx context.Context, p cell.ModelProvider) error
	// ModelsMetrics is the model gateway's metrics address; empty means the
	// one in the cell.
	ModelsMetrics string
	// Metrics is the metrics store's address; empty means the one in the
	// cell.
	Metrics string
	Now     func() time.Time
	Log     *slog.Logger
	// Send is cell.Mail.Send for the budget warning; tests replace it.
	Send func(ctx context.Context, m cell.Mail, to []string, subject, body string) error
	// SendChannel sends to a warning channel (E-267); nil means
	// notify.Send.
	SendChannel func(ctx context.Context, url, title, body string) error
	// AppTools is the MCP gateway's listener for the API (E-143); empty
	// means the one in the cell.
	AppTools string
	// Apps, if set, is where the API reaches every app's service instead of
	// http://<service>.app-<name>.svc.cluster.local:<port> (tests).
	Apps string
	// Speech is the speech model's address (E-162); empty means the one in
	// the cell.
	Speech string
	// TTS is the voice's address (E-210); empty means the one in the cell.
	TTS string

	grown  grown
	turns  turns
	rights rights
	// mailMu keeps a new mail password and a person's lock, removal or
	// second-factor reset apart, so none is made after its revocation, and
	// an invite and a change of the address it goes to.
	// ponytail: one lock for all people in the one API replica; per person
	// or in the store if either grows.
	mailMu sync.Mutex
	// warning holds the budget warnings under way; warnMu lets one at a time
	// check, send and mark.
	warning sync.WaitGroup
	warnMu  sync.Mutex
	// warnWaits is set while one warning waits for warnMu.
	warnWaits atomic.Bool
	// saved is the model provider an admin saved, told as pending until the
	// operator tells the settings it wrote (E-211): an agent never reads the
	// provider before after its switch.
	// ponytail: in memory, in the one API replica.
	savedMu sync.Mutex
	saved   *savedModels
}

type savedModels struct {
	// at is the settings version the save wrote.
	at   string
	view cell.ModelsView
}

// route is one operation of the API; the tests check the table against
// the OpenAPI document.
type route struct {
	method, path string
	role         string // minimum role; "" means no authentication
	handle       func(w http.ResponseWriter, r *http.Request, c *Caller) error
}

// Viewers read the state of the cell only (E-63): apps, changes, backups,
// machines and the backup target. Tasks, pods, events and logs are for
// agents and admins, people and groups for admins; viewerRoutes in the tests
// pins that list.
func (s *Server) routes() []route {
	return []route{
		{"GET", "/healthz", "", s.healthz},
		{"GET", "/readyz", "", s.healthz},
		{"GET", "/openapi.yaml", "", s.openapi},
		{"GET", "/v0/login", "", s.getLogin},
		{"GET", "/v0/whoami", RoleNone, s.whoami},
		{"GET", "/v0/catalog", RoleViewer, s.listCatalog},
		{"GET", "/v0/catalog/{name}", RoleViewer, s.getCatalogEntry},
		{"GET", "/v0/apps", RoleViewer, s.listApps},
		{"POST", "/v0/apps", RoleAgent, s.installApp},
		{"GET", "/v0/apps/{name}", RoleViewer, s.getApp},
		{"PATCH", "/v0/apps/{name}", RoleAgent, s.updateApp},
		{"DELETE", "/v0/apps/{name}", RoleAgent, s.removeApp},
		{"GET", "/v0/apps/{name}/backups", RoleViewer, s.listBackups},
		{"POST", "/v0/apps/{name}/backups", RoleAgent, s.createBackup},
		{"POST", "/v0/apps/{name}/restore", RoleAgent, s.restoreApp},
		{"POST", "/v0/apps/{name}/copy", RoleAgent, s.copyApp},
		{"POST", "/v0/apps/{name}/restart", RoleAgent, s.restartApp},
		{"GET", "/v0/apps/{name}/access", RoleViewer, s.getAccess},
		{"GET", "/v0/deploys", RoleAdmin, s.listDeploys},
		{"POST", "/v0/deploys", RoleAdmin, s.createDeploy},
		{"POST", "/v0/deploys/upload", RoleAdmin, s.uploadDeploy},
		{"GET", "/v0/deploys/{name}", RoleAgent, s.getDeploy},
		{"GET", "/v0/deploys/{name}/files", RoleAgent, s.listDeployFiles},
		{"POST", "/v0/deploys/{name}/start", RoleAdmin, s.startDeploy},
		{"POST", "/v0/deploys/{name}/adjust", RoleAdmin, s.adjustDeploy},
		{"POST", "/v0/deploys/{name}/cancel", RoleAdmin, s.cancelDeploy},
		{"POST", "/v0/deploys/{name}/again", RoleAdmin, s.againDeploy},
		{"PUT", "/v0/deploys/{name}/credentials", RoleAdmin, s.setDeployCredentials},
		{"PUT", "/v0/deploys/{name}/manifest", RoleAgent, s.setDeployManifest},
		{"PUT", "/v0/apps/{name}/access", RoleAdmin, s.setAccess},
		{"GET", "/v0/users", RoleAdmin, s.listUsers},
		{"POST", "/v0/users", RoleAdmin, s.createUser},
		{"DELETE", "/v0/users/{name}", RoleAdmin, s.removeUser},
		{"PATCH", "/v0/users/{name}", RoleAdmin, s.updateUser},
		{"POST", "/v0/users/{name}/tokens", RoleAdmin, s.createUserToken},
		{"POST", "/v0/users/{name}/invite", RoleAdmin, s.inviteUser},
		{"POST", "/v0/users/{name}/lock", RoleAdmin, s.lockUser},
		{"POST", "/v0/users/{name}/unlock", RoleAdmin, s.unlockUser},
		{"DELETE", "/v0/users/{name}/sessions", RoleAdmin, s.endSessions},
		{"DELETE", "/v0/users/{name}/authenticators", RoleAdmin, s.resetSecondFactor},
		{"GET", "/v0/mailboxes", RoleAdmin, s.listMailboxes},
		{"POST", "/v0/users/{name}/mailbox", RoleAdmin, s.createMailbox},
		{"DELETE", "/v0/users/{name}/mailbox", RoleAdmin, s.removeMailbox},
		{"POST", "/v0/users/{name}/mailbox/passwords", RoleAdmin, s.createMailPassword},
		{"DELETE", "/v0/users/{name}/mailbox/passwords/{id}", RoleAdmin, s.removeMailPassword},
		{"GET", "/v0/security", RoleAdmin, s.security},
		{"GET", "/v0/actions", RoleAdmin, s.listActions},
		{"GET", "/v0/actions/{id}/impact", RoleAdmin, s.actionImpact},
		{"GET", "/v0/login-policy", RoleAdmin, s.getLoginPolicy},
		{"PUT", "/v0/login-policy", RoleAdmin, s.setLoginPolicy},
		{"GET", "/v0/mail", RoleAdmin, s.getMail},
		{"GET", "/v0/mail/domain", RoleAdmin, s.getMailDomain},
		{"PUT", "/v0/mail/domain", RoleAdmin, s.setMailDomain},
		{"GET", "/v0/channels", RoleAdmin, s.listChannels},
		{"PUT", "/v0/channels/{name}", RoleAdmin, s.setChannel},
		{"DELETE", "/v0/channels/{name}", RoleAdmin, s.removeChannel},
		{"POST", "/v0/channels/{name}/test", RoleAdmin, s.testChannel},
		{"GET", "/v0/mail/revoking", RoleAdmin, s.getRevoking},
		{"GET", "/v0/mail/backup", RoleAdmin, s.getMailBackup},
		{"POST", "/v0/mail/restore", RoleAdmin, s.restoreMail},
		{"PUT", "/v0/mail", RoleAdmin, s.setMail},
		{"GET", "/v0/models", RoleAgent, s.getModels},
		// Web access for agents (E-359).
		{"GET", "/v0/web-access", RoleAgent, s.getWebAccess},
		{"PUT", "/v0/web-access", RoleAdmin, s.setWebAccess},
		{"GET", "/v0/web/search", RoleAgent, s.webSearch},
		{"GET", "/v0/web/page", RoleAgent, s.readWebPage},
		{"PUT", "/v0/models", RoleAdmin, s.setModels},
		{"PUT", "/v0/models/routing", RoleAdmin, s.setModelRouting},
		{"DELETE", "/v0/models/providers/{name}", RoleAdmin, s.removeModelProvider},
		{"GET", "/v0/models/usage", RoleAdmin, s.modelsUsage},
		{"GET", "/v0/models/prices", RoleAdmin, s.getModelPrices},
		{"GET", "/v0/models/budget", RoleAdmin, s.getBudget},
		{"PUT", "/v0/models/budget", RoleAdmin, s.setBudget},
		{"GET", "/v0/models/cell", RoleAgent, s.listLocalModels},
		{"GET", "/v0/models/room", RoleAgent, s.getModelRoom},
		{"PUT", "/v0/models/cell/{name}", RoleAdmin, s.setLocalModel},
		{"DELETE", "/v0/models/cell/{name}", RoleAdmin, s.removeLocalModel},
		{"GET", "/v0/models/keys", RoleAdmin, s.listModelKeys},
		{"POST", "/v0/models/keys", RoleAdmin, s.addModelKey},
		{"DELETE", "/v0/models/keys/{name}", RoleAdmin, s.removeModelKey},
		{"GET", "/v0/groups", RoleAdmin, s.listGroups},
		{"POST", "/v0/groups", RoleAdmin, s.createGroup},
		{"PATCH", "/v0/groups/{name}", RoleAdmin, s.setGroupStructure},
		{"PATCH", "/v0/groups/{name}/members", RoleAdmin, s.changeGroupMembers},
		{"GET", "/v0/sso-clients", RoleAdmin, s.listSSO},
		{"POST", "/v0/sso-clients", RoleAdmin, s.createSSO},
		{"PUT", "/v0/sso-clients/{name}", RoleAdmin, s.updateSSO},
		{"DELETE", "/v0/sso-clients/{name}", RoleAdmin, s.removeSSO},
		{"GET", "/v0/changes", RoleViewer, s.listChanges},
		{"GET", "/v0/changes/{name}", RoleViewer, s.getChange},
		{"POST", "/v0/changes/{name}/approve", RoleAdmin, s.approveChange},
		{"POST", "/v0/changes/{name}/reject", RoleAdmin, s.rejectChange},
		{"POST", "/v0/changes/{name}/undo", RoleAdmin, s.undoChange},
		{"GET", "/v0/events", RoleViewer, s.events},
		{"GET", "/v0/apps/{name}/pods", RoleAgent, s.listPods},
		{"GET", "/v0/apps/{name}/logs", RoleAgent, s.appLogs},
		{"GET", "/v0/apps/{name}/events", RoleAgent, s.appEvents},
		{"GET", "/v0/apps/{name}/usage", RoleAgent, s.appUsage},
		{"GET", "/v0/tasks", RoleAgent, s.listTasks},
		{"POST", "/v0/tasks", RoleAdmin, s.createTask},
		{"POST", "/v0/transcriptions", RoleAdmin, s.transcribe},
		{"POST", "/v0/speech", RoleAdmin, s.speak},
		{"POST", "/v0/attachments", RoleAdmin, s.uploadAttachment},
		{"GET", "/v0/tasks/{name}", RoleAgent, s.getTask},
		{"POST", "/v0/tasks/{name}/claim", RoleAgent, s.claimTask},
		{"POST", "/v0/tasks/{name}/finish", RoleAgent, s.finishTask},
		{"POST", "/v0/tasks/{name}/reply", RoleAdmin, s.replyTask},
		{"POST", "/v0/tasks/{name}/stop", RoleAdmin, s.stopTask},
		{"POST", "/v0/tasks/{name}/proposal/approve", RoleAdmin, s.approveProposal},
		{"GET", "/v0/tasks/{name}/items", RoleAgent, s.listItems},
		{"GET", "/v0/tasks/{name}/attachments/{id}", RoleAgent, s.getAttachment},
		{"POST", "/v0/tasks/{name}/items", RoleAgent, s.appendItems},
		{"GET", "/v0/tasks/{name}/stream", RoleAgent, s.taskStream},
		{"POST", "/v0/tasks/{name}/progress", RoleAgent, s.postProgress},
		{"GET", "/v0/notes", RoleAdmin, s.listNotes},
		{"POST", "/v0/notes", RoleAgent, s.createNote},
		{"PUT", "/v0/notes/{id}", RoleAgent, s.updateNote},
		{"DELETE", "/v0/notes/{id}", RoleAgent, s.deleteNote},
		{"POST", "/v0/notes/{id}/restore", RoleAdmin, s.restoreNote},
		{"POST", "/v0/notes/{id}/purge", RoleAdmin, s.purgeNote},
		{"GET", "/v0/health", RoleViewer, s.cellHealth},
		{"GET", "/v0/health/public", "", s.publicHealth},
		{"GET", "/v0/nodes", RoleViewer, s.listNodes},
		{"GET", "/v0/nodes/{name}/usage", RoleViewer, s.nodeHistory},
		{"GET", "/v0/trends", RoleViewer, s.trends},
		{"POST", "/v0/nodes/joins", RoleAdmin, s.createJoin},
		{"POST", "/v0/nodes/{name}/gone", RoleAdmin, s.declareGone},
		{"PATCH", "/v0/nodes/{name}", RoleAdmin, s.describeMachine},
		{"GET", "/v0/nodes/{name}/removal", RoleViewer, s.removalPlanOf},
		{"GET", "/v0/capacity", RoleViewer, s.capacity},
		{"POST", "/v0/nodes/{name}/removal", RoleAdmin, s.removeMachine},
		{"DELETE", "/v0/nodes/{name}/removal", RoleAdmin, s.keepMachine},
		{"GET", "/v0/nodes/join.sh", "", s.joinScript},
		{"GET", "/v0/backup-gaps", RoleViewer, s.listBackupGaps},
		{"GET", "/v0/backup-target", RoleViewer, s.getBackupTarget},
		{"PUT", "/v0/backup-target", RoleAdmin, s.setBackupTarget},
		{"GET", "/v0/backup-settings", RoleViewer, s.getBackupSettings},
		{"PUT", "/v0/backup-settings", RoleAdmin, s.setBackupSettings},
		{"GET", "/v0/apps/{name}/tools", RoleAgent, s.listAppTools},
		{"POST", "/v0/apps/{name}/tools/{tool}", RoleAgent, s.callAppTool},
		{"GET", "/v0/me/assistants", RoleNone, s.getAssistants},
		{"DELETE", "/v0/me/assistants", RoleNone, s.signOutAssistants},
		{"GET", "/v0/agents", RoleAdmin, s.listAgents},
		{"PATCH", "/v0/agents/{name}", RoleAdmin, s.updateAgent},
		{"GET", "/v0/agents/{name}/a2a/.well-known/agent-card.json", "", s.agentCard},
		{"POST", "/v0/agents/{name}/a2a", RoleAdmin, s.callAgent},
		{"GET", "/v0/remote-agents", RoleAgent, s.listRemoteAgents},
		{"PUT", "/v0/remote-agents/{name}", RoleAdmin, s.setRemoteAgent},
		{"DELETE", "/v0/remote-agents/{name}", RoleAdmin, s.removeRemoteAgent},
		{"POST", "/v0/agents/{name}/messages", RoleAgent, s.askAgent},
		{"GET", "/v0/agents/{name}/tasks/{id}", RoleAgent, s.getAgentTask},
		{"POST", "/v0/remote-agents/{name}/messages", RoleAgent, s.sendRemoteMessage},
		{"GET", "/v0/remote-agents/{name}/tasks/{id}", RoleAgent, s.getRemoteTask},
		{"GET", "/v0/mcp-servers", RoleAgent, s.listMCPServers},
		{"PUT", "/v0/mcp-servers/{name}", RoleAdmin, s.setMCPServer},
		{"DELETE", "/v0/mcp-servers/{name}", RoleAdmin, s.removeMCPServer},
		{"GET", "/v0/mcp-servers/{name}/tools", RoleAgent, s.listMCPTools},
		{"POST", "/v0/mcp-servers/{name}/tools/{tool}", RoleAgent, s.callMCPTool},
		{"GET", "/v0/context", RoleNone, s.searchContext},
		// An own app writes with its key, not as a caller (E-239).
		{"POST", "/v0/apps/{name}/documents", "", s.putAppDocuments},
		{"GET", "/v0/apps/{name}/documents", "", s.listAppDocuments},
		{"POST", "/v0/context", RoleNone, s.createContextEntry},
		{"GET", "/v0/context/{id}", RoleNone, s.getContextEntry},
		{"PUT", "/v0/context/{id}", RoleNone, s.updateContextEntry},
		{"DELETE", "/v0/context/{id}", RoleNone, s.deleteContextEntry},
	}
}

// Handler serves the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		mux.HandleFunc(rt.method+" "+rt.path, s.wrap(rt))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.onConsole(r) {
			s.serveConsole(w, r)
			return
		}
		writeError(w, errorf(http.StatusNotFound, "no such endpoint: %s %s", r.Method, r.URL.Path))
	})
	return mux
}

func (s *Server) wrap(rt route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A GET has no body. Go would wait for an announced one before any
		// answer, so it is refused at once: the read ends now, and the
		// connection closes after the answer.
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.ContentLength != 0 {
			if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
				writeError(w, errorf(http.StatusInternalServerError, "%v", err))
				return
			}
			_ = r.Body.Close() // fails at once on a body not yet sent; the answer is the same
			writeError(w, errorf(http.StatusBadRequest, "a %s request has no body", r.Method))
			return
		}
		var c *Caller
		if rt.role != "" {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				writeError(w, errorf(http.StatusUnauthorized, "missing bearer token"))
				return
			}
			var err error
			if c, err = s.Authenticate(r.Context(), token); err != nil {
				writeError(w, errorf(http.StatusUnauthorized, "invalid token: %v", err))
				return
			}
			if got, ok := rank[c.Role]; (!ok || got < rank[rt.role]) && !granted[c.Role][rt.method+" "+rt.path] {
				if c.Role == RoleNone {
					s.refuse(rt, w, r, c, errorf(http.StatusForbidden, "%s is in none of the groups %s: ask an admin for access", c.Username, strings.Join([]string{GroupViewers, GroupAuditors, GroupManagers, GroupAdmins}, ", ")))
					return
				}
				s.refuse(rt, w, r, c, errorf(http.StatusForbidden, "needs role %s, you are %s", rt.role, c.Role))
				return
			}
			if c.Via == ViaAssistant && !forAssistants(rt) {
				s.refuse(rt, w, r, c, errorf(http.StatusForbidden, "an assistant may not call %s %s: do it in the console", rt.method, rt.path))
				return
			}
			if c.Role == RoleAgent {
				ctx, err := s.withAgent(r.Context(), c)
				if err != nil {
					s.refuse(rt, w, r, c, err)
					return
				}
				r = r.WithContext(ctx)
			}
			if c.Role == RoleAgent && !freeOfTask(r, rt.method+" "+rt.path) {
				ctx, err := s.inTask(r, c)
				if err != nil {
					s.refuse(rt, w, r, c, err)
					return
				}
				r = r.WithContext(ctx)
				w.Header().Set(StepHeader, strconv.Itoa(taskOf(ctx).Step))
				sw := &statusWriter{ResponseWriter: w, step: true}
				defer func() {
					// A call its handler aborted, such as a log stream that
					// broke, has no answer: its step shows nothing.
					if p := recover(); p != nil {
						panic(p)
					}
					s.answered(context.WithoutCancel(ctx), sw)
				}()
				w = sw
				// Checked on every call, after it is recorded: an agent whose
				// spec an admin narrows stops at its next call. It reads and
				// changes only the app its task is about: what one app's logs
				// say must not end up in another's.
				a, task := agentOf(ctx), taskOf(ctx)
				err = mayTake(a, task.Kind, task.App)
				if err == nil {
					err = mayCall(a, rt.method, rt.path)
				}
				if err == nil {
					err = s.ancestorsMay(ctx, task, rt.method, rt.path)
				}
				if err == nil && strings.HasPrefix(rt.path, "/v0/apps/{name}") && r.PathValue("name") != task.App {
					// Or its copy (E-319), which it reads and changes too.
					_, err = s.changeTarget(r.Context(), cellv1.ChangeRequestSpec{App: r.PathValue("name")}, task)
				}
				if err == nil && strings.HasPrefix(rt.path, "/v0/deploys/{name}") {
					err = s.deployOfTask(r.Context(), r.PathValue("name"))
				}
				if err == nil {
					var narrow *Caller
					if narrow, err = s.forRequester(ctx, c, rt); err == nil {
						c = narrow
					}
				}
				if err == nil && task.Private && carriesOut[rt.method+" "+rt.path] {
					err = errorf(http.StatusForbidden, "task %s read what only %s reads: it writes no note, calls no outside tool and messages no remote agent", task.Name, task.Requester.Name)
				}
				if err != nil {
					s.refuse(rt, w, r, c, err)
					return
				}
			}
		}
		run := rt
		if sp, ok := proposable[rt.method+" "+rt.path]; ok && sp.check != nil && c != nil && c.Role == RoleAgent {
			run.handle = s.propose(sp)
		}
		if c != nil && c.Role == RoleAgent && carriesOut[rt.method+" "+rt.path] {
			// A call it made in parallel may have marked the task since
			// (E-236): checked again right before this one runs.
			h := run.handle
			run.handle = func(w http.ResponseWriter, r *http.Request, c *Caller) error {
				if err := s.stillOpen(r.Context()); err != nil {
					return err
				}
				return h(w, r, c)
			}
		}
		if rt.method != http.MethodGet && s.Actions != nil && !unrecorded[rt.method+" "+rt.path] {
			s.act(run, w, r, c)
			return
		}
		if err := run.handle(w, r, c); err != nil {
			s.fail(w, r, err)
		}
	}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		s.log().Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		apiErr = errorf(http.StatusInternalServerError, "%v", err)
	}
	writeError(w, apiErr)
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Error is an API error with its HTTP status.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func errorf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, args...)}
}

func writeError(w http.ResponseWriter, e *Error) {
	writeJSON(w, e.Status, map[string]string{"error": e.Msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readJSON decodes a request body strictly: unknown fields are an error, so
// nobody can slip an approval into a request.
func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errorf(http.StatusBadRequest, "request body: %v", err)
	}
	return nil
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request, _ *Caller) error {
	w.Header().Set("Content-Type", "text/plain")
	_, err := io.WriteString(w, "ok\n")
	return err
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request, _ *Caller) error {
	w.Header().Set("Content-Type", "application/yaml")
	_, err := w.Write(s.OpenAPI)
	return err
}
