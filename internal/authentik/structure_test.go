package authentik

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func structureAPI(t *testing.T) (*fakeAPI, *Client, func(http.HandlerFunc)) {
	api := newFakeAPI()
	api.objects["core/groups/"] = []map[string]any{
		{"pk": "g-fin", "name": "finance", "parents": []any{}, "attributes": map[string]any{"note": "kept"}},
		{"pk": "g-ops", "name": "ops", "parents": []any{}},
		{"pk": "g-admins", "name": "cell-admins", "parents": []any{}},
		{"pk": "g-su", "name": "root-dept", "is_superuser": true, "parents": []any{}, "attributes": map[string]any{kindAttr: KindDepartment}},
	}
	var hook http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		q.Del("include_users")
		r.URL.RawQuery = q.Encode()
		api.ServeHTTP(w, r)
		if hook != nil {
			hook(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return api, &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}, func(h http.HandlerFunc) { hook = h }
}

func groupNamed(t *testing.T, c *Client, name string) Group {
	t.Helper()
	g, err := c.group(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// Two levels: a team belongs to a department, which belongs to nothing and
// keeps its teams. The role groups and superuser groups stay out of it.
func TestGroupStructure(t *testing.T) {
	api, c, _ := structureAPI(t)
	ctx := context.Background()

	if _, err := c.CreateGroup(ctx, Group{Name: "sales", Kind: KindDepartment}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateGroup(ctx, Group{Name: "north", Kind: KindTeam, Parent: "sales"}); err != nil {
		t.Fatal(err)
	}
	if g := groupNamed(t, c, "north"); g.Kind != KindTeam || g.Parent != "sales" {
		t.Fatalf("north: %+v", g)
	}
	for _, tc := range []struct {
		g    Group
		want error
	}{
		{Group{Name: "x", Kind: KindTeam}, ErrStructure},
		{Group{Name: "x", Kind: KindDepartment, Parent: "sales"}, ErrStructure},
		{Group{Name: "x", Parent: "sales"}, ErrStructure},
		{Group{Name: "x", Kind: "squad"}, ErrStructure},
		{Group{Name: "x", Kind: KindTeam, Parent: "finance"}, ErrStructure}, // no department
		{Group{Name: "x", Kind: KindTeam, Parent: "north"}, ErrStructure},   // a team: three levels
		{Group{Name: "x", Kind: KindTeam, Parent: "cell-admins"}, ErrReserved},
		{Group{Name: "cell-x", Kind: KindDepartment}, ErrReserved},
		{Group{Name: "x", Kind: KindTeam, Parent: "root-dept"}, ErrSuperuser},
		{Group{Name: "x", Kind: KindTeam, Parent: "gone"}, ErrNotFound},
		{Group{Name: "x", Kind: KindTeam, Parent: PlatformAccount}, ErrReserved},
		{Group{Name: "x", Kind: KindTeam, Parent: "authentik Admins"}, ErrNotFound},
	} {
		if _, err := c.CreateGroup(ctx, tc.g); !errors.Is(err, tc.want) {
			t.Errorf("new %+v: %v, want %v", tc.g, err, tc.want)
		}
	}

	// A plain group joins a department and leaves it; its other attributes stay.
	if g, err := c.SetGroupStructure(ctx, "finance", KindTeam, "sales"); err != nil || g.Parent != "sales" || g.Kind != KindTeam {
		t.Fatalf("finance into sales: %+v %v", g, err)
	}
	if g, err := c.SetGroupStructure(ctx, "finance", "", ""); err != nil || g.Parent != "" || g.Kind != "" {
		t.Fatalf("finance plain again: %+v %v", g, err)
	}
	fin := api.objects["core/groups/"][0]
	if attrs := fin["attributes"].(map[string]any); attrs["note"] != "kept" || attrs[kindAttr] != nil {
		t.Fatalf("finance attributes: %v", attrs)
	}
	for _, tc := range []struct {
		name, kind, parent string
		want               error
	}{
		{"sales", "", "", ErrStructure},          // has teams
		{"sales", KindTeam, "ops", ErrStructure}, // has teams, and ops is no department
		{"ops", KindTeam, "ops", ErrStructure},   // itself
		{"cell-admins", KindTeam, "sales", ErrReserved},
		{"root-dept", "", "", ErrSuperuser},
		{"gone", KindDepartment, "", ErrNotFound},
	} {
		if _, err := c.SetGroupStructure(ctx, tc.name, tc.kind, tc.parent); !errors.Is(err, tc.want) {
			t.Errorf("%s to %q under %q: %v, want %v", tc.name, tc.kind, tc.parent, err, tc.want)
		}
	}
	// A department without teams may become a team.
	if _, err := c.SetGroupStructure(ctx, "ops", KindDepartment, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetGroupStructure(ctx, "ops", KindTeam, "sales"); err != nil {
		t.Fatal(err)
	}
}

// Two changes at once cannot build three levels between them: one makes
// north a team of sales and is held before it writes; meanwhile the other
// makes sales a team of ops.
func TestGroupStructureConcurrent(t *testing.T) {
	_, c, setHook := structureAPI(t)
	ctx := context.Background()
	for _, g := range []Group{{Name: "sales", Kind: KindDepartment}, {Name: "north"}} {
		if _, err := c.CreateGroup(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.SetGroupStructure(ctx, "ops", KindDepartment, ""); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	var holding atomic.Bool // not a sync.Once: that would hold the second change too
	// The hook runs after the fake answered and before the reply goes out:
	// the first change's read of sales waits for release.
	setHook(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "name=sales") {
			if holding.CompareAndSwap(false, true) {
				close(held)
				<-release
			}
		}
	})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := c.SetGroupStructure(ctx, "north", KindTeam, "sales")
		first <- err
	}()
	<-held
	go func() {
		_, err := c.SetGroupStructure(ctx, "sales", KindTeam, "ops")
		second <- err
	}()
	select { // without the lock the second finishes here
	case err := <-second:
		second <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil && !errors.Is(err, ErrStructure) {
		t.Fatal(err)
	}
	north, sales := groupNamed(t, c, "north"), groupNamed(t, c, "sales")
	if north.Parent == "sales" && sales.Parent != "" {
		t.Fatalf("three levels: north in %q, sales in %q", north.Parent, sales.Parent)
	}
}
