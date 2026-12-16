//go:build linux

package main

import (
	"errors"
	"strings"
	"testing"
)

func withTouchMapping(t *testing.T, n *touchMappingNote, device bool) {
	t.Helper()
	prevNote, prevDev := lastTouchMapping.Load(), touchDevicePresent.Load()
	lastTouchMapping.Store(n)
	touchDevicePresent.Store(device)
	t.Cleanup(func() {
		lastTouchMapping.Store(prevNote)
		touchDevicePresent.Store(prevDev)
	})
}

func TestTouchSetupItemFitsTheCompositor(t *testing.T) {
	cfg := defaultSettings()
	mangoErr := mangoRuleMissing(mangoPenDevice, mangoTouchDevice)
	for _, c := range []struct {
		name      string
		note      *touchMappingNote
		device    bool
		gestures  bool
		shown, ok bool
		fix       string
		label     string
	}{
		{"no session", nil, true, true, false, false, "", ""},
		{"no touch device", &touchMappingNote{"mango", "Drawsplay", mangoErr}, false, true, false, false, "", ""},
		{"gestures off", &touchMappingNote{"mango", "Drawsplay", mangoErr}, true, false, false, false, "", ""},
		{"mapped", &touchMappingNote{"sway", "HEADLESS-1", nil}, true, true, true, true, "", ""},
		{"mango", &touchMappingNote{"mango", "Drawsplay", mangoErr}, true, true, true, false, setupFixTouchMapping, "Add mango device rules"},
		{"sway", &touchMappingNote{"sway", "HEADLESS-1", errors.New("sway: no such input")}, true, true, true, false, setupFixTouchMapping, "Map touch again"},
		{"no mapping", &touchMappingNote{"Cinnamon", "DP-2", errors.New("Cinnamon has no touchscreen mapping")}, true, true, true, false, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			withTouchMapping(t, c.note, c.device)
			cfg.TouchGestures = c.gestures
			item, shown := touchSetupItem(cfg)
			if shown != c.shown || item.OK != c.ok || item.Fix != c.fix || item.FixLabel != c.label {
				t.Fatalf("item = %+v, shown %v", item, shown)
			}
			if shown && !c.ok && item.Detail != c.note.Err.Error() {
				t.Fatalf("detail = %q", item.Detail)
			}
		})
	}
}

func TestTouchMappingFixRepairsTheCompositorItRanOn(t *testing.T) {
	var added []string
	restarted := 0
	restarts := true
	prevSock, prevAdd, prevRestart := touchFixMangoSocket, touchFixAddRules, touchFixRestartVideo
	touchFixMangoSocket = func() string { return "/run/user/1000/mango-1.sock" }
	touchFixAddRules = func(sock string) (string, error) { added = append(added, sock); return "Added.", nil }
	touchFixRestartVideo = func() bool { restarted++; return restarts }
	t.Cleanup(func() { touchFixMangoSocket, touchFixAddRules, touchFixRestartVideo = prevSock, prevAdd, prevRestart })

	withTouchMapping(t, nil, true)
	if _, err := runTouchMappingFix(); err == nil {
		t.Fatal("the fix ran without a session")
	}

	withTouchMapping(t, &touchMappingNote{"mango", "Drawsplay", errors.New("x")}, true)
	msg, err := runTouchMappingFix()
	if err != nil || len(added) != 1 || restarted != 1 || !strings.Contains(msg, "Added.") || !strings.Contains(msg, "Video restarted") {
		t.Fatalf("mango fix = %q, %v; added %q, restarted %d", msg, err, added, restarted)
	}

	// The others map at runtime: only the restart.
	added, restarted, restarts = nil, 0, false
	withTouchMapping(t, &touchMappingNote{"Hyprland", "Drawsplay", errors.New("x")}, true)
	msg, err = runTouchMappingFix()
	if err != nil || len(added) != 0 || restarted != 1 || !strings.Contains(msg, "Reconnect") {
		t.Fatalf("Hyprland fix = %q, %v; added %q, restarted %d", msg, err, added, restarted)
	}

	// A failed edit stops before the restart.
	restarted = 0
	touchFixAddRules = func(string) (string, error) { return "", errors.New("read-only") }
	withTouchMapping(t, &touchMappingNote{"mango", "Drawsplay", errors.New("x")}, true)
	if _, err := runTouchMappingFix(); err == nil || restarted != 0 {
		t.Fatalf("failed edit: %v, restarted %d", err, restarted)
	}
}
