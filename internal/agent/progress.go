package agent

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// progress shows what the model streams of a turn to the people who follow
// the task: it posts the text and reasoning that came, every 300 ms and
// when the turn ends (POST /v0/tasks/{name}/progress, E-246). They are
// shown, not kept: the turn goes into the transcript as before, and a post
// that fails is logged and lost.
type progress struct {
	a    *Agent
	path string
	// post sends one post at a time, so the deltas arrive in order.
	post sync.Mutex
	mu   sync.Mutex
	// id names the answer the deltas belong to; a new one starts with each
	// attempt of a model call.
	id              string
	text, reasoning strings.Builder
}

type progressPost struct {
	Message   string `json:"message"`
	Text      string `json:"text,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}

// progress posts the progress of task's model calls every 300 ms until stop
// is called.
func (a *Agent) progress(ctx context.Context, task string) (p *progress, stop func()) {
	p = &progress{a: a, path: "/v0/tasks/" + url.PathEscape(task) + "/progress"}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				p.send(ctx)
			}
		}
	}()
	return p, func() { cancel(); <-done }
}

// add takes what a model call streamed.
func (p *progress) add(d delta) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d.Start {
		p.id = rand.Text()
		p.text.Reset()
		p.reasoning.Reset()
		return
	}
	p.text.WriteString(d.Text)
	p.reasoning.WriteString(d.Reasoning)
}

// send posts what came since the last post.
func (p *progress) send(ctx context.Context) {
	p.post.Lock()
	defer p.post.Unlock()
	p.mu.Lock()
	in := progressPost{Message: p.id, Text: p.text.String(), Reasoning: p.reasoning.String()}
	p.text.Reset()
	p.reasoning.Reset()
	p.mu.Unlock()
	if in.Text == "" && in.Reasoning == "" {
		return
	}
	// A post that hangs must not hold the turn.
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	code, body, err := p.a.API.Do(pctx, http.MethodPost, p.path, "", in)
	if err == nil && code != http.StatusNoContent {
		err = fmt.Errorf("HTTP %d: %s", code, body)
	}
	if err != nil && ctx.Err() == nil {
		p.a.Log.Warn("progress lost", "call", "POST "+p.path, "error", err)
	}
}
