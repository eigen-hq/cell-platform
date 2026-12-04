package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Model is the client of the cell's model gateway (E-80). It speaks Chat
// Completions, which the gateway translates to every provider (E-94); this
// file alone knows that wire format, the loop works with message.
type Model struct {
	// URL is the gateway's base URL.
	URL string
	// Key is the agent's own key to the gateway, sent as a Bearer token (E-81).
	Key string
	// Name is the model the agent asks for; the gateway sends the one an
	// admin set.
	Name string
	HTTP *http.Client
	// Retries are the attempts after the first while the gateway is busy or
	// unreachable.
	Retries int
	// Wait, if set, runs before each retry and tells the model to ask for
	// then: a gateway that restarts for another provider cuts calls (E-211),
	// and the agent's own model may change meanwhile (E-201).
	Wait func(context.Context) (string, error)
}

// message is one turn of a conversation.
type message struct {
	// Role is "system", "user", "assistant" or "tool".
	Role string
	Text string
	// Calls are an assistant's tool calls.
	Calls []toolCall
	// CallID is the call a tool message answers.
	CallID string
	// Name is the person who wrote a user message, a reply (E-99): the
	// transcript keeps it, the model does not get it.
	Name string
	// Reasoning and Signature are the provider's reasoning on an assistant
	// turn; they go back unchanged, since a provider may need them to go on.
	Reasoning, Signature string
	// Files are the files a person sent with a user message (E-209).
	Files []file
}

// file is a file a person sent to the agent (E-209). data is its text, or
// its content as a data URL, once loaded; empty when it is no longer kept.
type file struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	data      string
}

type toolCall struct {
	ID, Name string
	Args     json.RawMessage
}

type wireMessage struct {
	Role               string     `json:"role"`
	Content            any        `json:"content"`
	ToolCalls          []wireCall `json:"tool_calls,omitempty"`
	ToolCallID         string     `json:"tool_call_id,omitempty"`
	ReasoningContent   string     `json:"reasoning_content,omitempty"`
	ReasoningSignature string     `json:"reasoning_signature,omitempty"`
}

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

// usage is what model calls used, as the API counts it (E-169), and the
// model the gateway named in its answer.
// ponytail: cache reads count at the full input price and cache writes at
// 1.25 times it, Anthropic's 5-minute cache: an upper bound but for 1-hour
// writes (2 times); price them apart when a provider's cache matters.
type usage struct {
	// Call names the model calls of one post (E-184).
	Call   string `json:"call,omitempty"`
	Model  string `json:"model,omitempty"`
	Input  int64  `json:"inputTokens"`
	Output int64  `json:"outputTokens"`
}

// content is what the model reads of msg: its text, then each file a
// person sent under its name (E-209), in the parts the gateway translates
// for every provider. A file in sent went with an earlier message of the
// request: it goes once, so a task's files stay within its bounds.
func content(msg message, sent map[string]bool) any {
	if len(msg.Files) == 0 {
		return msg.Text
	}
	var parts []map[string]any
	text := func(s string) { parts = append(parts, map[string]any{"type": "text", "text": s}) }
	if msg.Text != "" {
		text(msg.Text)
	}
	for _, f := range msg.Files {
		switch {
		case f.data == "":
			text(fmt.Sprintf("[file %s is no longer kept]", f.Name))
		case sent[f.ID]:
			text(fmt.Sprintf("[file %s, as sent above]", f.Name))
		case f.MediaType == "text/plain":
			text(fmt.Sprintf("File %s:\n\n%s", f.Name, f.data))
		case f.MediaType == "application/pdf":
			text(fmt.Sprintf("File %s:", f.Name))
			parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"filename": f.Name, "file_data": f.data}})
		default:
			text(fmt.Sprintf("File %s:", f.Name))
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": f.data}})
		}
		sent[f.ID] = true
	}
	return parts
}

// delta is what a model call streamed since the last one: text and
// reasoning as they come. Start says an answer starts: what came before,
// of an attempt that failed, is void.
type delta struct {
	Text, Reasoning string
	Start           bool
}

