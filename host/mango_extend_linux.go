//go:build linux

package main

// mango extended display (see wl_extend_linux.go): a headless output made
// with mango's create_virtual_output dispatch, set up with
// wlr-output-management (wlr_output_mgmt_linux.go), and recorded with
// wlr-screencopy.
//
// mango's IPC socket (mango_instance_linux.go finds it) takes one command per line
// and answers with one line of JSON. It can make and destroy headless outputs
// but not set their mode, hence wlr-output-management. Its only way to
// change a device rule at runtime, setoption, also reruns the configuration's
// exec lines, so the host never uses it: the Drawsplay Pen and Touch follow
// the output only through device rules in the user's configuration. The
// setup checklist's fix (touch_mapping_fix_linux.go) adds them there when
// the user asks, and reloads the configuration as Super+R does
// (mangoAddDeviceRules).
//
// mango's device list leaves tablets and touchscreens out, so MapTablet
// finds the pen's rule by trying it: the pen hovers at the middle of the
// tablet and mango's cursor shows where it went. Without the rule mango
// spreads the pen over the whole layout, and the injector aims at the
// output within it (SpansDesktop). A touchscreen cannot be tried without
// touching something, and without a rule mango maps it to the focused
// display, so fingers use the touch device only when the pen's rule works
// and the configuration has the touch rule too (mangoConfigHasRule).

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// mangoOutputName names the headless output, so the next host process
	// finds one this one left behind.
	mangoOutputName = "Drawsplay"
	mangoIPCTimeout = 3 * time.Second
	// mangoPenDevice and mangoTouchDevice are the injector's device names
	// (inject_linux.go, inject_touch_linux.go), as mango's device rules
	// match them.
	mangoPenDevice   = "Drawsplay Pen"
	mangoTouchDevice = "Drawsplay Touch"
)

// Test hooks.
var (
	mangoDialWayland = dialWayland
	// mangoCreateWait bounds the wait for a new output to show up.
	mangoCreateWait = 2 * time.Second
)

// mangoCall sends one command and returns the reply's line.
func mangoCall(sock, cmd string) ([]byte, error) {
	if strings.ContainsAny(cmd, "\n\x00") {
		return nil, errors.New("mango: a command is one line")
	}
	conn, err := net.DialTimeout("unix", sock, mangoIPCTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(mangoIPCTimeout))
	if _, err := conn.Write([]byte(cmd + "\n")); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 16<<20)).ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("mango: %w", err)
	}
	return line, nil
}

// mangoDispatch runs a dispatch function. mango reports success once it
// found the function, whatever the function then did.
func mangoDispatch(sock string, args ...string) error {
	reply, err := mangoCall(sock, "dispatch "+strings.Join(args, ","))
	if err != nil {
		return err
	}
	var r struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(reply, &r); err != nil {
		return fmt.Errorf("mango: %w", err)
	}
	if !r.Success {
		if r.Error == "" {
			r.Error = strings.TrimSpace(string(reply))
		}
		return fmt.Errorf("mango: %s", r.Error)
	}
	return nil
}

// mangoHeadVirtual: a headless output, which the host never falls back to.
func mangoHeadVirtual(h wlrHeadState) bool {
	return h.Name == mangoOutputName || strings.HasPrefix(h.Name, "HEADLESS-") ||
		strings.HasPrefix(h.Description, "Headless output")
}

type mangoBackend struct{ sock string }

func (mangoBackend) Label() string  { return "mango" }
func (mangoBackend) Arranges() bool { return true }

// Anchored: no. Moving the other displays is left to mango, whose monitor
// rules place them.
func (mangoBackend) Anchored() bool { return false }

// LogicalSize: wlroots truncates.
func (mangoBackend) LogicalSize(w, h int, scale float64) (int, int) {
	return int(float64(w) / scale), int(float64(h) / scale)
}

func (b mangoBackend) Create(modeW, modeH int) (wlExtHandle, error) {
	c, err := mangoDialWayland()
	if err != nil {
		return nil, err
	}
	s := &mangoOutput{sock: b.sock, c: c, changed: make(chan struct{}, 1), closed: make(chan struct{})}
	om, err := watchWlrOutputMgmt(c, s.heard)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("mango: %w", err)
	}
	s.om = om
	// An output a dead host process left behind is adopted.
	if _, ok := om.head(mangoOutputName); !ok {
		if err := mangoDispatch(b.sock, "create_virtual_output", mangoOutputName); err != nil {
			c.Close()
			return nil, err
		}
		if err := s.waitHead(); err != nil {
			c.Close()
			return nil, err
		}
	}
	go s.follow()
	return s, nil
}

