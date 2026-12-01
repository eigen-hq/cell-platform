package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// record posts a recording as the console does and checks the exchange
// against the OpenAPI document.
func (h *harness) record(token, kind string, rec []byte) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+"/v0/transcriptions", bytes.NewReader(rec))
	req.Header.Set("Content-Type", kind)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	h.validate(req, rec, resp, data)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		h.t.Fatalf("invalid JSON %q", data)
	}
	return resp.StatusCode, out
}

func TestTranscribe(t *testing.T) {
	h := newHarness(t)
	type got struct{ file, name, model, format string }
	var seen []got
	status := http.StatusOK
	speech := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.ParseMultipartForm(1<<20) != nil {
			t.Errorf("speech server got %s %s", r.Method, r.URL)
			return
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(f)
		seen = append(seen, got{string(data), hdr.Filename, r.FormValue("model"), r.FormValue("response_format")})
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"task":"transcribe","language":"en","duration":2.5,"text":"  Restart the notes app. Now. ",`+
			`"segments":[{"id":0,"seek":0,"start":0.4,"end":1.9,"text":" Restart the notes app.","tokens":[1]},{"id":1,"start":1.9,"end":2.5,"text":" Now."}]}`)
	}))
	t.Cleanup(speech.Close)
	h.server.Speech = speech.URL

	code, out := h.record("admin", "audio/webm;codecs=opus", []byte("opus frames"))
	want := map[string]any{"text": "Restart the notes app. Now.", "segments": []any{
		map[string]any{"start": 0.4, "end": 1.9, "text": "Restart the notes app."},
		map[string]any{"start": 1.9, "end": 2.5, "text": "Now."},
	}}
	if code != 200 || !reflect.DeepEqual(out, want) {
		t.Fatalf("transcribe: %d %v", code, out)
	}
	if len(seen) != 1 || seen[0] != (got{"opus frames", "speech.webm", speechModel, "verbose_json"}) {
		t.Fatalf("the speech server got %+v", seen)
	}
	status = http.StatusInternalServerError
	if code, out := h.record("admin", "audio/mp4", []byte("aac frames")); code != 502 {
		t.Errorf("speech model fails: %d %v", code, out)
	}
	for _, c := range []struct {
		name, token, kind string
		rec               []byte
		code              int
	}{
		{"a viewer", "viewer", "audio/webm", []byte("x"), 403},
		{"not audio", "admin", "application/json", []byte(`{}`), 415},
		{"empty", "admin", "audio/webm", nil, 400},
		{"too large", "admin", "audio/webm", make([]byte, maxRecording+1), 413},
	} {
		if code, out := h.record(c.token, c.kind, c.rec); code != c.code {
			t.Errorf("%s: %d %v", c.name, code, out)
		}
	}
	if len(seen) != 2 {
		t.Errorf("refused recordings reached the speech server: %d calls", len(seen))
	}
}
