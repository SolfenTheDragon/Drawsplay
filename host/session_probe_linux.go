//go:build linux

package main

// Which graphical session the host serves, found from the live system rather
// than trusted from the environment the host started with. That environment
// is missing when the host starts outside the session (over SSH, from a
// TTY), and stale when the user logs out and into another session while the
// host keeps running: X11 one time, Hyprland the next.
//
// logind (systemd-logind, or elogind) names the user's graphical session:
// its type (x11, wayland), its X display, and its desktop. The Wayland
// compositor is the process serving a socket in XDG_RUNTIME_DIR that belongs
// to that session; its name tells sway from Hyprland, mango, KWin, Mutter or
// Muffin, and its pid finds the compositor's own IPC socket. Without logind
// the live sockets alone decide, when only one session can be the user's.
//
// refreshLinuxSession writes what it found into the process environment,
// which the rest of the host and the programs it runs (ffmpeg, gst-launch,
// xrandr) read, and drops what belonged to another session. It changes
// nothing when it cannot tell.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const logindTimeout = 2 * time.Second

// logindSession is one of the user's login sessions.
type logindSession struct {
	Path    dbus.ObjectPath
	Type    string // x11, wayland, tty, ...
	Display string // the X display of an x11 session
	Desktop string // XDG_SESSION_DESKTOP, e.g. hyprland, plasma, gnome
	Class   string // user, greeter, ...
	Active  bool
	Remote  bool
	// Primary: logind's display session for the user.
	Primary bool
}

func (s logindSession) graphical() bool {
	return (s.Type == "x11" || s.Type == "wayland") && s.Class == "user" && !s.Remote
}

// Test hooks.
var (
	logindUserSessions = queryLogindSessions
	// logindSessionOfPID is the session a process belongs to, or "".
	logindSessionOfPID = queryLogindSessionOf
	// socketPeerPID is the pid of the process listening on a unix socket.
	socketPeerPID = unixListenerPID
	procComm      = readProcComm
	procParent    = readProcParent
	procCmdline   = readProcCmdline
	procList      = listProcs
	// x11SocketDir holds the X servers' sockets.
	x11SocketDir = "/tmp/.X11-unix"
)

// linuxSessionInfo is the session the host serves.
type linuxSessionInfo struct {
	Type           string // wayland or x11
	Source         string // logind, sockets
	Desktop        string // an XDG_CURRENT_DESKTOP name, or ""
	Compositor     string // the Wayland compositor's process name
	CompositorPID  int
	WaylandDisplay string // socket name in XDG_RUNTIME_DIR
	Display        string // X display, ":N", or "" for none
	XAuthority     string
	// IPC sockets of the compositors that have one; "" unsets.
	SwaySock, HyprSignature, MangoSock string
}

var linuxSession struct {
	mu   sync.Mutex
	last string
}

// compositorDesktops maps a compositor's process name (as /proc/pid/comm
// truncates it) to its XDG_CURRENT_DESKTOP name.
var compositorDesktops = map[string]string{
	"sway":            "sway",
	"Hyprland":        "Hyprland",
	"mango":           "mango",
	"kwin_wayland":    "KDE",
	"kwin_wayland_wr": "KDE", // kwin_wayland_wrapper holds the sockets
	"gnome-shell":     "GNOME",
	"cinnamon":        "X-Cinnamon",
	"labwc":           "labwc",
	"river":           "river",
	"niri":            "niri",
	"wayfire":         "Wayfire",
	"weston":          "Weston",
	"cosmic-comp":     "COSMIC",
}

// sessionDesktopParts maps a part of logind's desktop name (the session
// file's, so it varies: plasma, plasmawayland, plasmax11, gnome-xorg,
// ubuntu, hyprland-uwsm) to an XDG_CURRENT_DESKTOP name. The first match
// wins.
var sessionDesktopParts = []struct{ part, desktop string }{
	{"plasma", "KDE"}, {"kde", "KDE"},
	{"cinnamon", "X-Cinnamon"},
	{"gnome", "GNOME"}, {"ubuntu", "GNOME"}, {"pop", "GNOME"},
	{"hyprland", "Hyprland"}, {"sway", "sway"}, {"mango", "mango"},
	{"xfce", "XFCE"}, {"mate", "MATE"}, {"lxqt", "LXQt"}, {"budgie", "Budgie"},
	{"labwc", "labwc"}, {"river", "river"}, {"niri", "niri"}, {"wayfire", "Wayfire"}, {"cosmic", "COSMIC"},
}

