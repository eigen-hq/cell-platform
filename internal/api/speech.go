package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// speechClient calls the speech model in the cell. A long recording takes a
// while on a CPU.
var speechClient = &http.Client{Timeout: 5 * time.Minute}

// maxRecording caps one recording: far more than the console's five minutes.
const maxRecording = 25 << 20

// speechModel is the model the speech server loads (E-162).
const speechModel = "parakeet-tdt-0.6b-v3"

// transcription is what the speech model heard: all of it, and sentence by
// sentence with its times in seconds from the recording's start.
type transcription struct {
	Text     string    `json:"text"`
	Segments []segment `json:"segments"`
}

type segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// transcribe turns a person's recording into text with the speech model in
// the cell (E-162). The recording goes to no provider and is not kept.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	format, audio := strings.CutPrefix(kind, "audio/")
	if err != nil || !audio || format == "" {
		return errorf(http.StatusUnsupportedMediaType, "the body is a recording: Content-Type audio/...")
	}
	rec, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecording))
	if errors.As(err, new(*http.MaxBytesError)) {
		return errorf(http.StatusRequestEntityTooLarge, "the recording is larger than %d MiB", maxRecording>>20)
	}
	if err != nil {
		return errorf(http.StatusBadRequest, "recording: %v", err)
	}
	if len(rec) == 0 {
		return errorf(http.StatusBadRequest, "the recording is empty")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// The server reads the format from the file name's extension.
	part, err := form.CreateFormFile("file", "speech."+format)
	if err != nil {
		return err
	}
	if _, err := part.Write(rec); err != nil {
		return err
	}
	if err := form.WriteField("model", speechModel); err != nil {
		return err
	}
	// With the sentences and their times, so the console can tell which
	// words are done while a person still speaks (E-168).
	if err := form.WriteField("response_format", "verbose_json"); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	base := s.Speech
	if base == "" {
		base = cell.SpeechURL
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+"/v1/audio/transcriptions", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := speechClient.Do(req)
	if err != nil {
		return errorf(http.StatusBadGateway, "the speech model does not answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return errorf(http.StatusBadGateway, "the speech model's answer: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return errorf(http.StatusBadGateway, "the speech model answered HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	out := transcription{Segments: []segment{}}
	if err := json.Unmarshal(raw, &out); err != nil {
		return errorf(http.StatusBadGateway, "the speech model's answer: %v", err)
	}
	out.Text = strings.TrimSpace(out.Text)
	for i := range out.Segments {
		out.Segments[i].Text = strings.TrimSpace(out.Segments[i].Text)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
