// Command mailgate starts the cell's own mail server (E-215). It runs in the
// server's container at every start, before the server opens a port: it
// reads Secret cell-mail-revoke fresh from the cluster and starts the server
// in recovery mode, closed to mail apps, unless the Secret is gone or holds
// nobody. A read that keeps failing closes it too.
//
//	mailgate copy DIR             put mailgate into DIR (the server's image has no cluster client)
//	mailgate PROGRAM [ARG...]     decide, then run the server in its place
package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const recovery = "STALWART_RECOVERY_MODE"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(os.Args) == 3 && os.Args[1] == "copy" {
		if err := copySelf(os.Args[2]); err != nil {
			log.Error("copy", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		log.Error("usage: mailgate copy DIR | mailgate PROGRAM [ARG...]")
		os.Exit(2)
	}
	env := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, recovery+"=") })
	if closed(log) {
		env = append(env, recovery+"=true")
	}
	err := syscall.Exec(os.Args[1], os.Args[1:], env)
	log.Error("start the mail server", "error", err)
	os.Exit(1)
}

// closed reads the Secret, for up to a minute (the liveness probe waits two)
// while the cluster does not answer.
func closed(log *slog.Logger) bool {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Error("mail server starts closed to mail apps: no cluster access", "error", err)
		return true
	}
	cfg.Timeout = 10 * time.Second
	core, err := corev1client.NewForConfig(cfg)
	if err != nil {
		log.Error("mail server starts closed to mail apps: no cluster access", "error", err)
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for {
		closed, err := cell.MailClosed(core.Secrets(cell.SystemNamespace).Get(ctx, cell.MailRevoke, metav1.GetOptions{}))
		if err == nil {
			if closed {
				log.Info("mail server starts closed to mail apps: mail passwords wait to be revoked", "secret", cell.SystemNamespace+"/"+cell.MailRevoke)
			}
			return closed
		}
		log.Error("read the mail passwords to revoke", "error", err)
		select {
		case <-ctx.Done():
			log.Error("mail server starts closed to mail apps: the mail passwords to revoke are unknown")
			return true
		case <-time.After(5 * time.Second):
		}
	}
}

func copySelf(dir string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(filepath.Join(dir, "mailgate"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