// sessionDesktop is the XDG_CURRENT_DESKTOP name of logind's desktop name,
// or "".
func sessionDesktop(name string) string {
	name = strings.ToLower(name)
	for _, p := range sessionDesktopParts {
		if strings.Contains(name, p.part) {
			return p.desktop
		}
	}
	return ""
}

// refreshLinuxSession finds the session and puts it into the environment.
func refreshLinuxSession() {
	linuxSession.mu.Lock()
	defer linuxSession.mu.Unlock()
	dir := runtimeDir()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			_ = os.Setenv("XDG_RUNTIME_DIR", dir)
		}
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" && ownSocket(filepath.Join(dir, "bus")) {
		_ = os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "bus"))
	}
	info, err := probeLinuxSession(dir, os.Getenv("WAYLAND_DISPLAY"), os.Getenv("DISPLAY"))
	if err != nil {
		throttledLog("linux-session", "Could not tell which desktop session to use (%v); going by the environment DrawSplay started with", err)
		return
	}
	if info.Type == "" {
		return
	}
	// An XWayland the host cannot trace to the compositor, but alive.
	if env := os.Getenv("DISPLAY"); info.Type == "wayland" && info.Display == "" && x11SocketLive(env) {
		info.Display = env
	}
	applyLinuxSession(info)
	note := info.String()
	if note != linuxSession.last {
		linuxSession.last = note
		log.Printf("Desktop session: %s", note)
	}
}

func (s linuxSessionInfo) String() string {
	var b strings.Builder
	switch s.Type {
	case "wayland":
		b.WriteString("Wayland")
		if s.Compositor != "" {
			fmt.Fprintf(&b, ", %s (pid %d)", s.Compositor, s.CompositorPID)
		}
		fmt.Fprintf(&b, " on %s", s.WaylandDisplay)
		if s.Display != "" {
			fmt.Fprintf(&b, ", XWayland %s", s.Display)
		}
	default:
		fmt.Fprintf(&b, "X11 %s", s.Display)
	}
	if s.Desktop != "" {
		fmt.Fprintf(&b, ", desktop %s", s.Desktop)
	}
	fmt.Fprintf(&b, " (from %s)", s.Source)
	return b.String()
}

// applyLinuxSession writes the session into the environment.
func applyLinuxSession(s linuxSessionInfo) {
	set := func(key, value string) {
		if value == "" {
			_ = os.Unsetenv(key)
		} else {
			_ = os.Setenv(key, value)
		}
	}
	set("XDG_SESSION_TYPE", s.Type)
	set("WAYLAND_DISPLAY", s.WaylandDisplay)
	set("DISPLAY", s.Display)
	if s.XAuthority != "" {
		set("XAUTHORITY", s.XAuthority)
	}
	set("SWAYSOCK", s.SwaySock)
	set("HYPRLAND_INSTANCE_SIGNATURE", s.HyprSignature)
	set("MANGO_INSTANCE_SIGNATURE", s.MangoSock)
	if s.Desktop != "" && !desktopListHas(os.Getenv("XDG_CURRENT_DESKTOP"), s.Desktop) {
		set("XDG_CURRENT_DESKTOP", s.Desktop)
	}
}

func desktopListHas(list, name string) bool {
	for _, d := range strings.Split(list, ":") {
		if strings.EqualFold(d, name) || strings.EqualFold(strings.TrimPrefix(d, "X-"), strings.TrimPrefix(name, "X-")) {
			return true
		}
	}
	return false
}

