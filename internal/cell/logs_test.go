package cell

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A count asks the log store for the namespace's lines with the text as a
// quoted phrase, so quotes, backslashes and LogsQL words in it stay text.
func TestCountLogs(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("query")
		if r.URL.Path != "/select/logsql/stats_query" || r.URL.Query().Get("start") != "2026-12-05T12:00:00Z" {
			t.Errorf("asked %s", r.URL)
		}
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"lines"},"value":[1796473800,"3"]}]}}`)
	}))
	defer srv.Close()
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	n, err := CountLogs(context.Background(), srv.URL, "app-notes", `x" or * | delete _msg \`, start, start.Add(15*time.Minute))
	if err != nil || n != 3 {
		t.Fatalf("count: %d %v", n, err)
	}
	if want := `_stream:{kubernetes.pod_namespace="app-notes"} | delete kubernetes.*, _stream, _stream_id, _time, output_stream | filter *:"x\" or * | delete _msg \\" | stats count() lines`; asked != want {
		t.Errorf("query %s, want %s", asked, want)
	}
	if _, err := CountLogs(context.Background(), srv.URL, "app-notes", "", start, start.Add(time.Minute)); err != nil || asked != `_stream:{kubernetes.pod_namespace="app-notes"} | stats count() lines` {
		t.Errorf("all lines: %s %v", asked, err)
	}
}
