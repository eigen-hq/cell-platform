package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TaskHeader names the task an agent's API call belongs to; the API records
// the call as a step of it (internal/api.TaskHeader).
const TaskHeader = "X-Cell-Task"

// StepHeader is the number of the step the API recorded a call as
// (internal/api.StepHeader).
const StepHeader = "X-Cell-Step"

// CallHeader names a tool call by its place in the task's transcript, so
// the API runs a change once though the agent restarts (internal/api.
// CallHeader, E-171).
const CallHeader = "X-Cell-Call"

// AttemptHeader carries the claim the agent runs a task under
// (internal/api.AttemptHeader, E-171).
const AttemptHeader = "X-Cell-Attempt"

type callKey struct{}

type attemptKey struct{}

// withAttempt sends the claim attempt with the API calls made with ctx.
func withAttempt(ctx context.Context, attempt int) context.Context {
	return context.WithValue(ctx, attemptKey{}, strconv.Itoa(attempt))
}

// withCall names the API calls made with ctx as the tool call at position
// at of the task's transcript.
func withCall(ctx context.Context, at int) context.Context {
	return context.WithValue(ctx, callKey{}, strconv.Itoa(at))
}

// API is the platform API as the agent's account sees it. The account logs
// in with username and app password (client credentials grant).
type API struct {
	URL      string // e.g. http://cell-api.cell-system.svc
	TokenURL string // the identity's token endpoint
	ClientID string // the API's client in the identity
	Username string
	Password string
	HTTP     *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (c *API) bearer(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.ClientID},
		"username": {c.Username}, "password": {c.Password}, "scope": {"openid profile"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, bytes.NewBufferString(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("login as %s: HTTP %d: %s", c.Username, resp.StatusCode, body)
	}
	c.token = tok.AccessToken
	c.expires = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - time.Minute)
	return c.token, nil
}

// Event is what the event stream tells of a change (GET /v0/events): of a
// task, only that it moved.
type Event struct {
	Type  string `json:"type"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

// Events follows the event stream until it ends or ctx does; up is called
// once the stream is open.
func (c *API) Events(ctx context.Context, up func(), on func(Event)) error {
	token, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/v0/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	stream := *c.HTTP
	stream.Timeout = 0 // the stream stays open; ctx ends it
	resp, err := stream.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			c.mu.Lock()
			c.token = "" // log in again at the next try
			c.mu.Unlock()
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("event stream: HTTP %d: %s", resp.StatusCode, body)
	}
	up()
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue // event names, keepalives
		}
		var e Event
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return fmt.Errorf("event stream: %w", err)
		}
		on(e)
	}
	return lines.Err()
}

// Do calls the API on behalf of task ("" outside a task) and returns status
// and body.
func (c *API) Do(ctx context.Context, method, path, task string, in any) (int, []byte, error) {
	code, body, _, err := c.do(ctx, method, path, task, in)
	return code, body, err
}

// do is Do with the answer's headers.
func (c *API) do(ctx context.Context, method, path, task string, in any) (int, []byte, http.Header, error) {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return 0, nil, nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		token, err := c.bearer(ctx)
		if err != nil {
			return 0, nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.URL+path, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if a, ok := ctx.Value(attemptKey{}).(string); ok {
			req.Header.Set(AttemptHeader, a)
		}
		if task != "" {
			req.Header.Set(TaskHeader, task)
			if k, ok := ctx.Value(callKey{}).(string); ok {
				req.Header.Set(CallHeader, k)
			}
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		// The platform's own API bounds what it answers (logs, events); the
		// tools cap what reaches the model. A cap here would break lists.
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return 0, nil, nil, err
		}
		// A token the identity revoked early: log in again, once.
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.mu.Lock()
			c.token = ""
			c.mu.Unlock()
			continue
		}
		return resp.StatusCode, body, resp.Header, nil
	}
}
