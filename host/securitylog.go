package main

// security-events.jsonl is the persistent record of security-relevant host
// events: Wi-Fi pairing and revocation, session start and stop, trust-store
// failures, update installs and refused loopback connections. The debug log
// is a bounded ring that rotates away within minutes and the in-memory event
// log (eventlog.go) is gone at restart; this file survives both. It lives in
// the user's config directory beside config.json, is created 0600, and
// rotates at a fixed size keeping the most recent events. GET
// /api/diagnostics serves its tail.
//
// An event names what happened ("wifi.pairing.approved"); detail carries the
// identifiers — tablet name, a 6-byte fingerprint prefix, transport, error
// text. Fingerprints are prefixes so the log identifies a peer without
// recording a full public key, and a pairing code is never written: the file
// sits in the user's own config directory, where a same-user attacker reads
// it anyway, so the log records who was approved, not what was typed.
//
// Appends are single O_APPEND writes under one mutex (a short write to an
// append-mode file is atomic on every platform DrawSplay supports); a failed
// append goes to the throttled debug log and is otherwise dropped, so
// recording an event never breaks the operation behind it. Events a
// misbehaving peer can trigger in bulk go through logSecurityEventThrottled,
// at most once per key per interval.

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	securityLogName      = "security-events.jsonl"
	securityLogMaxBytes  = 256 << 10
	securityLogKeepBytes = 96 << 10
	// securityLogTailLimit is how many events /api/diagnostics serves.
	securityLogTailLimit     = 50
	securityLogThrottleEvery = 60 * time.Second
)

// securityEvent is one JSON line of security-events.jsonl.
type securityEvent struct {
	Time   time.Time      `json:"time"`
	Event  string         `json:"event"`
	Detail map[string]any `json:"detail,omitempty"`
}

var (
	securityLogMu        sync.Mutex
	securityLogThrottled = map[string]time.Time{}
)

func securityLogPath() (string, error) {
	base, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, securityLogName), nil
}

// logSecurityEvent appends one event, rotating the file when it grows past
// securityLogMaxBytes.
func logSecurityEvent(event string, detail map[string]any) {
	securityLogMu.Lock()
	defer securityLogMu.Unlock()
	securityLogAppend(event, detail)
}

// logSecurityEventThrottled records at most one event per key per
// securityLogThrottleEvery, for events a flood of connections or failures
// would otherwise write without end (a refused loopback connection, say).
func logSecurityEventThrottled(key, event string, detail map[string]any) {
	now := time.Now()
	securityLogMu.Lock()
	if last, ok := securityLogThrottled[key]; ok && now.Sub(last) < securityLogThrottleEvery {
		securityLogMu.Unlock()
		return
	}
	if len(securityLogThrottled) > 256 {
		securityLogThrottled = map[string]time.Time{}
	}
	securityLogThrottled[key] = now
	securityLogMu.Unlock()
	logSecurityEvent(event, detail)
}

// securityLogAppend writes one event and rotates if the file outgrew the
// cap. Callers hold securityLogMu.
func securityLogAppend(event string, detail map[string]any) {
	line, err := json.Marshal(securityEvent{Time: time.Now().UTC(), Event: event, Detail: detail})
	if err != nil {
		throttledLog("security-log", "Security event %q was not recorded: %v", event, err)
		return
	}
	line = append(line, '\n')
	path, err := securityLogPath()
	if err != nil {
		throttledLog("security-log", "Security event %q was not recorded: %v", event, err)
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		throttledLog("security-log", "Security event %q was not recorded: %v", event, err)
		return
	}
	_, err = f.Write(line)
	var size int64
	if info, statErr := f.Stat(); statErr == nil {
		size = info.Size()
	}
	// Close before rotating: Windows refuses to rename over a file that is
	// still open, so rotating under the append handle never happens there.
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		throttledLog("security-log", "Security event %q was not recorded: %v", event, err)
		return
	}
	if size > securityLogMaxBytes {
		rotateSecurityLog(path)
	}
}

// rotateSecurityLog rewrites the file keeping its most recent events.
// Callers hold securityLogMu.
func rotateSecurityLog(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	keep := data
	if len(keep) > securityLogKeepBytes {
		// Cut at a line boundary so the tail never starts mid-event.
		keep = keep[len(keep)-securityLogKeepBytes:]
		if i := bytes.IndexByte(keep, '\n'); i >= 0 {
			keep = keep[i+1:]
		}
	}
	if err := writeFileAtomic(path, keep, 0o600); err != nil {
		log.Printf("Security event log did not rotate: %v", err)
	}
}

// readSecurityEventsTail returns the most recent events, oldest first. A
// torn or corrupt line is skipped; the file is bounded, so it is read whole.
func readSecurityEventsTail(limit int) []securityEvent {
	path, err := securityLogPath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	events := make([]securityEvent, 0, len(lines))
	for _, line := range lines {
		var ev securityEvent
		if json.Unmarshal(line, &ev) == nil && ev.Event != "" {
			events = append(events, ev)
		}
	}
	return events
}
