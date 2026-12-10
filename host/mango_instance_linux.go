//go:build linux

package main

// Finding the running mango. mango listens on $XDG_RUNTIME_DIR/mango-<pid>.sock
// and passes that path on in MANGO_INSTANCE_SIGNATURE, which a host started
// some other way lacks, or holds from a mango since restarted. So the host
// looks for itself:
//
//   - MANGO_INSTANCE_SIGNATURE, when that mango answers;
//   - otherwise the mango whose process serves WAYLAND_DISPLAY (none when
//     another compositor does: that session is not mango's);
//   - otherwise, without WAYLAND_DISPLAY, the only mango that answers, or
//     the only one not nested in another session. Its Wayland socket is the
//     one that process serves.
//
// A mango found that way is put into MANGO_INSTANCE_SIGNATURE (and its
// socket into WAYLAND_DISPLAY when that is unset), so the rest of the host
// talks to the same session.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const mangoProbeTimeout = time.Second

// Test hooks.
var (
	// mangoPeerPID is the pid of the process listening on a unix socket.
	mangoPeerPID = unixListenerPID
	// mangoNested reports whether mango process pid runs inside another
	// graphical session.
	mangoNested = procNestedInSession
)

var mangoFound struct {
	mu   sync.Mutex
	last string // the last instance logged
}

type mangoInstance struct {
	sock string
	pid  int
}

// runtimeDir is XDG_RUNTIME_DIR, or the user's usual one.
func runtimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
}

// mangoSocket finds the running mango's IPC socket, or "" when this session
// has none.
func mangoSocket() string {
	if sock := os.Getenv("MANGO_INSTANCE_SIGNATURE"); sock != "" && mangoAnswers(sock) {
		return sock
	}
	inst, wayland, err := findMango(runtimeDir(), os.Getenv("WAYLAND_DISPLAY"))
	if err != nil {
		throttledLog("mango-find", "mango: %v", err)
		return ""
	}
	if inst.sock == "" {
		return ""
	}
	_ = os.Setenv("MANGO_INSTANCE_SIGNATURE", inst.sock)
	if wayland != "" {
		_ = os.Setenv("WAYLAND_DISPLAY", wayland)
	}
	note := fmt.Sprintf("%s (pid %d)", inst.sock, inst.pid)
	mangoFound.mu.Lock()
	if mangoFound.last != note {
		mangoFound.last = note
		log.Printf("Found mango at %s without MANGO_INSTANCE_SIGNATURE pointing at it", note)
	}
	mangoFound.mu.Unlock()
	return inst.sock
}

// findMango picks the mango of the session that waylandDisplay names, or
// the session's only one, among those listening in dir. wayland is the
// Wayland socket to use when waylandDisplay is empty. No mango is not an
// error; several the host cannot choose between are.
func findMango(dir, waylandDisplay string) (inst mangoInstance, wayland string, err error) {
	live := liveMangos(dir)
	if len(live) == 0 {
		return mangoInstance{}, "", nil
	}
	if waylandDisplay != "" {
		path := waylandDisplay
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if pid, err := mangoPeerPID(path); err == nil {
			for _, m := range live {
				if m.pid == pid {
					return m, "", nil
				}
			}
			return mangoInstance{}, "", nil // another compositor's session
		}
		// A stale WAYLAND_DISPLAY: as if unset.
	}
	pick := live
	if len(pick) > 1 {
		var top []mangoInstance
		for _, m := range live {
			if !mangoNested(m.pid) {
				top = append(top, m)
			}
		}
		pick = top
	}
	if len(pick) != 1 {
		var pids []string
		for _, m := range live {
			pids = append(pids, strconv.Itoa(m.pid))
		}
		return mangoInstance{}, "", fmt.Errorf("%d mango instances run (pids %s) and none is this session's; start DrawSplay from the one to use, or set MANGO_INSTANCE_SIGNATURE", len(live), strings.Join(pids, ", "))
	}
	m := pick[0]
	return m, mangoWaylandSocket(dir, m.pid), nil
}

// liveMangos lists the mango sockets in dir that answer, by pid.
func liveMangos(dir string) []mangoInstance {
	paths, _ := filepath.Glob(filepath.Join(dir, "mango-*.sock"))
	var live []mangoInstance
	for _, p := range paths {
		pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "mango-"), ".sock"))
		if err != nil || pid <= 0 || !ownSocket(p) || !mangoAnswers(p) {
			continue
		}
		live = append(live, mangoInstance{sock: p, pid: pid})
	}
	sort.Slice(live, func(i, j int) bool { return live[i].pid < live[j].pid })
	return live
}

// ownSocket: a socket of this user's, not a link.
func ownSocket(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// mangoAnswers reports whether a mango answers on sock.
func mangoAnswers(sock string) bool {
	reply, err := mangoCall(sock, "get version")
	if err != nil {
		return false
	}
	var v struct {
		Version string `json:"version"`
	}
	return json.Unmarshal(reply, &v) == nil && v.Version != ""
}

// mangoWaylandSocket names the Wayland socket in dir that process pid
// serves, or "".
func mangoWaylandSocket(dir string, pid int) string {
	paths, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
	sort.Strings(paths)
	for _, p := range paths {
		if strings.HasSuffix(p, ".lock") || !ownSocket(p) {
			continue
		}
		if got, err := mangoPeerPID(p); err == nil && got == pid {
			return filepath.Base(p)
		}
	}
	return ""
}

// unixListenerPID connects to a unix socket and returns the pid of the
// process that listens on it.
func unixListenerPID(path string) (int, error) {
	conn, err := net.DialTimeout("unix", path, mangoProbeTimeout)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred.Pid <= 0 {
		return 0, errors.New("no peer process")
	}
	return int(cred.Pid), nil
}

// procNestedInSession reports whether process pid started inside another
// graphical session (its environment names a display).
func procNestedInSession(pid int) bool {
	env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return false
	}
	for _, kv := range bytes.Split(env, []byte{0}) {
		if (bytes.HasPrefix(kv, []byte("WAYLAND_DISPLAY=")) || bytes.HasPrefix(kv, []byte("DISPLAY="))) &&
			len(kv) > bytes.IndexByte(kv, '=')+1 {
			return true
		}
	}
	return false
}
