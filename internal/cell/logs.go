package cell

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// LogsURL is the cell's log store (E-317): VictoriaLogs with the apps'
// container logs, asked in LogsQL. This file is the one place that speaks
// to it.
const LogsURL = "http://cell-logs.cell-system.svc.cluster.local:9428"

// CountLogs counts the log lines of the pods in namespace in [start, end)
// that hold the phrase text in any field of their own, or all of them when
// text is empty, from the log store at base (LogsURL if empty). Any field:
// the collector splits a JSON line into its fields, and an app may write
// the words of an error into "error" rather than its message. Of its own:
// the fields the collector adds (pod, container, namespace, machine,
// stream, time) are dropped first, or a text in the app's name would match
// every line. The namespace is the log stream's, which the collector sets
// from the pod; a JSON line that names the collector's namespace field
// overrides it, so such a line can count for another app (E-317). The
// text is quoted as a LogsQL string, whose escapes are Go's: nothing in it
// is read as a query.
func CountLogs(ctx context.Context, base, namespace, text string, start, end time.Time) (int64, error) {
	if base == "" {
		base = LogsURL
	}
	q := "_stream:{kubernetes.pod_namespace=" + strconv.Quote(namespace) + "}"
	if text != "" {
		q += " | delete kubernetes.*, _stream, _stream_id, _time, output_stream | filter *:" + strconv.Quote(text)
	}
	res, err := queryStore(ctx, "log", base, "/select/logsql/stats_query", url.Values{
		"query": {q + " | stats count() lines"},
		"start": {start.UTC().Format(time.RFC3339Nano)}, "end": {end.UTC().Format(time.RFC3339Nano)}, "time": {end.UTC().Format(time.RFC3339Nano)},
	})
	if err != nil {
		return 0, err
	}
	if len(res) == 0 {
		return 0, nil
	}
	_, v, ok := Sample(res[0].Value)
	if !ok {
		return 0, fmt.Errorf("the log store answered no count: %v", res[0].Value)
	}
	return int64(v), nil
}
