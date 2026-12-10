package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"drawsplay/host/internal/wifilan"
)

const (
	// wifiPairedInterfaceEnv names the explicit, directly connected LAN
	// interface for paired Wi-Fi sessions; there is no automatic selection.
	wifiPairedInterfaceEnv = "DRAWSPLAY_WIFI_INTERFACE"
	// wifiTrustDirName is created by `wifi-pair`, never by this startup path.
	wifiTrustDirName = "wifi-trust"
)

// pairedWiFiHandle is a running paired Wi-Fi runtime.
type pairedWiFiHandle struct {
	Label       string
	Fingerprint string
	stop        func()
}

// wifiFingerprintPrefix is the hex form of the first six bytes of a paired
// tablet's SPKI: the fingerprint shown during pairing approval and in the
// security log. It identifies a peer without recording a full public key.
func wifiFingerprintPrefix(pin [32]byte) string {
	return fmt.Sprintf("%x", pin[:6])
}

// startPairedWiFiRuntime starts paired Wi-Fi discovery and sessions. It returns
// nil and does nothing unless the feature flag is on, the setting is on (when a
// settings store is supplied), an interface is named and a pairing already
// exists; USB is never affected. stop releases the trust-store lock before
// returning so pairing can take it.
func startPairedWiFiRuntime(parent context.Context, store *settingsStore) *pairedWiFiHandle {
	if !wifiFeatureEnabled() {
		return nil
	}
	if store != nil && !store.get().PairedWiFiEnabled {
		return nil
	}
	iface := wifiPairedIface(store)
	if iface == "" {
		return nil
	}
	dir, err := wifiPairingTrustDir()
	if err != nil {
		return nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	trust, err := wifilan.OpenTrustStore(dir)
	if err != nil {
		log.Printf("Paired Wi-Fi disabled: cannot open trust store: %v", err)
		logSecurityEvent("trust.store.unreadable", map[string]any{"error": err.Error()})
		return nil
	}
	peer, paired := trust.Peer()
	if !paired {
		trust.Close()
		return nil
	}
	fingerprint := wifiFingerprintPrefix(peer)
	ctx, cancel := context.WithCancel(parent)
	inputs, videos := newWiFiConnListener(), newWiFiConnListener()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			inputs.Close()
			videos.Close()
			trust.Close()
		})
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	go runInputListener(ctx, inputs, store, transportWiFiPaired)
	go runVideoListenerAt(ctx, store, "wifi-session", transportWiFiPaired, func(string) (net.Listener, error) { return videos, nil })
	manager := &wifiSessionManager{
		enabled: true, retryDelay: 3 * time.Second, inputs: inputs, videos: videos,
		label: trust.Label(), fingerprint: fingerprint,
		owner: hostSessionOwnership.currentTransport,
		browse: func(ctx context.Context, found func(wifilan.Candidate)) error {
			return wifilan.Browse(ctx, iface, skipPairingCandidates(found), func(err error) { throttledLog("wifi-reject", "Wi-Fi discovery ignored an advertisement: %v", err) })
		},
		establish: func(ctx context.Context, c wifilan.Candidate) (net.Conn, net.Conn, error) {
			return establishPairedWiFi(ctx, iface, trust, c)
		},
	}
	go manager.run(ctx)
	log.Printf("Paired Wi-Fi enabled on interface %q", iface)
	return &pairedWiFiHandle{Label: trust.Label(), Fingerprint: fingerprint, stop: stop}
}

// pairedWiFiController owns the runtime so settings changes and pairing can
// stop and restart it without restarting the host.
type pairedWiFiController struct {
	mu      sync.Mutex
	ctx     context.Context
	store   *settingsStore
	runtime *pairedWiFiHandle
}

var pairedWiFiRuntime = &pairedWiFiController{}

func (c *pairedWiFiController) init(ctx context.Context, store *settingsStore) {
	c.mu.Lock()
	c.ctx, c.store = ctx, store
	c.mu.Unlock()
	c.reconcile()
}

func (c *pairedWiFiController) stopLocked() {
	if c.runtime != nil {
		c.runtime.stop()
		c.runtime = nil
	}
}

func (c *pairedWiFiController) pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
}

// reconcile makes the running runtime match the current settings.
func (c *pairedWiFiController) reconcile() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
	if c.ctx == nil || c.ctx.Err() != nil {
		return
	}
	c.runtime = startPairedWiFiRuntime(c.ctx, c.store)
}

// paired reports the paired tablet's name and fingerprint while the runtime
// is running.
func (c *pairedWiFiController) paired() (label, fingerprint string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runtime == nil {
		return "", "", false
	}
	return c.runtime.Label, c.runtime.Fingerprint, true
}

// revoke forgets the paired tablet: it stops any pairing attempt in flight,
// stops the runtime (releasing the trust-store lock), removes the peer from
// the trust store and restarts the runtime, so the revoked tablet's session
// ends and discovery stops. Everything between stopping and restarting happens
// under one lock, so a pairing attempt resuming meanwhile finds no peer and
// starts nothing. label and fingerprint identify what was revoked.
func (c *pairedWiFiController) revoke() (label, fingerprint string, err error) {
	if wifiPairing != nil {
		wifiPairing.Cancel()
		wifiPairing.waitFinished(10 * time.Second)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
	dir, dirErr := wifiPairingTrustDir()
	if dirErr != nil {
		return "", "", dirErr
	}
	label, fingerprint, err = revokePairedTablet(dir)
	if c.ctx != nil && c.ctx.Err() == nil {
		c.runtime = startPairedWiFiRuntime(c.ctx, c.store)
	}
	if err != nil {
		return label, fingerprint, err
	}
	logSecurityEvent("wifi.revoked", map[string]any{"tablet": label, "fingerprint": fingerprint})
	return label, fingerprint, nil
}

// revokePairedTablet removes the peer from the trust store in dir, returning
// the revoked tablet's name and fingerprint prefix.
func revokePairedTablet(dir string) (label, fingerprint string, err error) {
	store, err := wifilan.OpenTrustStore(dir)
	if err != nil {
		return "", "", err
	}
	defer store.Close()
	peer, paired := store.Peer()
	if !paired {
		return "", "", errors.New("no tablet is paired")
	}
	label = store.Label()
	if err := store.Revoke(); err != nil {
		return "", "", err
	}
	return label, wifiFingerprintPrefix(peer), nil
}

// skipPairingCandidates drops tablets whose Wi-Fi connect panel is open: their
// control port is waiting for enrollment, not a paired session.
func skipPairingCandidates(found func(wifilan.Candidate)) func(wifilan.Candidate) {
	return func(c wifilan.Candidate) {
		if !c.Pairing {
			found(c)
		}
	}
}
