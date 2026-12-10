package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type webUIAPI struct {
	store     *settingsStore
	csrfToken string
	stop      func()
	exit      func()
}

// webUIContentSecurityPolicy confines the settings page to its own embedded
// script and stylesheet: no inline script, no foreign origins, no framing.
// Script-driven style properties (element.style.x) stay allowed; inline
// style attributes and javascript: URLs do not.
const webUIContentSecurityPolicy = "default-src 'self'; img-src 'self' data:; " +
	"object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// newWebUIHandler builds the web UI routes (separate from runWebUI so tests
// can drive the handler with httptest). stop is invoked, shortly after the
// response is written, by POST /api/stop. exit ends the whole host process
// gracefully, for an update to restart it.
func newWebUIHandler(store *settingsStore, stop, exit func()) http.Handler {
	mux := http.NewServeMux()
	csrfToken := newCSRFToken()

	static, err := fs.Sub(webuiFS, "webui")
	if err != nil {
		panic(err) // embedded tree is fixed at build time
	}
	mux.Handle("/", http.FileServer(http.FS(static)))

	api := webUIAPI{store: store, csrfToken: csrfToken, stop: stop, exit: exit}
	api.register(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS rebinding: a hostile page can point its own name at 127.0.0.1
		// and then read this API as same-origin. Its requests still carry its
		// own name in Host, so only loopback names are served.
		if !localHostHeader(r.Host) {
			httpError(w, http.StatusMisdirectedRequest, "this settings page only answers requests addressed to localhost")
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", webUIContentSecurityPolicy)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	})
}

func (api webUIAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("/api/csrf", getOnly(api.handleCSRF))
	mux.HandleFunc("/api/settings", api.handleSettings)
	mux.HandleFunc("/api/status", getOnly(api.handleStatus))
	mux.HandleFunc("/api/focus-events", getOnly(handleFocusEvents))
	mux.HandleFunc("/api/setup-check", getOnly(api.handleSetupCheck))
	mux.HandleFunc("/api/setup/remediate", securePost(api.csrfToken, api.handleSetupRemediate))
	mux.HandleFunc("/api/diagnostics", getOnly(api.handleDiagnostics))
	mux.HandleFunc("/api/calibration", api.handleCalibration)
	mux.HandleFunc("/api/logs", getOnly(api.handleLogs))
	mux.HandleFunc("/api/autostart", securePost(api.csrfToken, api.handleAutostart))
	mux.HandleFunc("/api/stop", securePost(api.csrfToken, api.handleStop))
	mux.HandleFunc("/api/tablet/clear-display-mode", securePost(api.csrfToken, api.handleClearDisplayMode))
	mux.HandleFunc("/api/tablet/switch-aoa", securePost(api.csrfToken, api.handleSwitchAOA))
	mux.HandleFunc("/api/session/input-lock", securePost(api.csrfToken, api.handleSessionInputLock))
	mux.HandleFunc("/api/session/disconnect", securePost(api.csrfToken, api.handleSessionDisconnect))
	mux.HandleFunc("/api/wifi/pairing", getOnly(api.handleWiFiPairing))
	mux.HandleFunc("/api/wifi/pairing/start", securePost(api.csrfToken, api.handleWiFiPairStart))
	mux.HandleFunc("/api/wifi/pairing/approve", securePost(api.csrfToken, api.handleWiFiPairApprove))
	mux.HandleFunc("/api/wifi/pairing/deny", securePost(api.csrfToken, api.handleWiFiPairDeny))
	mux.HandleFunc("/api/wifi/pairing/cancel", securePost(api.csrfToken, api.handleWiFiPairCancel))
	mux.HandleFunc("/api/wifi/revoke", securePost(api.csrfToken, api.handleWiFiRevoke))
	mux.HandleFunc("/api/desktop/disconnect", securePost(api.csrfToken, api.handleDesktopDisconnect))
	mux.HandleFunc("/api/session/reconnect-video", securePost(api.csrfToken, api.handleSessionReconnectVideo))
	mux.HandleFunc("/api/update", getOnly(api.handleUpdate))
	mux.HandleFunc("/api/update/check", securePost(api.csrfToken, api.handleUpdateCheck))
	mux.HandleFunc("/api/update/install", securePost(api.csrfToken, api.handleUpdateInstall))
}

func (api webUIAPI) handleUpdate(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, hostUpdater.status(api.store.get().UpdateCheck))
}

func (api webUIAPI) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	hostUpdater.checkNow(r.Context())
	writeJSON(w, hostUpdater.status(api.store.get().UpdateCheck))
}