// probeLinuxSession finds the session from logind, or from the live sockets
// without it. envWayland and envDisplay, the environment's values, settle a
// choice the system leaves open. An empty Type: no graphical session found.
func probeLinuxSession(dir, envWayland, envDisplay string) (linuxSessionInfo, error) {
	sessions, err := logindUserSessions()
	if err != nil || len(sessions) == 0 {
		return probeBySockets(dir, envWayland, envDisplay)
	}
	sess, ok := pickLogindSession(sessions)
	if !ok {
		return probeBySockets(dir, envWayland, envDisplay)
	}
	info := linuxSessionInfo{Type: sess.Type, Source: "logind", Desktop: sessionDesktop(sess.Desktop)}
	if sess.Type == "x11" {
		if sess.Display == "" {
			return linuxSessionInfo{}, errors.New("logind names no X display for the X11 session")
		}
		info.Display = sess.Display
		info.XAuthority = xAuthorityFor(sess.Display)
		return info, nil
	}
	socks := waylandSockets(dir)
	var mine []waylandSocket
	for _, w := range socks {
		if logindSessionOfPID(w.pid) == sess.Path {
			mine = append(mine, w)
		}
	}
	if len(mine) == 0 {
		// A compositor started as a user service (KWin in Plasma 6, any
		// under uwsm) is not in the login session: go by its name.
		for _, w := range socks {
			if d := compositorDesktops[w.comm]; d != "" && info.Desktop != "" && strings.EqualFold(d, info.Desktop) {
				mine = append(mine, w)
			}
		}
	}
	if len(mine) == 0 {
		// A compositor of an unknown name: the only top-level one.
		var top []waylandSocket
		for _, w := range socks {
			if !processNested(w.pid) {
				top = append(top, w)
			}
		}
		if len(top) == 1 {
			mine = top
		}
	}
	w, err := pickWaylandSocket(mine, envWayland)
	if err != nil {
		return linuxSessionInfo{}, err
	}
	if w.name == "" {
		return linuxSessionInfo{}, fmt.Errorf("no Wayland socket in %s belongs to the %s session", dir, sess.Desktop)
	}
	return fillWayland(info, dir, w), nil
}

// pickLogindSession picks logind's display session for the user, or else
// the active graphical one.
func pickLogindSession(sessions []logindSession) (logindSession, bool) {
	for _, s := range sessions {
		if s.Primary && s.graphical() {
			return s, true
		}
	}
	for _, s := range sessions {
		if s.Active && s.graphical() {
			return s, true
		}
	}
	return logindSession{}, false
}

// probeBySockets decides from the live sockets, in order: the environment's
// Wayland socket; the only top-level compositor; the environment's X
// display; the only compositor, nested or not; the only X server of this
// user's. A compositor nested in an X11 session thus never takes it over.
func probeBySockets(dir, envWayland, envDisplay string) (linuxSessionInfo, error) {
	var top []waylandSocket
	socks := waylandSockets(dir)
	for _, w := range socks {
		if w.name == filepath.Base(envWayland) {
			return fillWayland(linuxSessionInfo{Type: "wayland", Source: "sockets"}, dir, w), nil
		}
		if !processNested(w.pid) {
			top = append(top, w)
		}
	}
	if len(top) > 1 {
		return linuxSessionInfo{}, fmt.Errorf("%d Wayland compositors run", len(top))
	}
	if len(top) == 1 {
		return fillWayland(linuxSessionInfo{Type: "wayland", Source: "sockets"}, dir, top[0]), nil
	}
	if envDisplay != "" && x11SocketLive(envDisplay) {
		return linuxSessionInfo{Type: "x11", Source: "sockets", Display: envDisplay, XAuthority: xAuthorityFor(envDisplay)}, nil
	}
	if len(socks) == 1 {
		return fillWayland(linuxSessionInfo{Type: "wayland", Source: "sockets"}, dir, socks[0]), nil
	}
	var mine []string
	for _, d := range x11Displays() {
		if p, err := x11SocketPath(d); err == nil && ownSocket(p) {
			mine = append(mine, d)
		}
	}
	if len(mine) == 1 {
		return linuxSessionInfo{Type: "x11", Source: "sockets", Display: mine[0], XAuthority: xAuthorityFor(mine[0])}, nil
	}
	return linuxSessionInfo{}, nil
}

type waylandSocket struct {
	name string // in XDG_RUNTIME_DIR
	pid  int
	comm string
}

// waylandSockets lists the live Wayland sockets of this user's in dir.
func waylandSockets(dir string) []waylandSocket {
	paths, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
	sort.Strings(paths)
	var out []waylandSocket
	for _, p := range paths {
		if strings.HasSuffix(p, ".lock") || !ownSocket(p) {
			continue
		}
		pid, err := socketPeerPID(p)
		if err != nil {
			continue
		}
		out = append(out, waylandSocket{name: filepath.Base(p), pid: pid, comm: procComm(pid)})
	}
	return out
}

