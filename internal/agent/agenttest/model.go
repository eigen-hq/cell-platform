// Package agenttest stands in for the language model in tests: an HTTP
// server that answers Chat Completions with the turns a script returns.
// The script sees the real tool results, so a test can check that the
// agent hands the model what the platform reports.
package agenttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
)

// Call is a tool call of the model.
type Call struct {
	Tool  string
	Input any
}

// Turn is the model's answer: tool calls, or (without calls) the final text.
type Turn struct {
	Calls []Call
	Text  string
	// Finish is the finish reason; empty means "tool_calls" with calls and
	// "stop" without.
	Finish string
}

// Conversation is what the model got so far.
type Conversation struct {
	// System is the system prompt.
	System string
	// Task is the first user message.
	Task string
	// Results are the tool results since the model's last turn; errors
	// start with "ERROR ". The step number the agent puts first (E-100) is
	// in Steps.
	Results []string
	// Steps are the step numbers of Results, 0 for a result without one.
	Steps []int
	// Notes are the agent's messages after the task since the model's last
	// turn.
	Notes []string
	// Turn counts the model's earlier answers.
	Turn int
	// Reasoned counts the earlier answers sent back with their reasoning;
	// the others came back without it.
	Reasoned int
	// Tools are the names of the tools the agent offers.
	Tools []string
	// Effort is the reasoning effort the agent asked for.
	Effort string
	// Model is the model the agent asked for.
	Model string
	// Files are the images and documents of the user messages, in order:
	// an image's URL, a document's "name: data URL" (E-209).
	Files []string
}

// stepped is the step number before a tool result, after "ERROR " for an
// error.
var stepped = regexp.MustCompile(`^(ERROR )?\[step ([0-9]+)\]\n`)

// Script returns the model's next turn.
type Script func(Conversation) (Turn, error)

type request struct {
	Messages []struct {
		Role               string          `json:"role"`
		Content            json.RawMessage `json:"content"`
		ReasoningContent   string          `json:"reasoning_content"`
		ReasoningSignature string          `json:"reasoning_signature"`
		ToolCalls          []struct {
			ID string `json:"id"`
		} `json:"tool_calls"`
		ToolCallID string `json:"tool_call_id"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
	Effort        string `json:"reasoning_effort"`
	Model         string `json:"model"`
	Stream        bool   `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// ErrRefused, wrapped in a script's error, answers HTTP 400 as a provider
// refusing the request, and is not kept for Errors.
var ErrRefused = errors.New("refused")

// Serve starts the model. Failures of the script, a turn whose reasoning
// the agent did not hand back unchanged, and a tool call without its result
// answer with HTTP 500 and are kept for Errors.
func Serve(script Script) *Model {
	m := &Model{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			m.mu.Lock()
			data := []map[string]string{}
			for _, id := range m.listed {
				data = append(data, map[string]string{"id": id})
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		turn, req, err := m.answer(r, script)
		if err == nil && req.Stream {
			stream(w, turn, req.StreamOptions.IncludeUsage)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, ErrRefused) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": err.Error()}})
			return
		}
		if err != nil {
			m.mu.Lock()
			m.errs = append(m.errs, err)
			m.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "server_error", "message": err.Error()}})
			return
		}
		_ = json.NewEncoder(w).Encode(turn)
	}))
	return m
}

// Model is a scripted model server.
type Model struct {
	*httptest.Server
	mu     sync.Mutex
	n      int
	errs   []error
	listed []string
}

// List sets the names GET /v1/models lists, as the gateway lists its routes.
func (m *Model) List(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listed = names
}

// Errors are the script's failures so far.
func (m *Model) Errors() []error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]error(nil), m.errs...)
}

// reasoning is what the model thought on its turn n; the agent must send
// it back with that turn.
func reasoning(n int) (text, signature string) {
	return fmt.Sprintf("thinking on turn %d", n), fmt.Sprintf("sig-%d", n)
}

