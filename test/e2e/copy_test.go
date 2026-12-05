//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// Through the API: a backup restored as a copy next to its original
// (E-318). The copy holds the backup's data, database and volume, while
// the original keeps what it has since; the copy reads the original's
// backups without writing to them and keeps none of its own.
func TestRestoreAsCopy(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	admin.installed(t, "forgejo", 15*time.Minute)
	m := marker{t: t, app: "forgejo"}
	m.write("in-the-copy")
	b := admin.backup(t, "forgejo")
	m.write("after-the-copy")
	// The original's volume backups, as the gateway's target holds them
	// (restic writes there only on a backup or forget; locks come and go).
	repo := func(app string) string {
		return kubectl(t, "-n", "cell-system", "exec", "deploy/backup-gateway", "--", "sh", "-c",
			`rclone lsl --config /target/rclone.conf "target:$(cat /target/root)/apps/`+app+`" 2>/dev/null | grep -v " locks/" | sort || true`)
	}
	before := repo("forgejo/volumes")

	change := admin.propose(t, admin, http.MethodPost, "/v0/apps/forgejo/copy", map[string]any{"backup": b})
	t.Cleanup(func() {
		name := admin.propose(t, admin, http.MethodDelete, "/v0/apps/forgejo-copy?deleteData=true", nil)
		admin.waitChange(t, name, 10*time.Minute, "Succeeded")
	})
	admin.waitChange(t, change, 20*time.Minute, "Succeeded")
	waitFor(t, 25*time.Minute, func() error {
		var list cellv1.RestoreList
		if err := kube(t).List(context.Background(), &list); err != nil {
			return err
		}
		for _, rs := range list.Items {
			if rs.Spec.App == "forgejo-copy" {
				if rs.Status.Phase == cellv1.RunFailed {
					t.Fatalf("restore of the copy failed: %s", rs.Status.Message)
				}
				if rs.Status.Phase == cellv1.RunCompleted {
					return nil
				}
				return fmt.Errorf("restore %s: %s %s", rs.Name, rs.Status.Step, rs.Status.Message)
			}
		}
		return fmt.Errorf("no restore of the copy yet")
	})
	// A copy has no reference manifest: it is there, so nothing installs it.
	admin.installedAs(t, "forgejo-copy", nil, 15*time.Minute)

	marker{t: t, app: "forgejo-copy", database: "forgejo"}.expect("in-the-copy")
	m.expect("after-the-copy")
	if after := repo("forgejo/volumes"); after != before {
		t.Errorf("the original's backups changed while the copy restored:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if own := repo("forgejo-copy"); strings.TrimSpace(own) != "" {
		t.Errorf("the copy wrote backups of its own:\n%s", own)
	}
	if plugins := kubectl(t, "-n", "app-forgejo-copy", "get", "clusters.postgresql.cnpg.io", "db", "-o", "jsonpath={.spec.plugins}"); plugins != "" {
		t.Errorf("the copy's database archives: %s", plugins)
	}
	admin.do(t, http.MethodPost, "/v0/apps/forgejo-copy/backups", nil, http.StatusConflict)
	if v := admin.do(t, http.MethodGet, "/v0/apps/forgejo-copy", nil, http.StatusOK); field(v, "copyOf", "app") != "forgejo" || field(v, "copyOf", "backup") != b {
		t.Errorf("copy's view: %v", field(v, "copyOf"))
	}
	t.Logf("forgejo-copy runs backup %s next to forgejo; the original's backups are unchanged", b)
}