func (api webUIAPI) handleUpdateInstall(w http.ResponseWriter, _ *http.Request) {
	if err := hostUpdater.startInstall(api.exit); err != nil {
		httpError(w, http.StatusConflict, "%v", err)
		return
	}
	log.Printf("Update install requested via web UI")
	writeJSON(w, hostUpdater.status(api.store.get().UpdateCheck))
}

func (api webUIAPI) handleCSRF(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"token": api.csrfToken})
}

func (api webUIAPI) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, api.store.get())
	case http.MethodPut, http.MethodPost:
		if !requireCSRF(w, r, api.csrfToken) {
			return
		}
		var patch json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&patch); err != nil {
			httpError(w, http.StatusBadRequest, "invalid JSON: %v", err)
			return
		}
		var decodeErr error
		old, s, err := api.store.modify(func(next *settings) error {
			decodeErr = json.Unmarshal(patch, next)
			return decodeErr
		})
		if decodeErr != nil {
			httpError(w, http.StatusBadRequest, "invalid JSON: %v", decodeErr)
			return
		}
		if err != nil {
			httpError(w, http.StatusUnprocessableEntity, "%v", err)
			return
		}
		applyPairedWiFiSettings(api.store, old, s)
		fps := 0
		if old.FPS != s.FPS {
			fps = s.FPS
		}
		modeW, modeH := 0, 0
		if old.Width != s.Width || old.Height != s.Height {
			modeW, modeH = s.Width, s.Height
		} else if t := activeTarget(); t != nil && fps > 0 {
			// Only the rate changed: keep the session's current size.
			modeW, modeH = t.Width, t.Height
		}
		if modeW > 0 && modeH > 0 {
			publishModeChange(modeW, modeH, fps)
		}
		restarted := false
		if videoSettingsChanged(old, s) {
			restarted = restartActiveVideoSession()
		}
		inputRestarted := false
		if old.TouchEnabled != s.TouchEnabled ||
			old.PenEnabled != s.PenEnabled ||
			old.TouchGestures != s.TouchGestures ||
			old.KeepAliveOnBackground != s.KeepAliveOnBackground ||
			old.PenPrediction != s.PenPrediction ||
			old.PenInkPreview != s.PenInkPreview ||
			old.VideoScaling != s.VideoScaling {
			inputRestarted = restartActiveInputSessions()
		}
		if old.FFmpeg != s.FFmpeg || old.ADB != s.ADB || old.AllowToolAutoInstall != s.AllowToolAutoInstall {
			runBackgroundPreflight(s)
		}
		log.Printf("Settings updated via web UI: fps=%d bitrate=%s %dx%d touch=%v pen=%v keyboard=%v keepAliveOnBackground=%v videoScaling=%s preferredADBSerial=%q requirePreferredADB=%v autoLaunchAndroidApp=%v zeroCopyCapture=%v temporalLayering=%v allowToolAutoInstall=%v noDriverInstall=%v (videoRestarted=%v inputRestarted=%v)",
			s.FPS, s.Bitrate, s.Width, s.Height, s.TouchEnabled, s.PenEnabled,
			s.KeyboardEnabled, s.KeepAliveOnBackground, s.VideoScaling, s.PreferredADBSerial, s.RequirePreferredADB, s.AutoLaunchAndroidApp, s.ZeroCopyCapture, s.TemporalLayering, s.AllowToolAutoInstall,
			s.NoDriverInstall, restarted, inputRestarted)
		writeJSON(w, map[string]any{
			"ok":             true,
			"restarted":      restarted,
			"inputRestarted": inputRestarted,
			"settings":       s,
		})
	default:
		w.Header().Set("Allow", "GET, PUT")
		httpError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func videoSettingsChanged(old, next settings) bool {
	return old.FFmpeg != next.FFmpeg ||
		old.FPS != next.FPS ||
		old.Bitrate != next.Bitrate ||
		old.Width != next.Width ||
		old.Height != next.Height ||
		old.ZeroCopyCapture != next.ZeroCopyCapture ||
		old.TemporalLayering != next.TemporalLayering ||
		old.IdleCaptureGate != next.IdleCaptureGate ||
		old.X11HighRateCapture != next.X11HighRateCapture ||
		old.NativeMediaHelper != next.NativeMediaHelper ||
		// The display is made again, on the port or as a virtual output.
		old.KDESpareHDMIPort != next.KDESpareHDMIPort
}

