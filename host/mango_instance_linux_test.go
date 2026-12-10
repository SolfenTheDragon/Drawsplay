//go:build linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// mangoInstances serves a fake mango per pid in a runtime directory, and
// Wayland sockets served by the given pids, with the process lookups
// stubbed: a socket's listener is the pid it was made for.
func mangoInstances(t *testing.T, mangos []int, wayland map[string]int, nested map[int]bool) string {
	t.Helper()
	dir := shortTempDir(t)
	peers := map[string]int{}
	for _, pid := range mangos {
		p := filepath.Join(dir, "mango-"+strconv.Itoa(pid)+".sock")
		serveUnix(t, p, (&fakeMango{}).serve)
		peers[p] = pid
	}
	for name, pid := range wayland {
		p := filepath.Join(dir, name)
		serveUnix(t, p, func(c net.Conn) { c.Close() })
		peers[p] = pid
	}
	prevPeer, prevNested := socketPeerPID, processNested
	socketPeerPID = func(path string) (int, error) {
		if pid, ok := peers[path]; ok {
			return pid, nil
		}
		return 0, os.ErrNotExist
	}
	processNested = func(pid int) bool { return nested[pid] }
	t.Cleanup(func() { socketPeerPID, processNested = prevPeer, prevNested })
	return dir
}

func TestFindMangoPicksTheSessionsInstance(t *testing.T) {
	tests := []struct {
		name           string
		mangos         []int
		wayland        map[string]int
		nested         map[int]bool
		waylandDisplay string
		wantPID        int
		wantWayland    string
		wantErr        string
	}{
		{name: "none"},
		{name: "the one serving WAYLAND_DISPLAY", mangos: []int{101, 202}, wayland: map[string]int{"wayland-1": 101, "wayland-2": 202},
			waylandDisplay: "wayland-2", wantPID: 202},
		{name: "another compositor's session", mangos: []int{101}, wayland: map[string]int{"wayland-0": 55},
			waylandDisplay: "wayland-0"},
		{name: "the only one, with its Wayland socket", mangos: []int{101}, wayland: map[string]int{"wayland-0": 55, "wayland-1": 101},
			wantPID: 101, wantWayland: "wayland-1"},
		{name: "a stale WAYLAND_DISPLAY counts as unset", mangos: []int{101}, wayland: map[string]int{"wayland-1": 101},
			waylandDisplay: "wayland-9", wantPID: 101, wantWayland: "wayland-1"},
		{name: "the top-level one over a nested one", mangos: []int{101, 202}, wayland: map[string]int{"wayland-1": 101, "wayland-2": 202},
			nested: map[int]bool{101: true}, wantPID: 202, wantWayland: "wayland-2"},
		{name: "two top-level ones", mangos: []int{101, 202},
			wantErr: "2 mango instances run (pids 101, 202)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := mangoInstances(t, tt.mangos, tt.wayland, tt.nested)
			inst, wayland, err := findMango(dir, tt.waylandDisplay)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if inst.pid != tt.wantPID || wayland != tt.wantWayland {
				t.Fatalf("found pid %d, Wayland %q; want %d, %q", inst.pid, wayland, tt.wantPID, tt.wantWayland)
			}
			if tt.wantPID != 0 && inst.sock != filepath.Join(dir, "mango-"+strconv.Itoa(tt.wantPID)+".sock") {
				t.Fatalf("socket %q", inst.sock)
			}
		})
	}
}

func TestFindMangoSkipsDeadAndForeignSockets(t *testing.T) {
	dir := mangoInstances(t, []int{101}, nil, nil)
	// A crashed mango's leftover socket file, and names that are not a pid.
	for _, name := range []string{"mango-300.sock", "mango-abc.sock"} {
		l, err := net.Listen("unix", filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close()
	}
	// A link to the live socket is not taken.
	if err := os.Symlink(filepath.Join(dir, "mango-101.sock"), filepath.Join(dir, "mango-400.sock")); err != nil {
		t.Fatal(err)
	}
	live := liveMangos(dir)
	if len(live) != 1 || live[0].pid != 101 {
		t.Fatalf("live = %+v", live)
	}
}

func TestMangoSocketAdoptsTheFoundInstance(t *testing.T) {
	dir := mangoInstances(t, []int{101}, map[string]int{"wayland-1": 101}, nil)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "")
	// Left over from a mango since restarted.
	t.Setenv("MANGO_INSTANCE_SIGNATURE", filepath.Join(dir, "mango-99.sock"))
	t.Setenv("SWAYSOCK", "")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	want := filepath.Join(dir, "mango-101.sock")
	if b, ok := detectWlExtBackend().(mangoBackend); !ok || b.sock != want {
		t.Fatalf("detected %v", detectWlExtBackend())
	}
	if got := os.Getenv("MANGO_INSTANCE_SIGNATURE"); got != want {
		t.Fatalf("MANGO_INSTANCE_SIGNATURE = %q", got)
	}
	if got := os.Getenv("WAYLAND_DISPLAY"); got != "wayland-1" {
		t.Fatalf("WAYLAND_DISPLAY = %q", got)
	}
	if currentLinuxSessionBackend() != "wayland" {
		t.Fatal("the session is not seen as Wayland")
	}
}

func TestUnixListenerPIDIsTheListener(t *testing.T) {
	p := filepath.Join(shortTempDir(t), "s")
	serveUnix(t, p, func(c net.Conn) { c.Close() })
	if pid, err := unixListenerPID(p); err != nil || pid != os.Getpid() {
		t.Fatalf("pid %d, %v; want %d", pid, err, os.Getpid())
	}
}

func TestProcNestedInSession(t *testing.T) {
	if procNestedInSession(-1) {
		t.Fatal("an unreadable process counted as nested")
	}
	nested := os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("DISPLAY") != ""
	if got := procNestedInSession(os.Getpid()); got != nested {
		t.Fatalf("this process nested = %v, want %v", got, nested)
	}
}
