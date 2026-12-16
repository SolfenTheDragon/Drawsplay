//go:build linux

package main

// The setup checklist's multi-touch item: fingers are a multi-touch screen
// only where the compositor maps the Drawsplay Touch device to the session's
// display (inject_touch_linux.go). Its fix depends on the compositor the
// session runs on: mango maps devices only through device rules in its
// configuration, so the fix adds them there and reloads it; the others are
// mapped at runtime (sway, Hyprland, KWin, gsettings), so the fix maps again.
// Either way the video restarts, which maps the tablet anew.

import (
	"errors"
	"fmt"
	"strings"
)

// touchSetupItem is the checklist's multi-touch item, when a session tried
// to map the touch device and gestures are on.
func touchSetupItem(cfg settings) (setupCheckItem, bool) {
	n := lastTouchMapping.Load()
	if n == nil || !cfg.TouchGestures || !touchDevicePresent.Load() {
		return setupCheckItem{}, false
	}
	item := setupCheckItem{Key: "linux-touch-mapping", Label: "Multi-touch gestures", OK: n.Err == nil}
	if item.OK {
		item.Detail = fmt.Sprintf("Fingers are a multi-touch screen on %s (%s)", n.Output, n.Label)
		return item, true
	}
	item.Detail = n.Err.Error()
	switch {
	case n.Label == "mango":
		item.Fix, item.FixLabel = setupFixTouchMapping, "Add mango device rules"
		item.Action = "Adds DrawSplay's pen and touch device rules to mango's configuration and reloads it, as Super+R does, then restarts the video so the tablet uses them."
	case strings.Contains(n.Err.Error(), "has no touchscreen mapping"):
		item.Action = "This desktop cannot map a touchscreen to a display, so fingers act as a single pen contact."
	default:
		item.Fix, item.FixLabel = setupFixTouchMapping, "Map touch again"
		item.Action = fmt.Sprintf("Asks %s again to map DrawSplay's touch device to %s, restarting the video.", n.Label, n.Output)
	}
	return item, true
}

// Test hooks.
var (
	touchFixMangoSocket  = mangoSocket
	touchFixAddRules     = mangoAddDeviceRules
	touchFixRestartVideo = restartActiveVideoSession
)

// runTouchMappingFix repairs the touch mapping for the compositor the last
// mapping attempt ran on, then restarts the video to map the tablet again.
func runTouchMappingFix() (string, error) {
	n := lastTouchMapping.Load()
	if n == nil {
		return "", errors.New("no tablet session is running; connect the tablet first")
	}
	var msg string
	if n.Label == "mango" {
		sock := touchFixMangoSocket()
		if sock == "" {
			return "", errors.New("mango's IPC socket was not found")
		}
		m, err := touchFixAddRules(sock)
		if err != nil {
			return "", err
		}
		msg = m + " "
	}
	if !touchFixRestartVideo() {
		return msg + "Reconnect the tablet to map touch again.", nil
	}
	return msg + "Video restarted to map touch again.", nil
}