// stream sends turn as the gateway streams it (agentgateway's translation
// of Anthropic's stream): role and reasoning first, then the signature, the
// text, each tool call's name and then its arguments in pieces, the finish
// reason, and usage only if asked for. Odd turns send usage with the finish
// reason, even turns in a chunk of its own without choices.
func stream(w http.ResponseWriter, turn map[string]any, usage bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	f, _ := w.(http.Flusher)
	send := func(choices []any, extra map[string]any) {
		c := map[string]any{"id": turn["id"], "object": "chat.completion.chunk", "model": turn["model"], "choices": choices}
		maps.Copy(c, extra)
		b, _ := json.Marshal(c)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if f != nil {
			f.Flush()
		}
	}
	delta := func(d map[string]any) { send([]any{map[string]any{"index": 0, "delta": d}}, nil) }
	halves := func(s string) []string { return []string{s[:len(s)/2], s[len(s)/2:]} }
	choice := turn["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	r := halves(msg["reasoning_content"].(string))
	delta(map[string]any{"role": "assistant", "reasoning_content": r[0]})
	delta(map[string]any{"reasoning_content": r[1]})
	delta(map[string]any{"reasoning_signature": msg["reasoning_signature"]})
	if text, ok := msg["content"].(string); ok {
		for _, part := range halves(text) {
			delta(map[string]any{"content": part})
		}
	}
	calls, _ := msg["tool_calls"].([]map[string]any)
	for i, c := range calls {
		fn := c["function"].(map[string]any)
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": c["id"], "type": "function", "function": map[string]any{"name": fn["name"]}}}})
		for _, part := range halves(fn["arguments"].(string)) {
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": part}}}})
		}
	}
	finish := []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": choice["finish_reason"]}}
	var n int
	_, _ = fmt.Sscanf(turn["id"].(string), "chatcmpl-%d", &n)
	switch {
	case !usage:
		send(finish, nil)
	case n%2 == 1:
		send(finish, map[string]any{"usage": turn["usage"]})
	default:
		send(finish, nil)
		send([]any{}, map[string]any{"usage": turn["usage"]})
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func (m *Model) answer(r *http.Request, script Script) (map[string]any, request, error) {
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, req, err
	}
	c := Conversation{Effort: req.Effort, Model: req.Model}
	for _, t := range req.Tools {
		c.Tools = append(c.Tools, t.Function.Name)
	}
	// Providers refuse a turn whose tool calls are not all answered right
	// after it.
	open := map[string]bool{}
	for i, msg := range req.Messages {
		text, files, err := content(msg.Content)
		if err != nil {
			return nil, req, fmt.Errorf("message %d: %w", i, err)
		}
		if msg.Role != "tool" && len(open) > 0 {
			return nil, req, fmt.Errorf("message %d: tool calls %v without a result", i, open)
		}
		switch msg.Role {
		case "system":
			c.System = text
		case "assistant":
			if msg.ReasoningContent != "" || msg.ReasoningSignature != "" {
				if want, sig := reasoning(c.Turn); msg.ReasoningContent != want || msg.ReasoningSignature != sig {
					return nil, req, fmt.Errorf("turn %d came back with reasoning %q, signature %q", c.Turn, msg.ReasoningContent, msg.ReasoningSignature)
				}
				c.Reasoned++
			}
			c.Turn++
			c.Results, c.Steps, c.Notes = nil, nil, nil
			for _, call := range msg.ToolCalls {
				open[call.ID] = true
			}
		case "user":
			c.Files = append(c.Files, files...)
			if c.Task == "" {
				c.Task = text
			} else {
				c.Notes = append(c.Notes, text)
			}
		case "tool":
			if !open[msg.ToolCallID] {
				return nil, req, fmt.Errorf("message %d: result for call %q, which is not open", i, msg.ToolCallID)
			}
			delete(open, msg.ToolCallID)
			step := 0
			if m := stepped.FindStringSubmatch(text); m != nil {
				step, _ = strconv.Atoi(m[2])
				text = m[1] + text[len(m[0]):]
			}
			c.Results, c.Steps = append(c.Results, text), append(c.Steps, step)
		}
	}
	if len(open) > 0 {
		return nil, req, fmt.Errorf("tool calls %v without a result", open)
	}
	if c.Task == "" {
		return nil, req, fmt.Errorf("no user message")
	}
	turn, err := script(c)
	if err != nil {
		return nil, req, err
	}
	m.mu.Lock()
	m.n++
	id := m.n
	m.mu.Unlock()
	text, sig := reasoning(c.Turn)
	msg := map[string]any{"role": "assistant", "content": nil, "reasoning_content": text, "reasoning_signature": sig}
	if turn.Text != "" {
		msg["content"] = turn.Text
	}
	finish := "stop"
	var calls []map[string]any
	for i, call := range turn.Calls {
		args, err := json.Marshal(call.Input)
		if err != nil {
			return nil, req, err
		}
		calls = append(calls, map[string]any{"id": fmt.Sprintf("call_%d_%d", id, i), "type": "function",
			"function": map[string]any{"name": call.Tool, "arguments": string(args)}})
		finish = "tool_calls"
	}
	if calls != nil {
		msg["tool_calls"] = calls
	}
	if turn.Finish != "" {
		finish = turn.Finish
	}
	return map[string]any{
		"id": fmt.Sprintf("chatcmpl-%d", id), "object": "chat.completion", "model": "scripted",
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}, req, nil
}

// content is a message's text: a string, or the text of its parts; and
// its images and documents, as Conversation.Files has them.
func content(raw json.RawMessage) (string, []string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
		File struct {
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
		} `json:"file"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, err
	}
	var files []string
	for _, p := range parts {
		switch p.Type {
		case "text":
			s += p.Text
		case "image_url":
			files = append(files, p.ImageURL.URL)
		case "file":
			files = append(files, p.File.Filename+": "+p.File.FileData)
		default:
			return "", nil, fmt.Errorf("a part of type %q", p.Type)
		}
	}
	return s, files, nil
}
