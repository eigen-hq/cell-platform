package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
)

// say asks for a text read aloud as the console does and checks the
// exchange against the OpenAPI document.
func (h *harness) say(token, text string) (int, string, []byte) {
	h.t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	req, _ := http.NewRequest("POST", h.srv.URL+"/v0/speech", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	h.validate(req, body, resp, data)
	return resp.StatusCode, resp.Header.Get("Content-Type"), data
}

// wyoming writes a Wyoming event as wyoming's async_write_event does: the
// header line without its data, then the data, then the payload.
func wyoming(w io.Writer, kind string, data map[string]any, payload []byte) {
	head := map[string]any{"type": kind, "version": "1.8.0"}
	var extra []byte
	if len(data) > 0 {
		extra, _ = json.Marshal(data)
		head["data_length"] = len(extra)
	}
	if len(payload) > 0 {
		head["payload_length"] = len(payload)
	}
	line, _ := json.Marshal(head)
	_, _ = fmt.Fprintf(w, "%s\n%s%s", line, extra, payload)
}

// The voice reads a text aloud through the Wyoming protocol (E-210).
func TestSpeak(t *testing.T) {
	h := newHarness(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	h.server.TTS = ln.Addr().String()
	type asked struct{ text, voice string }
	got := make(chan asked, 10)
	var fail atomic.Bool
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var ev struct {
				Type string
				Data struct {
					Text  string
					Voice struct{ Name string }
				}
			}
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			if json.Unmarshal(line, &ev) != nil || ev.Type != "synthesize" {
				t.Errorf("the voice got %q", line)
			}
			got <- asked{ev.Data.Text, ev.Data.Voice.Name}
			format := map[string]any{"rate": 22050, "width": 2, "channels": 1}
			if fail.Load() {
				wyoming(conn, "error", map[string]any{"text": "voice not found", "code": "VoiceNotFoundError"}, nil)
			} else {
				// One start and stop for all sentences, chunks in between.
				wyoming(conn, "audio-start", map[string]any{"rate": 22050, "width": 2, "channels": 1, "timestamp": nil}, nil)
				wyoming(conn, "audio-chunk", format, []byte("abcd"))
				wyoming(conn, "audio-chunk", format, []byte("ef"))
				wyoming(conn, "audio-stop", nil, nil)
			}
			_ = conn.Close()
		}
	}()

	code, kind, wav := h.say("admin", "  The notes app runs again.  ")
	if code != 200 || kind != "audio/wav" || len(wav) != 50 || string(wav[:4]) != "RIFF" || string(wav[44:]) != "abcdef" {
		t.Fatalf("speak: %d %s %q", code, kind, wav)
	}
	if a := <-got; a != (asked{"The notes app runs again.", voiceEnglish}) {
		t.Errorf("the voice was asked %+v", a)
	}
	if code, _, _ := h.say("admin", "Die Notizen-App läuft wieder, und das Backup ist fertig."); code != 200 {
		t.Errorf("german: %d", code)
	}
	if a := <-got; a.voice != voiceGerman {
		t.Errorf("german text got the voice %s", a.voice)
	}
	fail.Store(true)
	if code, _, body := h.say("admin", "Hello."); code != 502 || !bytes.Contains(body, []byte("voice not found")) {
		t.Errorf("the voice fails: %d %s", code, body)
	}
	<-got
	for _, c := range []struct {
		name, token, text string
		code              int
	}{
		{"a viewer", "viewer", "Hello.", 403},
		{"empty", "admin", "  ", 400},
		{"too long", "admin", string(bytes.Repeat([]byte("ä"), maxSpeech+1)), 413},
	} {
		if code, _, body := h.say(c.token, c.text); code != c.code {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}
	if len(got) != 0 {
		t.Errorf("refused texts reached the voice")
	}
}