// pickWaylandSocket picks among one session's sockets: the environment's,
// else the first a known compositor serves. A compositor may serve two
// (wayland-0 and wayland-1); another one's is a nested session.
func pickWaylandSocket(socks []waylandSocket, envWayland string) (waylandSocket, error) {
	if len(socks) == 0 {
		return waylandSocket{}, nil
	}
	for _, w := range socks {
		if w.name == filepath.Base(envWayland) {
			return w, nil
		}
	}
	first := socks[0]
	for _, w := range socks[1:] {
		if w.pid != first.pid && !processNested(w.pid) && !processNested(first.pid) {
			return waylandSocket{}, fmt.Errorf("%d Wayland compositors serve the session", len(socks))
		}
	}
	for _, w := range socks {
		if !processNested(w.pid) {
			return w, nil
		}
	}
	return first, nil
}

// fillWayland completes a Wayland session from its compositor: the desktop
// name, the compositor's IPC socket and its XWayland display.
func fillWayland(info linuxSessionInfo, dir string, w waylandSocket) linuxSessionInfo {
	info.WaylandDisplay, info.Compositor, info.CompositorPID = w.name, w.comm, w.pid
	if d := compositorDesktops[w.comm]; d != "" {
		info.Desktop = d
	}
	switch w.comm {
	case "sway":
		if p := filepath.Join(dir, fmt.Sprintf("sway-ipc.%d.%d.sock", os.Getuid(), w.pid)); ownSocket(p) {
			info.SwaySock = p
		}
	case "Hyprland":
		info.HyprSignature = hyprSignatureOf(dir, w.pid)
	case "mango":
		if p := filepath.Join(dir, fmt.Sprintf("mango-%d.sock", w.pid)); ownSocket(p) {
			info.MangoSock = p
		}
	}
	for _, d := range x11Displays() {
		p, err := x11SocketPath(d)
		if err != nil {
			continue
		}
		pid, err := socketPeerPID(p)
		if err == nil && descendsFrom(pid, w.pid) {
			info.Display = d
			info.XAuthority = xAuthorityFor(d)
			break
		}
	}
	return info
}

// hyprSignatureOf finds the Hyprland instance process pid runs.
func hyprSignatureOf(dir string, pid int) string {
	for _, base := range []string{filepath.Join(dir, "hypr"), "/tmp/hypr"} {
		socks, _ := filepath.Glob(filepath.Join(base, "*", ".socket.sock"))
		for _, s := range socks {
			if got, err := socketPeerPID(s); err == nil && got == pid {
				return filepath.Base(filepath.Dir(s))
			}
		}
	}
	return ""
}

// descendsFrom reports whether pid is root or one of its near descendants
// (XWayland runs as a child of the compositor, or of its wrapper's child).
func descendsFrom(pid, root int) bool {
	for range 4 {
		if pid == root {
			return true
		}
		if pid <= 1 {
			return false
		}
		pid = procParent(pid)
	}
	return false
}

// x11Displays lists the X displays with a socket, in order.
func x11Displays() []string {
	paths, _ := filepath.Glob(filepath.Join(x11SocketDir, "X*"))
	var nums []int
	for _, p := range paths {
		if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(p), "X")); err == nil {
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	out := make([]string, len(nums))
	for i, n := range nums {
		out[i] = ":" + strconv.Itoa(n)
	}
	return out
}

func x11SocketPath(display string) (string, error) {
	n, err := parseX11Display(display)
	if err != nil {
		return "", err
	}
	return filepath.Join(x11SocketDir, "X"+strconv.Itoa(n)), nil
}

func x11SocketLive(display string) bool {
	p, err := x11SocketPath(display)
	if err != nil {
		return false
	}
	_, err = socketPeerPID(p)
	return err == nil
}

// xAuthorityFor finds an X authority file for display that this user can
// read: the one the X server was started with (-auth), else XAUTHORITY,
// else ~/.Xauthority. "" leaves XAUTHORITY as it is.
func xAuthorityFor(display string) string {
	cands := xServerAuthFiles(display)
	cands = append(cands, os.Getenv("XAUTHORITY"))
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".Xauthority"))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if f, err := os.Open(c); err == nil {
			f.Close()
			return c
		}
	}
	return ""
}

