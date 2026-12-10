//go:build linux

package main

import "errors"

// Never touch the real DRM connectors or drm.edid_firmware, load vkms, or run sudo/pkexec from
// tests: an unstubbed run once forced the developer's HDMI port on, and loading
// vkms has crashed X (vkms_prepare_fb on Linux 7.0 OEM). Tests that exercise
// the spare-connector path point sysfsDRMDir at a temporary tree themselves.
func init() {
	sysfsDRMDir = "/nonexistent/drawsplay-test-drm"
	edidFirmwareParamPath = "/nonexistent/drawsplay-test-edid_firmware"
	kwinEDIDFirmwareDir = "/nonexistent/drawsplay-test-firmware"
	kwinRootWithoutPrompt = func() bool { return false }
	kwinInPlugdev = func() bool { return false }
	edidParamDirectWrite = func(string, []byte) error {
		return errors.New("writing drm.edid_firmware is disabled in tests")
	}
	// Nor find the developer's own desktop session: it would rewrite the
	// tests' environment (session_probe_linux.go).
	logindUserSessions = func() ([]logindSession, error) { return nil, errors.New("no logind in tests") }
	x11SocketDir = "/nonexistent/drawsplay-test-x11-unix"
	// Pipelines keep their usual shape unless a test says otherwise.
	vaUploadProbeFn = func() bool { return false }
	vaUploadCopyNeeded = func() bool { return false }
	vkmsLoadPrivileged = func(bool) error { return errors.New("loading vkms is disabled in tests") }
	vkmsUnloadFn = func() error { return errors.New("unloading vkms is disabled in tests") }
	runDisplayHelperFn = func(bool, ...string) (string, error) {
		return "", errors.New("running the display helper is disabled in tests")
	}
	forceConnectorPrivileged = func(string, string, bool) error {
		return errors.New("forcing connectors is disabled in tests")
	}
}