// completion is the gateway's answer, streamed or not.
type completion struct {
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   *struct {
		Input  int64 `json:"prompt_tokens"`
		Output int64 `json:"completion_tokens"`
		Total  int64 `json:"total_tokens"`
		// CacheWrite is in Input too: Anthropic's cache writes.
		CacheWrite int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type choice struct {
	Message      wireMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// complete asks the model for its next turn at an effort (low, medium,
// high). stop is why the model ended it: "stop", "tool_calls", "length" or
// "content_filter"; used is what the call used. The answer streams: on, if
// set, gets its text and reasoning as they come.
func (m *Model) complete(ctx context.Context, msgs []message, tools []tool, effort string, on func(delta)) (reply message, stop string, used usage, err error) {
	type streamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	}
	req := struct {
		Model         string        `json:"model"`
		Messages      []wireMessage `json:"messages"`
		Tools         []wireTool    `json:"tools,omitempty"`
		MaxTokens     int           `json:"max_completion_tokens"`
		Effort        string        `json:"reasoning_effort"`
		Stream        bool          `json:"stream"`
		StreamOptions streamOptions `json:"stream_options"`
	}{Model: m.Name, MaxTokens: 16000, Effort: effort, Stream: true, StreamOptions: streamOptions{IncludeUsage: true}}
	sent := map[string]bool{}
	for _, msg := range msgs {
		w := wireMessage{Role: msg.Role, Content: content(msg, sent), ToolCallID: msg.CallID,
			ReasoningContent: msg.Reasoning, ReasoningSignature: msg.Signature}
		for _, c := range msg.Calls {
			wc := wireCall{ID: c.ID, Type: "function"}
			wc.Function.Name, wc.Function.Arguments = c.Name, string(c.Args)
			w.ToolCalls = append(w.ToolCalls, wc)
		}
		req.Messages = append(req.Messages, w)
	}
	for _, t := range tools {
		wt := wireTool{Type: "function"}
		wt.Function.Name, wt.Function.Description, wt.Function.Parameters = t.Name, t.Description, t.Params
		req.Tools = append(req.Tools, wt)
	}
	if on == nil {
		on = func(delta) {}
	}
	var body []byte
	res, err := m.post(ctx, func() ([]byte, error) {
		req.Model = m.Name
		body, err = json.Marshal(req)
		return body, err
	}, on)
	if err != nil {
		return message{}, "", usage{}, err
	}
	if len(res.Choices) == 0 {
		return message{}, "", usage{}, errors.New("answer of the gateway without a choice")
	}
	w := res.Choices[0].Message
	text, ok := w.Content.(string)
	if !ok && w.Content != nil {
		return message{}, "", usage{}, fmt.Errorf("answer of the gateway with content of type %T", w.Content)
	}
	reply = message{Role: "assistant", Text: text, Reasoning: w.ReasoningContent, Signature: w.ReasoningSignature}
	for _, c := range w.ToolCalls {
		args := json.RawMessage(c.Function.Arguments)
		if strings.TrimSpace(c.Function.Arguments) == "" {
			args = json.RawMessage("{}")
		}
		reply.Calls = append(reply.Calls, toolCall{ID: c.ID, Name: c.Function.Name, Args: args})
	}
	// Gemini counts reasoning in total_tokens but not in completion_tokens;
	// the gateway's own count takes the larger, as here. An answer without
	// usage, or with no tokens in it, counts the most the call could use, so
	// a budget still stops it: a token is at least a byte, and the output at
	// most MaxTokens.
	used = usage{Model: res.Model, Input: int64(len(body)), Output: int64(req.MaxTokens)}
	if u := res.Usage; u != nil && u.Input+u.Output+u.Total > 0 {
		used.Input, used.Output = u.Input+(u.CacheWrite+3)/4, max(u.Output, u.Total-u.Input)
	}
	return reply, res.Choices[0].FinishReason, used, nil
}

// errIdle cuts a call whose answer stopped coming.
var errIdle = errors.New("the gateway sent nothing for too long")

// post sends one request, again while the gateway is busy or unreachable
// or its answer breaks off. It does not wait on the cell's token limit: the
// gateway's 429 asks to wait until the hour refills (E-81), which would
// hold the task that long. The HTTP client's timeout bounds each wait for
// the answer's next bytes, not the whole answer: a long turn streams for
// minutes.
func (m *Model) post(ctx context.Context, body func() ([]byte, error), on func(delta)) (*completion, error) {
	hc := *m.HTTP
	hc.Timeout = 0
	for attempt := 0; ; attempt++ {
		b, err := body()
		if err != nil {
			return nil, err
		}
		on(delta{Start: true})
		res, retry, err := m.ask(ctx, &hc, b, on)
		if err == nil {
			return res, nil
		}
		wait := time.Duration(500<<attempt) * time.Millisecond
		var se *statusError
		if errors.As(err, &se) {
			if s, perr := strconv.Atoi(se.Header.Get("Retry-After")); perr == nil {
				wait, retry = time.Duration(s)*time.Second, retry && s <= 60
			}
		}
		if !retry || attempt >= m.Retries {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if m.Wait != nil {
			name, err := m.Wait(ctx)
			if err != nil {
				return nil, err
			}
			m.Name = name
		}
	}
}

// ask sends one request and reads its answer, streamed or not; retry tells
// whether asking again may help.
func (m *Model) ask(ctx context.Context, hc *http.Client, b []byte, on func(delta)) (res *completion, retry bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := m.HTTP.Timeout
	var timer *time.Timer
	if idle > 0 {
		timer = time.AfterFunc(idle, func() { cancel(errIdle) })
		defer timer.Stop()
	}
	cut := func(err error) error {
		if errors.Is(context.Cause(ctx), errIdle) {
			return fmt.Errorf("%w (%s)", errIdle, idle)
		}
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(m.URL, "/")+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.Key)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, true, cut(err)
	}
	defer func() { _ = resp.Body.Close() }()
	r := &idleReader{r: resp.Body, timer: timer, idle: idle}
	if resp.StatusCode != http.StatusOK {
		out, err := io.ReadAll(r)
		if err != nil {
			return nil, true, cut(err)
		}
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
		return nil, retry, &statusError{Code: resp.StatusCode, Header: resp.Header, Body: out}
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "text/event-stream" {
		res, err = stream(r, on)
		if err != nil {
			return nil, true, cut(err)
		}
		return res, false, nil
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, true, cut(err)
	}
	res = &completion{}
	if err := json.Unmarshal(out, res); err != nil {
		return nil, false, fmt.Errorf("answer of the gateway: %w", err)
	}
	return res, false, nil
}

// idleReader pushes the idle limit back with each read that brings bytes.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 && r.timer != nil {
		r.timer.Reset(r.idle)
	}
	return n, err
}

// stream reads a streamed answer (server-sent chat.completion.chunk events)
// into the answer the gateway sends unstreamed: text and reasoning joined,
// each tool call's arguments joined by its index, the finish reason and the
// last usage. A stream that ends without usage broke off: the gateway asks
// for usage always, and drops a provider's error mid-stream, ending the
// stream so.
func stream(body io.Reader, on func(delta)) (*completion, error) {
	var c struct {
		Model   string `json:"model"`
		Choices []struct {
			Delta struct {
				Content            string `json:"content"`
				ReasoningContent   string `json:"reasoning_content"`
				ReasoningSignature string `json:"reasoning_signature"`
				ToolCalls          []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	var (
		res                        completion
		text, reasoning, signature strings.Builder
		calls                      []wireCall
		at                         = map[int]int{} // a call's index, its place in calls
		finish                     string
		chose, used                bool
	)
	lines := bufio.NewReader(body)
	for done := false; !done; {
		line, err := lines.ReadString('\n')
		switch {
		case err == io.EOF:
			done = true
		case err != nil:
			return nil, err
		}
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		data = strings.TrimSpace(data)
		if !ok || data == "" {
			continue // event names, comments, blank lines
		}
		if data == "[DONE]" {
			break
		}
		c.Model, c.Choices, c.Usage, c.Error = "", nil, nil, nil
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return nil, fmt.Errorf("stream of the gateway: %w", err)
		}
		if len(c.Error) > 0 && string(c.Error) != "null" {
			return nil, fmt.Errorf("stream of the gateway: %s", c.Error)
		}
		res.Model = cmp.Or(c.Model, res.Model)
		if len(c.Usage) > 0 && string(c.Usage) != "null" {
			res.Usage = nil // the last usage counts, whole
			if err := json.Unmarshal(c.Usage, &res.Usage); err != nil {
				return nil, fmt.Errorf("stream of the gateway: usage: %w", err)
			}
			used = true
		}
		for _, ch := range c.Choices {
			chose = true
			d := ch.Delta
			if d.Content != "" || d.ReasoningContent != "" {
				text.WriteString(d.Content)
				reasoning.WriteString(d.ReasoningContent)
				on(delta{Text: d.Content, Reasoning: d.ReasoningContent})
			}
			signature.WriteString(d.ReasoningSignature)
			for _, tc := range d.ToolCalls {
				i, ok := at[tc.Index]
				if !ok {
					i, at[tc.Index] = len(calls), len(calls)
					calls = append(calls, wireCall{Type: "function"})
				}
				calls[i].ID = cmp.Or(tc.ID, calls[i].ID)
				calls[i].Function.Name = cmp.Or(tc.Function.Name, calls[i].Function.Name)
				calls[i].Function.Arguments += tc.Function.Arguments
			}
			finish = cmp.Or(ch.FinishReason, finish)
		}
	}
	if !used {
		return nil, errors.New("stream of the gateway ended without usage: it broke off")
	}
	if !chose {
		return &res, nil // complete refuses an answer without a choice
	}
	res.Choices = []choice{{FinishReason: finish, Message: wireMessage{Role: "assistant", Content: text.String(), ToolCalls: calls,
		ReasoningContent: reasoning.String(), ReasoningSignature: signature.String()}}}
	return &res, nil
}

// lists tells whether the gateway lists name among its models. It asks
// again, as post does, while the gateway is busy or unreachable: one that
// restarts for another key cuts the request.
func (m *Model) lists(ctx context.Context, name string) (bool, error) {
	for attempt := 0; ; attempt++ {
		ids, retry, err := m.listed(ctx)
		if err == nil {
			return slices.Contains(ids, name), nil
		}
		if !retry || attempt >= m.Retries {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Duration(500<<attempt) * time.Millisecond):
		}
	}
}

// listed asks the gateway once for its models; retry tells whether asking
// again may help.
func (m *Model) listed(ctx context.Context) (ids []string, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(m.URL, "/")+"/v1/models", nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+m.Key)
	res, err := m.HTTP.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= http.StatusInternalServerError, fmt.Errorf("the gateway's model list: HTTP %d", res.StatusCode)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		return nil, true, fmt.Errorf("the gateway's model list: %w", err)
	}
	for _, d := range list.Data {
		ids = append(ids, d.ID)
	}
	return ids, false, nil
}

// statusError is an answer of the gateway other than 200.
type statusError struct {
	Code   int
	Header http.Header
	Body   []byte
}

func (e *statusError) Error() string {
	body := string(e.Body)
	if len(body) > 2000 {
		body = body[:2000]
	}
	return fmt.Sprintf("HTTP %d: %s", e.Code, strings.TrimSpace(body))
}

// modelError explains the cell's token limit: the gateway's 429 with none
// of its tokens left. A provider's 429 carries the gateway's headers too,
// with tokens left; it and any other error stay as they are.
func modelError(err error) string {
	var e *statusError
	if errors.As(err, &e) && e.Code == http.StatusTooManyRequests {
		h := e.Header
		if limit := h.Get("X-Ratelimit-Limit"); limit != "" && h.Get("X-Ratelimit-Remaining") == "0" {
			wait := "later"
			if s, perr := strconv.Atoi(h.Get("X-Ratelimit-Reset")); perr == nil {
				wait = fmt.Sprintf("in %d minutes", (s+59)/60)
			}
			return fmt.Sprintf("the cell's limit of %s tokens per hour is used up; ask again %s, or raise the limit under Organization, Models", limit, wait)
		}
	}
	return err.Error()
}
