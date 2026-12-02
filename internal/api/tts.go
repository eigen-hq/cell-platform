package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	// maxSpeech caps the text read aloud in one request: an answer of a few
	// minutes.
	maxSpeech = 5000
	// maxAudio caps the sound of one request, well above what maxSpeech
	// characters take at 22 kHz.
	maxAudio = 48 << 20
	// speakFor bounds one request: a voice's first use downloads it.
	speakFor = 5 * time.Minute
)

// The voices the cell reads aloud with (E-210): the recordings they learned
// from and the voices they were tuned from are in the public domain or CC0.
const (
	voiceGerman  = "de_DE-thorsten-medium"
	voiceEnglish = "en_US-ljspeech-high"
)

// speak reads a text aloud with the voice in the cell (E-210) and returns
// it as WAV. The text goes to no model provider and is not kept.
func (s *Server) speak(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var in struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return errorf(http.StatusBadRequest, "the text is empty")
	}
	if n := utf8.RuneCountInString(text); n > maxSpeech {
		return errorf(http.StatusRequestEntityTooLarge, "the text has %d characters; at most %d are read aloud", n, maxSpeech)
	}
	addr := s.TTS
	if addr == "" {
		addr = cell.TTSAddr
	}
	ctx, cancel := context.WithTimeout(r.Context(), speakFor)
	defer cancel()
	wav, err := synthesize(ctx, addr, text, voiceFor(text))
	if err != nil {
		return errorf(http.StatusBadGateway, "the voice: %v", err)
	}
	w.Header().Set("Content-Type", "audio/wav")
	_, err = w.Write(wav)
	return err
}

// voiceFor picks the German voice for German text, else the English one.
// ponytail: counts common words of the two languages; a language detector
// once the cell speaks more.
func voiceFor(text string) string {
	de, en := 0, 0
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
		switch w {
		case "der", "die", "das", "und", "ist", "nicht", "ich", "sie", "ein", "eine", "mit", "für", "auf", "zu", "den", "dem", "wird", "sind", "auch":
			de++
		case "the", "and", "is", "not", "you", "it", "a", "an", "with", "for", "on", "to", "of", "are", "will", "this", "that":
			en++
		}
	}
	if de > en {
		return voiceGerman
	}
	return voiceEnglish
}

// synthesize asks a Wyoming server (Piper's protocol) to read text aloud
// with a voice: one synthesize event out; audio-start, audio-chunk events
// with raw samples and audio-stop back, or an error event.
func synthesize(ctx context.Context, addr, text, voice string) ([]byte, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	req, err := json.Marshal(map[string]any{"type": "synthesize", "data": map[string]any{"text": text, "voice": map[string]string{"name": voice}}})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return nil, err
	}
	in := bufio.NewReader(conn)
	var pcm bytes.Buffer
	var format struct{ Rate, Width, Channels int }
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("reading its answer: %w", err)
		}
		var ev struct {
			Type          string          `json:"type"`
			Data          json.RawMessage `json:"data"`
			DataLength    int             `json:"data_length"`
			PayloadLength int             `json:"payload_length"`
		}
		if err := json.Unmarshal(line, &ev); err != nil || ev.DataLength < 0 || ev.DataLength > 1<<20 || ev.PayloadLength < 0 {
			return nil, fmt.Errorf("its event %.200q: %v", line, err)
		}
		// The data comes in the line, after it, or both; the part after it
		// wins.
		var data struct {
			Rate, Width, Channels int
			Text, Code            string
		}
		if len(ev.Data) > 0 && string(ev.Data) != "null" {
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				return nil, fmt.Errorf("its %s event: %w", ev.Type, err)
			}
		}
		if ev.DataLength > 0 {
			extra := make([]byte, ev.DataLength)
			if _, err := io.ReadFull(in, extra); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(extra, &data); err != nil {
				return nil, fmt.Errorf("its %s event: %w", ev.Type, err)
			}
		}
		if pcm.Len()+ev.PayloadLength > maxAudio {
			return nil, fmt.Errorf("the sound is larger than %d MiB", maxAudio>>20)
		}
		sink := io.Discard
		if ev.Type == "audio-chunk" {
			sink = &pcm
		}
		if _, err := io.CopyN(sink, in, int64(ev.PayloadLength)); err != nil {
			return nil, err
		}
		switch ev.Type {
		case "audio-start":
			format.Rate, format.Width, format.Channels = data.Rate, data.Width, data.Channels
		case "audio-stop":
			if format.Rate <= 0 || format.Width <= 0 || format.Channels <= 0 {
				return nil, errors.New("its sound came without a format")
			}
			return wave(format.Rate, format.Width, format.Channels, pcm.Bytes()), nil
		case "error":
			return nil, fmt.Errorf("%s (%s)", data.Text, data.Code)
		}
	}
}

// wave puts raw samples in a WAV file, which every browser plays.
func wave(rate, width, channels int, pcm []byte) []byte {
	h := make([]byte, 44, 44+len(pcm))
	le := binary.LittleEndian
	copy(h, "RIFF")
	le.PutUint32(h[4:], uint32(36+len(pcm)))
	copy(h[8:], "WAVEfmt ")
	le.PutUint32(h[16:], 16)
	le.PutUint16(h[20:], 1) // PCM
	le.PutUint16(h[22:], uint16(channels))
	le.PutUint32(h[24:], uint32(rate))
	le.PutUint32(h[28:], uint32(rate*width*channels))
	le.PutUint16(h[32:], uint16(width*channels))
	le.PutUint16(h[34:], uint16(8*width))
	copy(h[36:], "data")
	le.PutUint32(h[40:], uint32(len(pcm)))
	return append(h, pcm...)
}