func (api webUIAPI) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, currentHostStatus(api.store.get()))
}

// handleDesktopDisconnect ends the PC client session served by dd-host.
func (api webUIAPI) handleDesktopDisconnect(w http.ResponseWriter, _ *http.Request) {
	if err := requestDesktopDisconnect(desktopHostDir(), time.Now()); err != nil {
		if errors.Is(err, errNoDesktopSession) {
			httpError(w, http.StatusConflict, "%v", err)
			return
		}
		httpError(w, http.StatusInternalServerError, "could not send the disconnect request: %v", err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (api webUIAPI) handleSetupCheck(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, currentSetupChecklist(api.store.get()))
}

func (api webUIAPI) handleSetupRemediate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid JSON: %v", err)
		return
	}
	cfg := api.store.get()
	switch strings.TrimSpace(req.Action) {
	case "", "restart-adb":
		// Re-check setup answers with fresh results, so wait for the checks.
		// With the adb tunnel on they also (re)start adb, once.
		runPreflightNow(cfg)
		if cfg.ADBTunnelEnabled {
			if warning := operationalWarning("adb-preflight"); warning != "" {
				httpError(w, http.StatusUnprocessableEntity, "adb restart failed: %s", warning)
				return
			}
		}
		if x11SessionActive() {
			refreshX11VkmsWarning()
		}
		video := currentVideoStatus()
		videoRestarted := false
		if shouldRestartX11AfterSetupRepair(x11SessionActive(), video, x11VirtualDisplayReady()) {
			videoRestarted = restartActiveVideoSession()
		}
		writeJSON(w, map[string]any{
			"ok":             true,
			"action":         "restart-adb",
			"videoRestarted": videoRestarted,
			"setup":          currentSetupChecklist(api.store.get()),
		})
	default:
		res, err := runSetupFix(strings.TrimSpace(req.Action), cfg)
		switch {
		case errors.Is(err, errUnknownSetupFix):
			httpError(w, http.StatusUnprocessableEntity, "unknown setup action: %s", req.Action)
			return
		case errors.Is(err, errPasswordPromptDismissed):
			httpError(w, http.StatusConflict, "nothing was changed: the password prompt was dismissed")
			return
		case err != nil:
			httpError(w, http.StatusUnprocessableEntity, "%v", err)
			return
		}
		writeJSON(w, map[string]any{
			"ok":             true,
			"action":         req.Action,
			"message":        res.Message,
			"videoRestarted": res.VideoRestarted,
			"setup":          currentSetupChecklist(api.store.get()),
		})
	}
}

func shouldRestartX11AfterSetupRepair(x11Session bool, video videoStatusInfo, virtualOutputReady bool) bool {
	return x11Session && video.Streaming && video.DisplayMode == "mirror" && virtualOutputReady
}

