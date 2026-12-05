package garage

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// A fake admin API: one bucket and key table, the answers Garage v2 gives.
func TestEnsureBucket(t *testing.T) {
	buckets := map[string]string{} // alias -> id
	keys := map[string]string{}    // id -> secret
	names := map[string]string{}   // id -> name
	var allowed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		switch r.URL.Path {
		case "/v2/GetBucketInfo":
			id, ok := buckets[r.URL.Query().Get("globalAlias")]
			if !ok {
				http.Error(w, `{"code":"NoSuchBucket"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
		case "/v2/CreateBucket":
			alias := body["globalAlias"].(string)
			buckets[alias] = "id-" + alias
			_ = json.NewEncoder(w).Encode(map[string]string{"id": buckets[alias]})
		case "/v2/GetKeyInfo":
			id := r.URL.Query().Get("id")
			if _, ok := keys[id]; !ok {
				http.Error(w, `{"code":"NoSuchAccessKey"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"accessKeyId": id, "name": names[id]})
		case "/v2/ImportKey":
			id := body["accessKeyId"].(string)
			if _, ok := keys[id]; ok {
				http.Error(w, `{"code":"KeyAlreadyExists"}`, http.StatusConflict)
				return
			}
			keys[id], names[id] = body["secretAccessKey"].(string), body["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]string{"accessKeyId": id, "name": names[id]})
		case "/v2/AllowBucketKey":
			p := body["permissions"].(map[string]any)
			if p["read"] != true || p["write"] != true || p["owner"] != false {
				t.Errorf("permissions %v, want read and write only", p)
			}
			allowed = append(allowed, body["bucketId"].(string)+"/"+body["accessKeyId"].(string))
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL}
	ctx := context.Background()
	for range 2 { // the second pass finds everything and changes nothing
		if err := c.EnsureBucket(ctx, "tok", "app-x-abc", "GKkey", "secret", nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(buckets) != 1 || keys["GKkey"] != "secret" || strings.Join(allowed, ",") != "id-app-x-abc/GKkey,id-app-x-abc/GKkey" {
		t.Errorf("buckets %v, keys %v, allowed %v", buckets, keys, allowed)
	}
	// Another app's key never gets this bucket.
	if err := c.EnsureBucket(ctx, "tok", "app-y-def", "GKkey", "secret", nil); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("a key of another bucket was allowed: %v", err)
	}
	if len(allowed) != 2 {
		t.Errorf("allowed %v", allowed)
	}
	if err := c.EnsureBucket(ctx, "wrong", "app-y", "GKy", "s", nil); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refused token went unnoticed: %v", err)
	}
}

// The signature of AWS's own examples (GET object with a range, and a
// listing with a query).
func TestSign(t *testing.T) {
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct{ url, header, want string }{
		{"https://examplebucket.s3.amazonaws.com/test.txt", "bytes=0-9", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		req := httptest.NewRequest(http.MethodGet, c.url, nil)
		req.Header = http.Header{}
		if c.header != "" {
			req.Header.Set("Range", c.header)
		}
		sign(req, nil, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", at)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+c.want) {
			t.Errorf("%s: %s", c.url, got)
		}
	}
}

// Dropping empties the bucket a page per call, then deletes its key and
// the bucket; a bucket that is gone is done.
func TestDropBucket(t *testing.T) {
	objects := map[string]bool{"a": true, "b&c": true}
	gone := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/GetBucketInfo":
			if gone["bucket"] {
				http.Error(w, "{}", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"id":"b1","keys":[{"accessKeyId":"GKcors","name":"app-x-abc123","permissions":{"owner":true}},{"accessKeyId":"GKapp","name":"app-x-abc123","permissions":{"read":true,"write":true}},{"accessKeyId":"GKother","name":"else","permissions":{"read":true,"write":true}}]}`))
		case r.URL.Path == "/v2/GetKeyInfo":
			if r.URL.Query().Get("showSecretKey") != "true" {
				t.Error("no secret asked for")
			}
			_, _ = w.Write([]byte(`{"accessKeyId":"GKapp","secretAccessKey":"s"}`))
		case r.URL.Path == "/v2/CleanupIncompleteUploads":
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/v2/DeleteKey" || r.URL.Path == "/v2/DeleteBucket":
			gone[r.URL.Query().Get("id")] = true
			if r.URL.Path == "/v2/DeleteBucket" {
				gone["bucket"] = true
			}
		case r.URL.Path == "/app-x-abc123" && r.Method == http.MethodGet:
			if !strings.Contains(r.Header.Get("Authorization"), "Credential=GKapp/") {
				t.Errorf("listed with %s", r.Header.Get("Authorization"))
			}
			// One object a page.
			for k := range objects {
				_, _ = fmt.Fprintf(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Contents><Key>%s</Key></Contents></ListBucketResult>`, strings.ReplaceAll(k, "&", "&amp;"))
				return
			}
			_, _ = w.Write([]byte(`<ListBucketResult/>`))
		case r.URL.Path == "/app-x-abc123" && r.URL.RawQuery == "delete=":
			var del struct {
				Keys []string `xml:"Object>Key"`
			}
			raw, _ := io.ReadAll(r.Body)
			if err := xml.Unmarshal(raw, &del); err != nil || r.Header.Get("Content-MD5") == "" {
				t.Errorf("delete body %s: %v", raw, err)
			}
			for _, k := range del.Keys {
				delete(objects, k)
			}
			_, _ = w.Write([]byte(`<DeleteResult/>`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, S3URL: srv.URL, Region: "us-east-1"}
	ctx := context.Background()
	for i := range 3 { // two pages of one object, then nothing left
		if done, err := c.DropBucket(ctx, "tok", "app-x-abc123"); err != nil || done != (i == 2) {
			t.Fatalf("pass %d: done %v, err %v", i, done, err)
		}
	}
	if len(objects) != 0 || !gone["GKapp"] || !gone["GKcors"] || gone["GKother"] || !gone["b1"] {
		t.Errorf("objects %v, gone %v", objects, gone)
	}
	if done, err := c.DropBucket(ctx, "tok", "app-x-abc123"); !done || err != nil {
		t.Errorf("a dropped bucket: done %v, err %v", done, err)
	}
}

// A bucket's CORS rule follows the origins, set with a key that owns the
// bucket only for that call; an unchanged rule is left alone.
func TestBucketCORS(t *testing.T) {
	cors := []string{}
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/v2/GetBucketInfo":
			rules, _ := json.Marshal([]map[string]any{{"AllowedOrigin": cors, "AllowedMethod": []string{"GET"}}})
			if len(cors) == 0 {
				rules = []byte("[]")
			}
			_, _ = fmt.Fprintf(w, `{"id":"b1","corsRules":%s}`, rules)
		case "/v2/GetKeyInfo":
			_, _ = w.Write([]byte(`{"accessKeyId":"GKapp","name":"app-x-abc123"}`))
		case "/v2/CreateKey":
			_, _ = w.Write([]byte(`{"accessKeyId":"GKowner","secretAccessKey":"s"}`))
		case "/v2/AllowBucketKey", "/v2/DeleteKey":
			_, _ = w.Write([]byte(`{}`))
		case "/app-x-abc123":
			if !strings.Contains(r.Header.Get("Authorization"), "Credential=GKowner/") {
				t.Errorf("CORS set with %s", r.Header.Get("Authorization"))
			}
			if r.Method == http.MethodDelete {
				cors = []string{}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var c struct {
				Origins []string `xml:"CORSRule>AllowedOrigin"`
			}
			raw, _ := io.ReadAll(r.Body)
			if err := xml.Unmarshal(raw, &c); err != nil {
				t.Error(err)
			}
			cors = c.Origins
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, S3URL: srv.URL, Region: "us-east-1"}
	ctx := context.Background()
	ensure := func(origins ...string) {
		t.Helper()
		calls = nil
		if err := c.EnsureBucket(ctx, "tok", "app-x-abc123", "GKapp", "secret", origins); err != nil {
			t.Fatal(err)
		}
	}
	ensure("https://b.cell.test", "https://a.cell.test")
	if strings.Join(cors, ",") != "https://b.cell.test,https://a.cell.test" && strings.Join(cors, ",") != "https://a.cell.test,https://b.cell.test" {
		t.Errorf("cors %v", cors)
	}
	if !slices.Contains(calls, "POST /v2/DeleteKey?id=GKowner") {
		t.Errorf("the owner key stayed: %v", calls)
	}
	ensure("https://a.cell.test", "https://b.cell.test")
	if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "CreateKey") }) {
		t.Errorf("an unchanged rule was written again: %v", calls)
	}
	ensure()
	if len(cors) != 0 {
		t.Errorf("cors left %v", cors)
	}
}
