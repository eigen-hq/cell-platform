package hostports

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The machine's own listeners at the cell's address: TCP sockets that
// listen and UDP sockets that wait for any sender, bound to any address or
// to the cell's. Loopback, other addresses, connections and connected UDP
// sockets stay out.
func TestListening(t *testing.T) {
	proc := t.TempDir()
	write := func(name, rows string) {
		t.Helper()
		head := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
		if err := os.MkdirAll(filepath.Join(proc, "net"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, "net", name), []byte(head+rows), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("tcp", ""+
		"   0: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0\n"+ // *:22
		"   1: 0100007F:0CEA 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0 100 0 0 10 0\n"+ // 127.0.0.1:3306
		"   2: 05000A0A:08AE 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 3 1 0 100 0 0 10 0\n"+ // 10.10.0.5:2222
		"   3: 06000A0A:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4 1 0 100 0 0 10 0\n"+ // 10.10.0.6:8080, other address
		"   4: 05000A0A:0016 0200000A:C350 01 00000000:00000000 00:00000000 00000000     0        0 5 1 0 100 0 0 10 0\n") // a connection
	write("tcp6", ""+
		"   0: 00000000000000000000000000000000:1A0A 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 6 1 0 100 0 0 10 0\n"+ // [::]:6666
		"   1: 00000000000000000000000001000000:1A0B 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 7 1 0 100 0 0 10 0\n") // [::1]:6667
	write("udp", ""+
		"   0: 00000000:14E9 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 8 2 0\n"+ // *:5353
		"   1: 05000A0A:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 9 2 0\n"+ // 10.10.0.5:53
		"   2: 00000000:A1B2 08080808:0035 01 00000000:00000000 00:00000000 00000000     0        0 10 2 0\n") // connected
	// No udp6: a machine without IPv6.

	got, err := Listening(proc, net.ParseIP("10.10.0.5"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tcp/22", "tcp/2222", "tcp/6666", "udp/53", "udp/5353"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	write("udp", "   0: 00000000:ZZZZ 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 8 2 0\n")
	if _, err := Listening(proc, net.ParseIP("10.10.0.5")); err == nil {
		t.Error("a row it cannot read passed")
	}
}
