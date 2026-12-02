package authentik

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// check_access counts for another person only when a superuser asks, so a
// platform account that is none gets an error, not the answer. A locked
// person passes nothing, whatever the app's policy says.
func TestCheckAccess(t *testing.T) {
	superuser := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/core/users/me/":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"is_superuser": superuser}})
		case r.URL.Path == "/api/v3/core/users/":
			users := []any{}
			switch r.URL.Query().Get("username") {
			case "ann":
				users = append(users, map[string]any{"pk": 7, "username": "ann", "is_active": true})
			case "locked":
				users = append(users, map[string]any{"pk": 7, "username": "locked", "is_active": false})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": users, "pagination": map[string]any{"next": 0}})
		case r.URL.Path == "/api/v3/core/applications/notes/check_access/" && r.URL.Query().Get("for_user") == "7":
			// What authentik answers a non-superuser too: it ignores for_user.
			_ = json.NewEncoder(w).Encode(map[string]any{"passing": true, "messages": []any{}, "log_messages": []any{}})
		default:
			http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	if ok, err := c.CheckAccess(ctx, "notes", "ann"); ok || err == nil {
		t.Errorf("without a superuser: %v %v, want an error", ok, err)
	}
	superuser = true
	if ok, err := c.CheckAccess(ctx, "notes", "ann"); !ok || err != nil {
		t.Errorf("ann: %v %v", ok, err)
	}
	for _, who := range []string{"gone", "locked"} {
		if ok, err := c.CheckAccess(ctx, "notes", who); ok || err != nil {
			t.Errorf("%s: %v %v", who, ok, err)
		}
	}
}
