// The machine's own ports (E-214): every 10 seconds, what the cell's machine
// listens on at the cell's address (CELL_ADDRESS) goes to the config map
// cell-host-ports with that address, where the operator keeps app ports off
// it. It runs in
// the machine's network namespace to see its sockets.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/hostports"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	addr := net.ParseIP(os.Getenv("CELL_ADDRESS"))
	if addr == nil {
		log.Error("CELL_ADDRESS is no address", "value", os.Getenv("CELL_ADDRESS"))
		os.Exit(1)
	}
	c, err := client.New(ctrl.GetConfigOrDie(), client.Options{})
	if err != nil {
		log.Error("connect to the cluster", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.HostPortsConfigMap}}
	written := "-" // no report yet: the first one is always written
	tick := time.NewTicker(10 * time.Second)
	for {
		ports, err := hostports.Listening("/proc", addr)
		if now := strings.Join(ports, " "); err == nil && now != written {
			body, _ := json.Marshal(map[string]any{"data": map[string]string{"address": addr.String(), "ports": now}})
			if err = c.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err == nil {
				written = now
				log.Info("the machine's ports", "ports", now)
			}
		}
		if err != nil {
			log.Error("report the machine's ports", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