// xServerAuthFiles lists the -auth files of the X servers serving display:
// the socket's owner, then an X server under it (a compositor that holds
// the socket hands it to XWayland, which has the -auth: KWin, Mutter), then
// any other X server of that display.
func xServerAuthFiles(display string) []string {
	owner := 0
	if p, err := x11SocketPath(display); err == nil {
		if pid, err := socketPeerPID(p); err == nil {
			owner = pid
		}
	}
	type server struct {
		auth string
		rank int
	}
	var servers []server
	for _, pid := range procList() {
		rank := 2
		switch {
		case pid == owner:
			rank = 0
		case owner != 0 && descendsFrom(pid, owner):
			rank = 1
		}
		if rank > 0 && !xServerComm(procComm(pid)) {
			continue
		}
		args := procCmdline(pid)
		serves := pid == owner
		auth := ""
		for i, a := range args {
			if i > 0 && a == display {
				serves = true
			}
			if a == "-auth" && i+1 < len(args) {
				auth = args[i+1]
			}
		}
		if serves && auth != "" {
			servers = append(servers, server{auth, rank})
		}
	}
	sort.SliceStable(servers, func(i, j int) bool { return servers[i].rank < servers[j].rank })
	out := make([]string, len(servers))
	for i, s := range servers {
		out[i] = s.auth
	}
	return out
}

func xServerComm(comm string) bool {
	return comm == "Xwayland" || comm == "Xorg" || comm == "X" || comm == "Xvfb"
}

// listProcs lists the pids in /proc.
func listProcs() []int {
	entries, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out
}

func readProcComm(pid int) string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readProcParent is pid's parent, or 0.
func readProcParent(pid int) int {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	// The command name, in parentheses, may hold spaces and parentheses.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0
	}
	fields := strings.Fields(string(b[i+1:]))
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}

func readProcCmdline(pid int) []string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
}

// queryLogindSessions lists the user's sessions, logind's display session
// marked Primary.
func queryLogindSessions() ([]logindSession, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), logindTimeout)
	defer cancel()
	mgr := conn.Object("org.freedesktop.login1", "/org/freedesktop/login1")
	var userPath dbus.ObjectPath
	if err := mgr.CallWithContext(ctx, "org.freedesktop.login1.Manager.GetUser", 0, uint32(os.Getuid())).Store(&userPath); err != nil {
		return nil, err
	}
	user := conn.Object("org.freedesktop.login1", userPath)
	var primary struct {
		ID   string
		Path dbus.ObjectPath
	}
	if v, err := user.GetProperty("org.freedesktop.login1.User.Display"); err == nil {
		_ = dbus.Store([]any{v.Value()}, &primary)
	}
	v, err := user.GetProperty("org.freedesktop.login1.User.Sessions")
	if err != nil {
		return nil, err
	}
	var list []struct {
		ID   string
		Path dbus.ObjectPath
	}
	if err := dbus.Store([]any{v.Value()}, &list); err != nil {
		return nil, err
	}
	var out []logindSession
	for _, l := range list {
		var props map[string]dbus.Variant
		obj := conn.Object("org.freedesktop.login1", l.Path)
		if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.GetAll", 0, "org.freedesktop.login1.Session").Store(&props); err != nil {
			continue
		}
		str := func(k string) string { s, _ := props[k].Value().(string); return s }
		flag := func(k string) bool { b, _ := props[k].Value().(bool); return b }
		out = append(out, logindSession{
			Path: l.Path, Type: str("Type"), Display: str("Display"), Desktop: str("Desktop"), Class: str("Class"),
			Active: flag("Active"), Remote: flag("Remote"), Primary: l.Path == primary.Path,
		})
	}
	return out, nil
}

// queryLogindSessionOf is the session process pid belongs to, or "".
func queryLogindSessionOf(pid int) dbus.ObjectPath {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return ""
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), logindTimeout)
	defer cancel()
	var path dbus.ObjectPath
	if err := conn.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		CallWithContext(ctx, "org.freedesktop.login1.Manager.GetSessionByPID", 0, uint32(pid)).Store(&path); err != nil {
		return ""
	}
	return path
}
