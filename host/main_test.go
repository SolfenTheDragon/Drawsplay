package main

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// The web UI re-runs the dependency checks (adb, ffmpeg, xrandr...) in
	// the background after a change; in tests that would outlive the test
	// and race the ones stubbing those tools.
	runBackgroundPreflight = func(settings) {}
	runPreflightNow = func(settings) {}
	// Tests must not find the developer's own compositor: mango is found by
	// scanning the runtime directory, which then changes the environment.
	if dir, err := os.MkdirTemp("", "ds-runtime"); err == nil {
		os.Setenv("XDG_RUNTIME_DIR", dir)
		os.Unsetenv("MANGO_INSTANCE_SIGNATURE")
		code := m.Run()
		os.RemoveAll(dir)
		os.Exit(code)
	}
	os.Exit(m.Run())
}
