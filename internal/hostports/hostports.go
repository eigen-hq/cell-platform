// Package hostports lists the ports a machine listens on itself, read from
// /proc/net in the machine's network namespace (E-214).
package hostports

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Listening lists the ports, as "tcp/22", of the TCP sockets that listen
// and the UDP sockets that wait for any sender, bound to any address or to
// addr: traffic to addr reaches these. proc is where procfs is mounted.
func Listening(proc string, addr net.IP) ([]string, error) {
	var out []string
	// The socket states: TCP_LISTEN, and TCP_CLOSE for an unconnected UDP socket.
	for _, t := range []struct{ file, proto, state string }{
		{"tcp", "tcp", "0A"}, {"tcp6", "tcp", "0A"}, {"udp", "udp", "07"}, {"udp6", "udp", "07"},
	} {
		raw, err := os.ReadFile(filepath.Join(proc, "net", t.file))
		if errors.Is(err, fs.ErrNotExist) {
			continue // a machine without IPv6
		}
		if err != nil {
			return nil, err
		}
		for _, row := range strings.Split(string(raw), "\n")[1:] {
			f := strings.Fields(row)
			if len(f) < 4 || f[3] != t.state {
				continue
			}
			ip, port, err := local(f[1])
			if err != nil {
				return nil, fmt.Errorf("%s: %q: %w", t.file, row, err)
			}
			if ip.IsUnspecified() || ip.Equal(addr) {
				out = append(out, t.proto+"/"+strconv.Itoa(port))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// local reads a local_address like 0100007F:0016: the address as the
// kernel's 32-bit words in the machine's byte order, the port in hex.
func local(s string) (net.IP, int, error) {
	a, p, _ := strings.Cut(s, ":")
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return nil, 0, err
	}
	b, err := hex.DecodeString(a)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil, 0, fmt.Errorf("address %q", a)
	}
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		binary.NativeEndian.PutUint32(ip[i:], binary.BigEndian.Uint32(b[i:]))
	}
	return ip, int(port), nil
}
