package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"drawsplay/host/internal/wifilan"
)

// pairTestTrust pairs a trust store in dir with pin, as a completed pairing
// would leave it.
func pairTestTrust(t *testing.T, dir string, pin [32]byte) {
	t.Helper()
	store, err := wifilan.OpenTrustStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Pair(pin, "Tab"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRevokePairedTabletRemovesPeer(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wifi-trust")
	pairTestTrust(t, dir, [32]byte{7, 7, 7})

	label, fingerprint, err := revokePairedTablet(dir)
	if err != nil {
		t.Fatal(err)
	}
	if label != "Tab" || fingerprint != "070707000000" {
		t.Fatalf("revoke returned %q / %q", label, fingerprint)
	}
	store, err := wifilan.OpenTrustStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, paired := store.Peer(); paired {
		t.Fatal("peer survived revocation")
	}
}

func TestRevokePairedTabletNeedsAPeer(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wifi-trust")
	if _, _, err := revokePairedTablet(dir); err == nil {
		t.Fatal("revoke with no peer must fail")
	}
}

func TestPairedWiFiControllerRevoke(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(wifiPairedInterfaceEnv, "lo")
	dir, err := wifiPairingTrustDir()
	if err != nil {
		t.Fatal(err)
	}
	pairTestTrust(t, dir, [32]byte{7, 7, 7})

	oldPairing := wifiPairing
	wifiPairing = nil
	t.Cleanup(func() { wifiPairing = oldPairing })

	c := &pairedWiFiController{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.init(ctx, nil)
	defer c.pause()

	label, fingerprint, ok := c.paired()
	if !ok || label != "Tab" || fingerprint != "070707000000" {
		t.Fatalf("paired = %q / %q / %v", label, fingerprint, ok)
	}

	label, fingerprint, err = c.revoke()
	if err != nil {
		t.Fatal(err)
	}
	if label != "Tab" || fingerprint != "070707000000" {
		t.Fatalf("revoke returned %q / %q", label, fingerprint)
	}
	store, err := wifilan.OpenTrustStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, paired := store.Peer(); paired {
		t.Fatal("peer survived the controller revoke")
	}
	store.Close()

	if _, _, ok := c.paired(); ok {
		t.Fatal("the runtime restarted with a revoked peer")
	}
	found := false
	for _, ev := range readSecurityEventsTail(securityLogTailLimit) {
		if ev.Event == "wifi.revoked" && ev.Detail["tablet"] == "Tab" {
			found = true
		}
	}
	if !found {
		t.Error("no wifi.revoked security event")
	}
}

func TestWiFiRevokeEndpoint(t *testing.T) {
	store := newTestStore(t)
	dir, err := wifiPairingTrustDir()
	if err != nil {
		t.Fatal(err)
	}
	pairTestTrust(t, dir, [32]byte{7, 7, 7})

	oldPairing, oldRuntime := wifiPairing, pairedWiFiRuntime
	wifiPairing = newWiFiPairingService(wifiPairingDeps{iface: func() string { return "lo" }})
	pairedWiFiRuntime = &pairedWiFiController{}
	t.Cleanup(func() {
		wifiPairing, pairedWiFiRuntime = oldPairing, oldRuntime
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pairedWiFiRuntime.init(ctx, nil)

	srv := httptest.NewServer(newWebUIHandler(store, func() {}, func() {}))
	defer srv.Close()
	token := testCSRFToken(t, srv.URL)

	res := protectedRequest(t, http.MethodPost, srv.URL, "/api/wifi/revoke", "{}", token)
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("revoke = %s, want 200", res.Status)
	}
	var view wifiPairingView
	if err := json.NewDecoder(res.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if view.Paired {
		t.Errorf("view still reports a paired tablet: %+v", view)
	}

	res = protectedRequest(t, http.MethodPost, srv.URL, "/api/wifi/revoke", "{}", token)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("second revoke = %s, want 409", res.Status)
	}

	found := false
	for _, ev := range readSecurityEventsTail(securityLogTailLimit) {
		if ev.Event == "wifi.revoked" {
			found = true
		}
	}
	if !found {
		t.Error("no wifi.revoked security event")
	}
}

func TestWiFiPairingWaitFinished(t *testing.T) {
	env := newPairingTestEnv(t)
	// Never started: finished immediately.
	env.svc.waitFinished(time.Second)

	if err := env.svc.Start(false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, env.svc, "waiting")
	// Still running in approval-less waiting: the timeout elapses.
	start := time.Now()
	env.svc.waitFinished(100 * time.Millisecond)
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("waitFinished returned while an attempt was running")
	}

	close(env.foundTablet)
	waitPhase(t, env.svc, "approval")
	if err := env.svc.Deny(); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, env.svc, "failed")
	// The attempt is finished: done was closed after the resume.
	env.svc.waitFinished(2 * time.Second)

	var denied, started bool
	for _, ev := range readSecurityEventsTail(securityLogTailLimit) {
		switch ev.Event {
		case "wifi.pairing.started":
			started = true
		case "wifi.pairing.denied":
			denied = true
		}
	}
	if !started || !denied {
		t.Errorf("pairing events: started=%v denied=%v", started, denied)
	}
}
