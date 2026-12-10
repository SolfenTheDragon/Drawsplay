package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// securityLogTestEnv isolates the security log in a temp config directory
// and clears the throttle table so tests do not share state.
func securityLogTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	securityLogThrottled = map[string]time.Time{}
	t.Cleanup(func() { securityLogThrottled = map[string]time.Time{} })
}

func TestSecurityLogRoundTrip(t *testing.T) {
	securityLogTestEnv(t)
	logSecurityEvent("wifi.pairing.approved", map[string]any{"tablet": "Tab", "fingerprint": "aabbccddeeff"})
	logSecurityEvent("session.started", map[string]any{"transport": "wifi-session"})

	events := readSecurityEventsTail(securityLogTailLimit)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if events[0].Event != "wifi.pairing.approved" {
		t.Errorf("first event = %q", events[0].Event)
	}
	if got := events[0].Detail["tablet"]; got != "Tab" {
		t.Errorf("tablet = %v", got)
	}
	if events[1].Event != "session.started" || events[1].Detail["transport"] != "wifi-session" {
		t.Errorf("second event = %+v", events[1])
	}
	if events[0].Time.IsZero() {
		t.Error("event has no timestamp")
	}
}

func TestSecurityLogTailKeepsMostRecent(t *testing.T) {
	securityLogTestEnv(t)
	for i := range 5 {
		logSecurityEvent("event", map[string]any{"n": i})
	}
	events := readSecurityEventsTail(3)
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	// Oldest first: the last three of five are n=2, 3, 4.
	if events[0].Detail["n"] != float64(2) || events[2].Detail["n"] != float64(4) {
		t.Errorf("tail = %+v", events)
	}
}

func TestSecurityLogThrottlePerKey(t *testing.T) {
	securityLogTestEnv(t)
	logSecurityEventThrottled("loopback-refused-127.0.0.1", "listener.refused", nil)
	logSecurityEventThrottled("loopback-refused-127.0.0.1", "listener.refused", nil)
	logSecurityEventThrottled("loopback-refused-127.0.0.2", "listener.refused", nil)

	if events := readSecurityEventsTail(securityLogTailLimit); len(events) != 2 {
		t.Fatalf("got %d events, want 2 (one per key)", len(events))
	}
}

func TestSecurityLogRotationKeepsTail(t *testing.T) {
	securityLogTestEnv(t)
	// Fill past the rotation cap with whole events, then append one more:
	// the append rotates, keeping the most recent events as whole lines.
	var filler bytes.Buffer
	for i := range 5000 {
		line, err := json.Marshal(securityEvent{Event: "filler", Detail: map[string]any{"n": i}})
		if err != nil {
			t.Fatal(err)
		}
		filler.Write(line)
		filler.WriteByte('\n')
	}
	if filler.Len() < securityLogMaxBytes {
		t.Fatalf("filler is only %d bytes", filler.Len())
	}
	path, err := securityLogPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, filler.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	logSecurityEvent("after.rotation", nil)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > securityLogKeepBytes+4096 {
		t.Errorf("rotated file is %d bytes, want at most about %d", len(data), securityLogKeepBytes)
	}
	events := readSecurityEventsTail(securityLogTailLimit)
	if len(events) == 0 || events[len(events)-1].Event != "after.rotation" {
		t.Fatalf("last event after rotation = %+v", events[len(events)-1])
	}
	// Every retained line is a whole event: the cut kept line boundaries.
	for _, line := range bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n")) {
		var ev securityEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.Event == "" {
			t.Fatalf("torn line kept by rotation: %q", line)
		}
	}
}

func TestSecurityLogSkipsCorruptLines(t *testing.T) {
	securityLogTestEnv(t)
	path, err := securityLogPath()
	if err != nil {
		t.Fatal(err)
	}
	good, _ := json.Marshal(securityEvent{Event: "good"})
	content := strings.Join([]string{
		string(good),
		"",
		"not json at all",
		`{"event":""}`,
		`{"time":"2026-01-01T00:00:00Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	events := readSecurityEventsTail(securityLogTailLimit)
	if len(events) != 1 || events[0].Event != "good" {
		t.Fatalf("events = %+v, want only the good line", events)
	}
}

func TestSecurityLogDiagnosticsIncludesTail(t *testing.T) {
	securityLogTestEnv(t)
	logSecurityEvent("session.ended", map[string]any{"transport": "usb"})
	diag := currentHostDiagnostics(defaultSettings())
	found := false
	for _, ev := range diag.SecurityEvents {
		if ev.Event == "session.ended" {
			found = true
		}
	}
	if !found {
		t.Errorf("diagnostics security events = %+v", diag.SecurityEvents)
	}
}
