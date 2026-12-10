//go:build linux

package main

// mango extended display (see wl_extend_linux.go): a headless output made
// with mango's create_virtual_output dispatch, set up with
// wlr-output-management (wlr_output_mgmt_linux.go), and recorded with
// wlr-screencopy.
//
// mango's IPC socket (MANGO_INSTANCE_SIGNATURE) takes one command per line
// and answers with one line of JSON. It can make and destroy headless outputs
// but not set their mode, hence wlr-output-management. Its only way to
// change a device rule at runtime, setoption, also reruns the configuration's
// exec lines, so the host never uses it: the Drawsplay Pen and Touch follow
// the output only through device rules in the user's configuration, which
// MapTablet checks for.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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

// mangoSocket is the running mango's IPC socket, or "".
func mangoSocket() string {
	sock := os.Getenv("MANGO_INSTANCE_SIGNATURE")
	if sock == "" {
		return ""
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return ""
	}
	return sock
}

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

type mangoJSONDevice struct {
	Name        string `json:"name"`
	Identifier  string `json:"identifier"`
	Matched     bool   `json:"matched"`
	MatchedRule string `json:"matched_rule"`
}

// mangoDeviceRules finds which of the named input devices a device rule
// matches by name (or by its vendor:product:name identifier); a type rule
// does not count. A device missing is an error.
func mangoDeviceRules(sock string, names ...string) (map[string]error, error) {
	reply, err := mangoCall(sock, "get all-devices")
	if err != nil {
		return nil, err
	}
	var r struct {
		Devices []mangoJSONDevice `json:"devices"`
		Error   string            `json:"error"`
	}
	if err := json.Unmarshal(reply, &r); err != nil {
		return nil, fmt.Errorf("mango devices: %w", err)
	}
	if r.Error != "" {
		return nil, fmt.Errorf("mango: %s", r.Error)
	}
	res := map[string]error{}
	for _, name := range names {
		res[name] = fmt.Errorf("mango does not list the %s device", name)
		for _, d := range r.Devices {
			if d.Name != name {
				continue
			}
			if d.Matched && (d.MatchedRule == d.Name || d.MatchedRule == d.Identifier) {
				res[name] = nil
			} else {
				res[name] = fmt.Errorf("add `device_rule=name:%s,monitor:%s` to mango's configuration", name, mangoOutputName)
			}
			break
		}
	}
	return res, nil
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
	rules, err := mangoDeviceRules(s.sock, mangoPenDevice, mangoTouchDevice)
	if err != nil {
		noteTouchMapping("mango", mangoOutputName, err)
		return err
	}
	noteTouchMapping("mango", mangoOutputName, rules[mangoTouchDevice])
	return rules[mangoPenDevice]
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
