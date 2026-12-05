package garage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
		if err := c.EnsureBucket(ctx, "tok", "app-x-abc", "GKkey", "secret"); err != nil {
			t.Fatal(err)
		}
	}
	if len(buckets) != 1 || keys["GKkey"] != "secret" || strings.Join(allowed, ",") != "id-app-x-abc/GKkey,id-app-x-abc/GKkey" {
		t.Errorf("buckets %v, keys %v, allowed %v", buckets, keys, allowed)
	}
	// Another app's key never gets this bucket.
	if err := c.EnsureBucket(ctx, "tok", "app-y-def", "GKkey", "secret"); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("a key of another bucket was allowed: %v", err)
	}
	if len(allowed) != 2 {
		t.Errorf("allowed %v", allowed)
	}
	if err := c.EnsureBucket(ctx, "wrong", "app-y", "GKy", "s"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refused token went unnoticed: %v", err)
	}
}