func (api webUIAPI) handleDiagnostics(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, currentHostDiagnostics(api.store.get()))
}

func (api webUIAPI) handleCalibration(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		device := strings.TrimSpace(r.URL.Query().Get("device"))
		if device == "" {
			device = activeInputDevice()
		}
		writeJSON(w, map[string]any{
			"device":      device,
			"calibration": calibrationForDevice(device),
		})
	case http.MethodPut, http.MethodPost:
		if !requireCSRF(w, r, api.csrfToken) {
			return
		}
		var req struct {
			Device      string            `json:"device"`
			Calibration deviceCalibration `json:"calibration"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8*1024)).Decode(&req); err != nil {
			httpError(w, http.StatusBadRequest, "invalid JSON: %v", err)
			return
		}
		if err := setCalibrationForDevice(req.Device, req.Calibration); err != nil {
			httpError(w, http.StatusUnprocessableEntity, "%v", err)
			return
		}
		writeJSON(w, map[string]any{
			"ok":          true,
			"device":      strings.TrimSpace(req.Device),
			"calibration": calibrationForDevice(req.Device),
		})
	default:
		w.Header().Set("Allow", "GET, PUT")
		httpError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (api webUIAPI) handleLogs(w http.ResponseWriter, r *http.Request) {
	since := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			httpError(w, http.StatusBadRequest, "invalid since parameter")
			return
		}
		since = parsed
	}
	lines, next := currentDebugLogs(since)
	writeJSON(w, map[string]any{
		"lines": lines,
		"next":  next,
	})
}

func (api webUIAPI) handleAutostart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid JSON: %v", err)
		return
	}
	var err error
	if req.Enabled {
		err = installAutostart()
	} else {
		err = uninstallAutostart()
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "autostart": req.Enabled})
}

func (api webUIAPI) handleStop(w http.ResponseWriter, _ *http.Request) {
	log.Printf("Shutdown requested via web UI")
	writeJSON(w, map[string]any{"ok": true})
	// Let the response flush before tearing the server down.
	go func() {
		time.Sleep(200 * time.Millisecond)
		api.stop()
	}()
}

func (api webUIAPI) handleClearDisplayMode(w http.ResponseWriter, _ *http.Request) {
	if !publishModePreferenceClear() {
		httpError(w, http.StatusConflict, "no connected client session")
		return
	}
	log.Printf("Requested client display-preference clear via web UI")
	writeJSON(w, map[string]any{"ok": true})
}

func (api webUIAPI) handleSwitchAOA(w http.ResponseWriter, _ *http.Request) {
	if !api.store.get().AOAEnabled {
		httpError(w, http.StatusConflict, "USB accessory transport is disabled in settings")
		return
	}
	if st := currentAOAStatus().State; st == "linked" || st == "waiting-app" {
		httpError(w, http.StatusConflict, "tablet is already in accessory mode")
		return
	}
	requestAOASwitch()
	log.Printf("Requested switch of the tablet to accessory mode via web UI")
	writeJSON(w, map[string]any{"ok": true})
}

func (api webUIAPI) handleSessionInputLock(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Locked bool `json:"locked"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid JSON: %v", err)
		return
	}
	setSessionInputLocked(req.Locked)
	writeJSON(w, map[string]any{"ok": true, "inputLocked": req.Locked})
}

func (api webUIAPI) handleSessionDisconnect(w http.ResponseWriter, _ *http.Request) {
	videoRestarted := restartActiveVideoSession()
	inputRestarted := restartActiveInputSessions()
	writeJSON(w, map[string]any{
		"ok":             true,
		"videoRestarted": videoRestarted,
		"inputRestarted": inputRestarted,
	})
}

func (api webUIAPI) handleSessionReconnectVideo(w http.ResponseWriter, _ *http.Request) {
	videoRestarted := restartActiveVideoSession()
	writeJSON(w, map[string]any{
		"ok":             true,
		"videoRestarted": videoRestarted,
	})
}