type mangoOutput struct {
	sock    string
	c       *wlConn
	om      *wlrOutputMgmt
	changed chan struct{}
	closed  chan struct{}

	mu       sync.Mutex
	present  bool // the output was seen
	removing bool
	once     sync.Once
}

// waitHead waits for the output create_virtual_output made.
func (s *mangoOutput) waitHead() error {
	deadline := time.Now().Add(mangoCreateWait)
	for {
		if err := s.c.roundtrip(); err != nil {
			return err
		}
		if _, ok := s.om.head(mangoOutputName); ok {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("mango did not create a headless output")
		}
		select {
		case <-s.changed:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// heard runs on the reader goroutine after every change to the outputs.
func (s *mangoOutput) heard(om *wlrOutputMgmt) {
	select {
	case s.changed <- struct{}{}:
	default:
	}
	_, ok := om.head(mangoOutputName)
	s.mu.Lock()
	gone := s.present && !ok && !s.removing
	if ok {
		s.present = true
	}
	s.mu.Unlock()
	if gone {
		s.close()
	}
}

// follow marks the output closed when the Wayland connection ends.
func (s *mangoOutput) follow() {
	select {
	case <-s.c.Done():
		s.close()
	case <-s.closed:
	}
}

func (s *mangoOutput) close() { s.once.Do(func() { close(s.closed) }) }

func (s *mangoOutput) Name() string             { return mangoOutputName }
func (s *mangoOutput) Changed() <-chan struct{} { return s.changed }
func (s *mangoOutput) Closed() <-chan struct{}  { return s.closed }
func (s *mangoOutput) Target() captureTarget {
	return captureTarget{Kind: captureScreencopy, OutputName: mangoOutputName}
}

func (s *mangoOutput) State() (wlExtState, error) {
	if err := s.c.Err(); err != nil {
		return wlExtState{}, err
	}
	var st wlExtState
	for _, h := range s.om.Heads() {
		o := wlExtOutput{
			Name:      h.Name,
			Active:    h.Enabled && h.ModeW > 0,
			ModeW:     h.ModeW,
			ModeH:     h.ModeH,
			Transform: h.Transform,
			Scale:     h.Scale,
			Virtual:   mangoHeadVirtual(h),
		}
		if o.Active {
			scale := h.Scale
			if scale <= 0 {
				scale = 1
			}
			w, hgt := o.upright()
			lw, lh := mangoBackend{}.LogicalSize(w, hgt, scale)
			o.Rect = displayRect{X: h.X, Y: h.Y, W: lw, H: lh}
		}
		st.Outputs = append(st.Outputs, o)
	}
	return st, nil
}

func (s *mangoOutput) Configure(c wlExtConfig) error {
	want := map[string]wlrHeadConfig{
		mangoOutputName: {Enabled: true, Mode: true, ModeW: c.ModeW, ModeH: c.ModeH,
			Place: true, X: c.X, Y: c.Y, Look: true, Transform: c.Transform & 7, Scale: c.Scale},
	}
	for _, m := range c.Moves {
		want[m.Name] = wlrHeadConfig{Enabled: true, Place: true, X: m.X, Y: m.Y}
	}
	return s.om.apply(want)
}

func (s *mangoOutput) MapTablet() error {
	err := s.probePen()
	touch := err
	hasTouch := mangoConfigHasRule(s.sock, mangoTouchDevice)
	switch {
	case err == nil && !hasTouch:
		touch = mangoRuleMissing(mangoTouchDevice)
	case err != nil && strings.Contains(err.Error(), "device_rule"):
		// Fingers follow the touch device's rule only once the pen's works.
		if hasTouch {
			touch = fmt.Errorf("mango does not apply the pen's device rule, which fingers need first (%w)", err)
		} else {
			touch = mangoRuleMissing(mangoPenDevice, mangoTouchDevice)
		}
	}
	noteTouchMapping("mango", mangoOutputName, touch)
	if err != nil && strings.Contains(err.Error(), "device_rule") {
		return fmt.Errorf("%w; until then input is aimed at %s across all displays", err, mangoOutputName)
	}
	return err
}

// SpansDesktop: mango spreads a tablet without a device rule over the whole
// output layout.
func (s *mangoOutput) SpansDesktop() bool { return true }

func mangoRuleMissing(devices ...string) error {
	rules := make([]string, len(devices))
	for i, d := range devices {
		rules[i] = "`" + mangoDeviceRule(d) + "`"
	}
	return fmt.Errorf("add %s to mango's configuration", strings.Join(rules, " and "))
}

func mangoDeviceRule(device string) string {
	return fmt.Sprintf("device_rule=name:%s,monitor:%s", device, mangoOutputName)
}

// mangoAddDeviceRules puts the device rules mango's configuration lacks into
// it and has mango reload it, as Super+R does by default; the next MapTablet
// tries them. A configuration mango read from the system is copied to the
// user's first. It reports what it did.
func mangoAddDeviceRules(sock string) (string, error) {
	path := mangoConfigFile(sock)
	if strings.HasSuffix(path, ".toml") {
		return "", fmt.Errorf("mango reads %s, a TOML configuration DrawSplay does not edit: map the devices %q and %q to the monitor %q there, reload mango's configuration, then reconnect the tablet",
			path, mangoPenDevice, mangoTouchDevice, mangoOutputName)
	}
	var missing []string
	for _, d := range []string{mangoPenDevice, mangoTouchDevice} {
		if !mangoConfigHasRule(sock, d) {
			missing = append(missing, mangoDeviceRule(d))
		}
	}
	done := "mango's configuration already maps the tablet's pen and touch devices to " + mangoOutputName + "; mango reloaded it."
	if len(missing) > 0 {
		if path == mangoSystemConfig {
			user := mangoUserConfig()
			if err := copyMangoConfig(path, user); err != nil {
				return "", err
			}
			path = user
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return "", fmt.Errorf("could not add the device rules to mango's configuration: %w", err)
		}
		_, err = fmt.Fprintf(f, "\n# DrawSplay: the tablet's pen and fingers land on its display\n%s\n", strings.Join(missing, "\n"))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", fmt.Errorf("could not add the device rules to %s: %w", path, err)
		}
		log.Printf("mango: added %s to %s", strings.Join(missing, ", "), path)
		done = fmt.Sprintf("Added the tablet's device rules to %s; mango reloaded it.", path)
	}
	if err := mangoDispatch(sock, "reload_config"); err != nil {
		return "", fmt.Errorf("the device rules are in %s, but mango did not reload it (%v): reload mango's configuration (Super+R by default), then reconnect the tablet", path, err)
	}
	return done, nil
}

// copyMangoConfig starts the user's configuration from the system's, so
// adding to it keeps mango's defaults.
func copyMangoConfig(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("could not read mango's configuration: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return fmt.Errorf("could not make %s: %w", filepath.Dir(to), err)
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("could not start %s from mango's defaults: %w", to, err)
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// mangoProbeWait bounds the wait for mango's cursor to follow the probe.
var mangoProbeWait = 500 * time.Millisecond

// probePen hovers the pen at the middle of the tablet: mango's cursor lands
// at the middle of the output when a device rule maps the pen to it.
func (s *mangoOutput) probePen() error {
	var r displayRect
	if st, err := s.State(); err == nil {
		for _, o := range st.Outputs {
			if o.Name == mangoOutputName && o.Active {
				r = o.Rect
			}
		}
	}
	if r.empty() {
		return fmt.Errorf("%s is not switched on", mangoOutputName)
	}
	leave, ok := hoverPen(absRange/2, absRange/2)
	if !ok {
		return errors.New("the pen is busy or missing, so its device rule could not be tried")
	}
	defer leave()
	cx, cy := float64(r.X)+float64(r.W)/2, float64(r.Y)+float64(r.H)/2
	deadline := time.Now().Add(mangoProbeWait)
	for {
		x, y, mon, err := mangoCursor(s.sock)
		if err != nil {
			return err
		}
		if mon == mangoOutputName && math.Abs(x-cx) <= 2 && math.Abs(y-cy) <= 2 {
			return nil
		}
		if time.Now().After(deadline) {
			return mangoRuleMissing(mangoPenDevice)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// mangoCursor asks mango where its cursor is.
func mangoCursor(sock string) (x, y float64, monitor string, err error) {
	reply, err := mangoCall(sock, "get cursorpos")
	if err != nil {
		return 0, 0, "", err
	}
	var p struct {
		X, Y    float64
		Monitor string
	}
	if err := json.Unmarshal(reply, &p); err != nil {
		return 0, 0, "", fmt.Errorf("mango cursor: %w", err)
	}
	return p.X, p.Y, p.Monitor, nil
}

// mangoSystemConfig is the configuration mango falls back to when the user
// has none. A variable for tests.
var mangoSystemConfig = "/etc/mango/config.conf"

// mangoUserConfig is the user's own mango configuration file.
func mangoUserConfig() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "mango", "config.conf")
}

// mangoConfigFile is the configuration file the mango behind sock loaded:
// its -c argument (relative to mango's working directory), else the user's
// config.conf, else their config.toml, else the system's.
func mangoConfigFile(sock string) string {
	if pid := mangoPID(sock); pid > 0 {
		path := ""
		args := procCmdline(pid)
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				path = args[i+1]
			} else if strings.HasPrefix(a, "-c") && len(a) > 2 {
				path = a[2:]
			}
		}
		if path != "" {
			if !filepath.IsAbs(path) {
				if cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil {
					path = filepath.Join(cwd, path)
				}
			}
			return path
		}
	}
	user := mangoUserConfig()
	for _, p := range []string{user, strings.TrimSuffix(user, ".conf") + ".toml", mangoSystemConfig} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return user
}

// mangoConfigHasRule reports whether the configuration of the mango behind
// sock (mangoConfigFile) has a device rule mapping device to the output, in
// the file or the files it sources. TOML configurations are not read.
func mangoConfigHasRule(sock, device string) bool {
	path := mangoConfigFile(sock)
	home, _ := os.UserHomeDir()
	seen := map[string]bool{}
	var has func(path string, depth int) bool
	has = func(path string, depth int) bool {
		if depth > 8 || seen[path] {
			return false
		}
		seen[path] = true
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(data), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok || strings.HasPrefix(key, "#") {
				continue
			}
			key, value = strings.TrimSpace(key), strings.Trim(strings.TrimSpace(value), `"`)
			switch key {
			case "device_rule":
				if mangoRuleMaps(value, device) {
					return true
				}
			case "source", "source_optional":
				src := value
				if rest, ok := strings.CutPrefix(src, "~/"); ok {
					src = filepath.Join(home, rest)
				} else if !filepath.IsAbs(src) {
					src = filepath.Join(filepath.Dir(path), src)
				}
				if has(src, depth+1) {
					return true
				}
			}
		}
		return false
	}
	return has(path, 0)
}

// mangoRuleMaps reports whether a device rule's fields match device by name
// (or vendor:product:name identifier) and map it to the output.
func mangoRuleMaps(rule, device string) bool {
	named, mapped := false, false
	for _, f := range strings.Split(rule, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(f), ":")
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "name":
			named = v == device || mangoIdentifier.MatchString(v) && strings.HasSuffix(v, ":"+device)
		case "monitor":
			mapped = v == mangoOutputName
		}
	}
	return named && mapped
}

