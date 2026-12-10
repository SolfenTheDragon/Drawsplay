//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/godbus/dbus/v5"
)

// fakeSystem stands in for the processes and sockets of a machine: every
// socket it makes is served by a listener, and the process lookups answer
// from its tables.
type fakeSystem struct {
	t        *testing.T
	run, x11 string // XDG_RUNTIME_DIR, the X socket directory
	peer     map[string]int
	comm     map[int]string
	parent   map[int]int
	cmdline  map[int][]string
	session  map[int]dbus.ObjectPath
	nested   map[int]bool
	logind   []logindSession
}

func newFakeSystem(t *testing.T) *fakeSystem {
	s := &fakeSystem{t: t, run: shortTempDir(t), x11: shortTempDir(t), peer: map[string]int{}, comm: map[int]string{},
		parent: map[int]int{}, cmdline: map[int][]string{}, session: map[int]dbus.ObjectPath{}, nested: map[int]bool{}}
	saved := []func(){}
	save := func(restore func()) { saved = append(saved, restore) }
	{
		v1, v2, v3, v4, v5, v6, v7, v8 := logindUserSessions, logindSessionOfPID, socketPeerPID, procComm, procParent, procCmdline, processNested, x11SocketDir
		save(func() {
			logindUserSessions, logindSessionOfPID, socketPeerPID, procComm, procParent, procCmdline, processNested, x11SocketDir = v1, v2, v3, v4, v5, v6, v7, v8
		})
	}
	logindUserSessions = func() ([]logindSession, error) {
		if s.logind == nil {
			return nil, errors.New("no logind")
		}
		return s.logind, nil
	}
	logindSessionOfPID = func(pid int) dbus.ObjectPath { return s.session[pid] }
	socketPeerPID = func(path string) (int, error) {
		if pid, ok := s.peer[path]; ok {
			return pid, nil
		}
		return 0, os.ErrNotExist
	}
	procComm = func(pid int) string { return s.comm[pid] }
	procParent = func(pid int) int { return s.parent[pid] }
	procCmdline = func(pid int) []string { return s.cmdline[pid] }
	processNested = func(pid int) bool { return s.nested[pid] }
	x11SocketDir = s.x11
	t.Cleanup(func() {
		for _, r := range saved {
			r()
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", s.run)
	for _, k := range []string{"XDG_SESSION_TYPE", "WAYLAND_DISPLAY", "DISPLAY", "XAUTHORITY", "SWAYSOCK",
		"HYPRLAND_INSTANCE_SIGNATURE", "MANGO_INSTANCE_SIGNATURE", "XDG_CURRENT_DESKTOP"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	linuxSession.mu.Lock()
	linuxSession.last = ""
	linuxSession.mu.Unlock()
	return s
}

// socket makes a socket at path served by process pid.
func (s *fakeSystem) socket(path string, pid int) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	serveUnix(s.t, path, func(c net.Conn) { c.Close() })
	s.peer[path] = pid
}

// compositor runs a Wayland compositor serving socket name.
func (s *fakeSystem) compositor(pid int, comm, name string) {
	s.comm[pid] = comm
	s.socket(filepath.Join(s.run, name), pid)
}

// xwayland runs an X server for display n as a child of parent, with an
// authority file this user can read.
func (s *fakeSystem) xwayland(pid, parent, n int) string {
	s.parent[pid] = parent
	s.socket(filepath.Join(s.x11, "X"+strconv.Itoa(n)), pid)
	auth := filepath.Join(s.run, "xauth_"+strconv.Itoa(n))
	if err := os.WriteFile(auth, nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
	s.cmdline[pid] = []string{"Xwayland", ":" + strconv.Itoa(n), "-rootless", "-auth", auth}
	return auth
}

func TestSessionProbeFollowsLogindToTheUsersNewSession(t *testing.T) {
	s := newFakeSystem(t)
	// The host started in a GNOME session the user has since left for
	// Hyprland; a nested sway runs in a Hyprland window.
	t.Setenv("XDG_SESSION_TYPE", "x11")
	t.Setenv("DISPLAY", ":7")
	t.Setenv("SWAYSOCK", "/run/user/1000/sway-ipc.1000.4.sock")
	t.Setenv("XDG_CURRENT_DESKTOP", "ubuntu:GNOME")
	const hyprland, sway, xwl = 100, 200, 101
	s.compositor(hyprland, "Hyprland", "wayland-1")
	s.compositor(sway, "sway", "wayland-2")
	s.nested[sway] = true
	s.socket(filepath.Join(s.run, "hypr", "abc_123", ".socket.sock"), hyprland)
	auth := s.xwayland(xwl, hyprland, 1)
	s.session[hyprland] = "/org/freedesktop/login1/session/_32"
	s.session[sway] = "/org/freedesktop/login1/session/_32"
	s.logind = []logindSession{
		{Path: "/org/freedesktop/login1/session/c1", Type: "x11", Display: ":0", Class: "greeter", Active: true},
		{Path: "/org/freedesktop/login1/session/_32", Type: "wayland", Desktop: "hyprland", Class: "user", Active: true, Primary: true},
	}

	refreshLinuxSession()
	want := map[string]string{
		"XDG_SESSION_TYPE": "wayland", "WAYLAND_DISPLAY": "wayland-1", "DISPLAY": ":1", "XAUTHORITY": auth,
		"HYPRLAND_INSTANCE_SIGNATURE": "abc_123", "SWAYSOCK": "", "XDG_CURRENT_DESKTOP": "Hyprland",
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if _, ok := detectWlExtBackend().(hyprBackend); !ok {
		t.Fatalf("detected %v", detectWlExtBackend())
	}
}

func TestSessionProbeFindsAnX11Session(t *testing.T) {
	s := newFakeSystem(t)
	// Left over from a sway session.
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("SWAYSOCK", "/run/user/1000/sway-ipc.1000.4.sock")
	auth := s.xwayland(50, 1, 0) // Xorg, with its -auth file readable
	s.logind = []logindSession{
		{Path: "/s/3", Type: "tty", Class: "user", Active: false},
		{Path: "/s/4", Type: "x11", Display: ":0", Desktop: "cinnamon", Class: "user", Active: true},
	}
	refreshLinuxSession()
	if currentLinuxSessionBackend() != "x11" || os.Getenv("DISPLAY") != ":0" || os.Getenv("XAUTHORITY") != auth {
		t.Fatalf("session %s, DISPLAY %q, XAUTHORITY %q", currentLinuxSessionBackend(), os.Getenv("DISPLAY"), os.Getenv("XAUTHORITY"))
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("SWAYSOCK") != "" {
		t.Fatal("the sway session's variables stayed")
	}
	if !isCinnamonDesktop() {
		t.Fatalf("XDG_CURRENT_DESKTOP = %q", os.Getenv("XDG_CURRENT_DESKTOP"))
	}
}

func TestSessionProbeFindsAUserServiceCompositorByName(t *testing.T) {
	// Started by uwsm as a user service: not in the login session.
	s := newFakeSystem(t)
	s.compositor(300, "kwin_wayland_wr", "wayland-0")
	s.logind = []logindSession{{Path: "/s/2", Type: "wayland", Desktop: "plasma", Class: "user", Active: true}}
	refreshLinuxSession()
	if os.Getenv("WAYLAND_DISPLAY") != "wayland-0" || !kdeWaylandSession() {
		t.Fatalf("WAYLAND_DISPLAY %q, XDG_CURRENT_DESKTOP %q", os.Getenv("WAYLAND_DISPLAY"), os.Getenv("XDG_CURRENT_DESKTOP"))
	}
}

func TestSessionProbeWithoutLogind(t *testing.T) {
	s := newFakeSystem(t)
	t.Setenv("WAYLAND_DISPLAY", "wayland-9") // stale
	s.compositor(400, "sway", "wayland-1")
	sock := filepath.Join(s.run, "sway-ipc."+strconv.Itoa(os.Getuid())+".400.sock")
	s.socket(sock, 400)
	refreshLinuxSession()
	if os.Getenv("WAYLAND_DISPLAY") != "wayland-1" || os.Getenv("SWAYSOCK") != sock || os.Getenv("XDG_SESSION_TYPE") != "wayland" {
		t.Fatalf("WAYLAND_DISPLAY %q, SWAYSOCK %q", os.Getenv("WAYLAND_DISPLAY"), os.Getenv("SWAYSOCK"))
	}
	if _, ok := detectWlExtBackend().(swayBackend); !ok {
		t.Fatalf("detected %v", detectWlExtBackend())
	}
}

func TestSessionProbeKeepsAnX11SessionWithANestedCompositor(t *testing.T) {
	s := newFakeSystem(t)
	t.Setenv("DISPLAY", ":0")
	s.xwayland(50, 1, 0) // Xorg
	s.compositor(60, "weston", "wayland-0")
	s.nested[60] = true // in a window of the X11 desktop
	refreshLinuxSession()
	if currentLinuxSessionBackend() != "x11" || os.Getenv("WAYLAND_DISPLAY") != "" {
		t.Fatalf("session %s, WAYLAND_DISPLAY %q", currentLinuxSessionBackend(), os.Getenv("WAYLAND_DISPLAY"))
	}
}

func TestSessionProbeLeavesTheEnvironmentWhenItCannotTell(t *testing.T) {
	s := newFakeSystem(t)
	t.Setenv("WAYLAND_DISPLAY", "wayland-5")
	t.Setenv("DISPLAY", ":3")
	// Nothing at all, then two top-level compositors and no logind.
	refreshLinuxSession()
	s.compositor(1, "sway", "wayland-1")
	s.compositor(2, "Hyprland", "wayland-2")
	refreshLinuxSession()
	if os.Getenv("WAYLAND_DISPLAY") != "wayland-5" || os.Getenv("DISPLAY") != ":3" {
		t.Fatalf("WAYLAND_DISPLAY %q, DISPLAY %q", os.Getenv("WAYLAND_DISPLAY"), os.Getenv("DISPLAY"))
	}
}

func TestPickLogindSession(t *testing.T) {
	sessions := []logindSession{
		{Path: "/remote", Type: "x11", Class: "user", Active: true, Remote: true},
		{Path: "/greeter", Type: "wayland", Class: "greeter", Active: true},
		{Path: "/tty", Type: "tty", Class: "user", Active: true, Primary: true},
		{Path: "/desk", Type: "wayland", Class: "user", Active: true},
	}
	if s, ok := pickLogindSession(sessions); !ok || s.Path != "/desk" {
		t.Fatalf("picked %+v", s)
	}
	sessions = append(sessions, logindSession{Path: "/primary", Type: "x11", Class: "user", Primary: true})
	if s, _ := pickLogindSession(sessions); s.Path != "/primary" {
		t.Fatalf("picked %+v over logind's display session", s)
	}
}

func TestProcReaders(t *testing.T) {
	if got := readProcParent(os.Getpid()); got != os.Getppid() {
		t.Fatalf("parent %d, want %d", got, os.Getppid())
	}
	if readProcComm(os.Getpid()) == "" || len(readProcCmdline(os.Getpid())) == 0 {
		t.Fatal("could not read this process")
	}
	if readProcParent(-1) != 0 || readProcComm(-1) != "" || readProcCmdline(-1) != nil {
		t.Fatal("a missing process read as something")
	}
}