var mangoIdentifier = regexp.MustCompile(`^\d+:\d+:`)

// mangoPID is the pid in mango's socket name, mango-<pid>.sock.
func mangoPID(sock string) int {
	base := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(sock), "mango-"), ".sock")
	pid, _ := strconv.Atoi(base)
	return pid
}

// Remove destroys the output, unless the user has headless outputs of their
// own: mango can only destroy every headless output at once, so it then
// switches the output off, and the next host process adopts it.
func (s *mangoOutput) Remove(moves []outputPos, fallback string) error {
	s.mu.Lock()
	s.removing = true
	s.mu.Unlock()
	defer s.c.Close()
	defer s.close()
	want := map[string]wlrHeadConfig{}
	for _, m := range moves {
		want[m.Name] = wlrHeadConfig{Enabled: true, Place: true, X: m.X, Y: m.Y}
	}
	if fallback != "" {
		want[fallback] = wlrHeadConfig{Enabled: true}
	}
	shared := false
	for _, h := range s.om.Heads() {
		if h.Name != mangoOutputName && mangoHeadVirtual(h) {
			shared = true
		}
	}
	var err error
	if shared {
		want[mangoOutputName] = wlrHeadConfig{Enabled: false}
	} else if err = mangoDispatch(s.sock, "destroy_all_virtual_output"); err == nil {
		err = s.c.roundtrip()
	}
	if len(want) > 0 {
		if aerr := s.om.apply(want); err == nil {
			err = aerr
		}
	}
	return err
}
