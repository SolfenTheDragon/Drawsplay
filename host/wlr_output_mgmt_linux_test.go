//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"testing"
)

// fakeWlrMode is one listed mode; refresh in mHz.
type fakeWlrMode struct{ w, h, refresh int32 }

// fakeWlrHead is an output as a wlroots compositor describes it.
type fakeWlrHead struct {
	name, description, make string
	enabled                 bool
	// modes lists a DRM output's modes. A headless output has none: it
	// shows custom, listed as one made-up mode.
	modes          []fakeWlrMode
	cur            int // index into modes, or -1 for custom
	custom         fakeWlrMode
	x, y           int32
	transform      int32
	scale          float64
	headless       bool
	gone           bool
	headID         uint32   // the head object on the client
	modeIDs        []uint32 // mode objects, by index; one for custom
	customModeSent bool
}

// fakeWlrApplied records one head of an applied configuration.
type fakeWlrApplied struct {
	Name    string
	Enabled bool
	// Mode: "WxH@R" from set_mode or set_custom_mode; "" left as is.
	Mode      string
	Pos       string
	Transform int32
	Scale     float64
	Look      bool
}

// fakeWlrConfig is a zwlr_output_configuration_v1 being built.
type fakeWlrConfig struct {
	serial uint32
	heads  []*fakeWlrApplied
	byID   map[uint32]*fakeWlrApplied // config heads by id
	cheads []uint32
}

// fakeOutputMgmt serves wlr-output-management as wlroots 0.20 does, with
// mango's apply handler: an enabled head starts from its current state, a
// headless output takes only custom modes, and a configuration made before
// the last change of outputs is cancelled.
type fakeOutputMgmt struct {
	f       *fakeWl
	mu      sync.Mutex
	heads   []*fakeWlrHead
	mgr     uint32
	version uint32
	serial  uint32
	configs map[uint32]*fakeWlrConfig
	applied [][]fakeWlrApplied
	// cancelNext makes the next configuration out of date.
	cancelNext bool
}

func (f *fakeWl) serveOutputMgmt(heads ...*fakeWlrHead) *fakeOutputMgmt {
	s := &fakeOutputMgmt{f: f, heads: heads, configs: map[uint32]*fakeWlrConfig{}, serial: 1}
	f.addGlobal(70, "zwlr_output_manager_v1", wlrOutputMgmtVersion)
	f.bound("zwlr_output_manager_v1", func(f *fakeWl, global, id, version uint32) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mgr, s.version = id, version
		for _, h := range s.heads {
			s.announceLocked(h)
		}
		s.f.send(s.mgr, 1, wlUint(s.serial))
	})
	f.handle("zwlr_output_manager_v1", func(f *fakeWl, id uint32, op uint16, m *wlMessage, fds []int) {
		if op != 0 { // create_configuration
			return
		}
		cfg, serial := m.Uint(), m.Uint()
		f.newObject(cfg, "zwlr_output_configuration_v1")
		s.mu.Lock()
		s.configs[cfg] = &fakeWlrConfig{serial: serial, byID: map[uint32]*fakeWlrApplied{}}
		s.mu.Unlock()
	})
	f.handle("zwlr_output_configuration_v1", s.configRequest)
	f.handle("zwlr_output_configuration_head_v1", s.configHeadRequest)
	release := func(f *fakeWl, id uint32, op uint16, m *wlMessage, fds []int) {
		if op == 0 {
			f.forgetObject(id)
		}
	}
	f.handle("zwlr_output_head_v1", release)
	f.handle("zwlr_output_mode_v1", release)
	return s
}

// announceLocked sends a new head, its modes and its state.
func (s *fakeOutputMgmt) announceLocked(h *fakeWlrHead) {
	f := s.f
	h.headID = f.serverObject("zwlr_output_head_v1", s.version)
	f.send(s.mgr, 0, wlUint(h.headID))
	f.send(h.headID, 0, wlString(h.name))
	f.send(h.headID, 1, wlString(h.description))
	f.send(h.headID, 10, wlString(h.make))
	h.modeIDs = nil
	h.customModeSent = false
	for _, md := range h.modes {
		id := f.serverObject("zwlr_output_mode_v1", s.version)
		h.modeIDs = append(h.modeIDs, id)
		f.send(h.headID, 3, wlUint(id))
		f.send(id, 0, wlInt(md.w), wlInt(md.h))
		f.send(id, 1, wlInt(md.refresh))
	}
	s.sendStateLocked(h)
}

func (s *fakeOutputMgmt) sendStateLocked(h *fakeWlrHead) {
	f := s.f
	f.send(h.headID, 4, wlInt(boolInt(h.enabled)))
	if !h.enabled {
		return
	}
	var mode uint32
	if h.cur >= 0 {
		mode = h.modeIDs[h.cur]
	} else {
		if !h.customModeSent {
			id := f.serverObject("zwlr_output_mode_v1", s.version)
			h.modeIDs = append(h.modeIDs, id)
			h.customModeSent = true
			f.send(h.headID, 3, wlUint(id))
		}
		mode = h.modeIDs[len(h.modeIDs)-1]
		f.send(mode, 0, wlInt(h.custom.w), wlInt(h.custom.h))
		f.send(mode, 1, wlInt(h.custom.refresh))
	}
	f.send(h.headID, 5, wlUint(mode))
	f.send(h.headID, 6, wlInt(h.x), wlInt(h.y))
	f.send(h.headID, 7, wlInt(h.transform))
	f.send(h.headID, 8, wlFixed(h.scale))
}

func boolInt(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

// doneLocked ends a change of outputs.
func (s *fakeOutputMgmt) doneLocked() {
	s.serial++
	s.f.send(s.mgr, 1, wlUint(s.serial))
}

// add plugs a head in, as create_virtual_output does.
func (s *fakeOutputMgmt) add(h *fakeWlrHead) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heads = append(s.heads, h)
	if s.mgr != 0 {
		s.announceLocked(h)
		s.doneLocked()
	}
}

// remove unplugs the heads match picks.
func (s *fakeOutputMgmt) remove(match func(*fakeWlrHead) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep []*fakeWlrHead
	for _, h := range s.heads {
		if !match(h) {
			keep = append(keep, h)
			continue
		}
		h.gone = true
		for _, id := range h.modeIDs {
			s.f.send(id, 3)
		}
		s.f.send(h.headID, 9)
	}
	s.heads = keep
	s.doneLocked()
}

func (s *fakeOutputMgmt) headByID(id uint32) *fakeWlrHead {
	for _, h := range s.heads {
		if h.headID == id {
			return h
		}
	}
	return nil
}

func (s *fakeOutputMgmt) configRequest(f *fakeWl, id uint32, op uint16, m *wlMessage, fds []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[id]
	switch op {
	case 0: // enable_head
		ch, head := m.Uint(), m.Uint()
		f.newObject(ch, "zwlr_output_configuration_head_v1")
		h := s.headByID(head)
		if h == nil {
			s.f.t.Errorf("enable_head of unknown head %d", head)
			return
		}
		a := &fakeWlrApplied{Name: h.name, Enabled: true}
		cfg.heads = append(cfg.heads, a)
		cfg.byID[ch] = a
		cfg.cheads = append(cfg.cheads, ch)
	case 1: // disable_head
		h := s.headByID(m.Uint())
		if h == nil {
			s.f.t.Errorf("disable_head of unknown head")
			return
		}
		cfg.heads = append(cfg.heads, &fakeWlrApplied{Name: h.name})
	case 2: // apply
		// wlroots destroys the configuration's heads on finalizing.
		for _, ch := range cfg.cheads {
			f.deleteObject(ch)
		}
		if s.cancelNext || cfg.serial != s.serial {
			s.cancelNext = false
			f.send(id, 2) // cancelled
			s.doneLocked()
			return
		}
		s.applyLocked(id, cfg)
	case 4: // destroy
		delete(s.configs, id)
		f.deleteObject(id)
	default:
		s.f.t.Errorf("unexpected configuration request %d", op)
	}
}

func (s *fakeOutputMgmt) applyLocked(id uint32, cfg *fakeWlrConfig) {
	// The client names every head, so none is left to the compositor.
	if len(cfg.heads) != len(s.heads) {
		s.f.t.Errorf("configuration names %d of %d heads", len(cfg.heads), len(s.heads))
	}
	var applied []fakeWlrApplied
	for _, a := range cfg.heads {
		applied = append(applied, *a)
	}
	sort.Slice(applied, func(i, j int) bool { return applied[i].Name < applied[j].Name })
	s.applied = append(s.applied, applied)
	for _, a := range cfg.heads {
		var h *fakeWlrHead
		for _, cand := range s.heads {
			if cand.name == a.Name {
				h = cand
			}
		}
		h.enabled = a.Enabled
		if !a.Enabled {
			continue
		}
		var w, hgt, r int32
		if a.Mode != "" {
			fmt.Sscanf(a.Mode, "%dx%d@%d", &w, &hgt, &r)
			h.cur = -1
			for i, md := range h.modes {
				if md == (fakeWlrMode{w, hgt, r}) {
					h.cur = i
				}
			}
			if h.cur < 0 {
				if !h.headless {
					s.f.t.Errorf("custom mode %s on %s", a.Mode, h.name)
				}
				h.custom = fakeWlrMode{w, hgt, r}
			}
		}
		if a.Pos != "" {
			fmt.Sscanf(a.Pos, "%d,%d", &h.x, &h.y)
		}
		if a.Look {
			h.transform, h.scale = a.Transform, a.Scale
		}
	}
	s.f.send(id, 0) // succeeded
	for _, h := range s.heads {
		s.sendStateLocked(h)
	}
	s.doneLocked()
}

func (s *fakeOutputMgmt) configHeadRequest(f *fakeWl, id uint32, op uint16, m *wlMessage, fds []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a *fakeWlrApplied
	for _, cfg := range s.configs {
		if cfg.byID[id] != nil {
			a = cfg.byID[id]
		}
	}
	if a == nil {
		s.f.t.Errorf("request %d to an unknown configuration head", op)
		return
	}
	switch op {
	case 0: // set_mode
		mode := m.Uint()
		for _, h := range s.heads {
			for i, mid := range h.modeIDs {
				if mid != mode {
					continue
				}
				if h.name != a.Name {
					s.f.t.Errorf("mode of %s set on %s", h.name, a.Name)
				}
				if i < len(h.modes) {
					md := h.modes[i]
					a.Mode = fmt.Sprintf("%dx%d@%d", md.w, md.h, md.refresh)
				}
			}
		}
	case 1: // set_custom_mode
		a.Mode = fmt.Sprintf("%dx%d@%d", m.Int(), m.Int(), m.Int())
	case 2: // set_position
		a.Pos = fmt.Sprintf("%d,%d", m.Int(), m.Int())
	case 3: // set_transform
		a.Transform, a.Look = m.Int(), true
	case 4: // set_scale
		a.Scale, a.Look = m.Fixed(), true
	}
}

func (s *fakeOutputMgmt) takeApplied() [][]fakeWlrApplied {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.applied
	s.applied = nil
	return a
}

func fakeDRMHead(name string, w, h int32, scale float64) *fakeWlrHead {
	return &fakeWlrHead{name: name, description: name + " monitor", make: "BOE", enabled: true,
		modes: []fakeWlrMode{{w, h, 60000}, {w, h, 48000}, {1920, 1080, 60000}}, scale: scale}
}

func fakeHeadlessHead(name string, enabled bool) *fakeWlrHead {
	return &fakeWlrHead{name: name, description: "Headless output 1", make: "headless", enabled: enabled,
		cur: -1, custom: fakeWlrMode{1920, 1080, 60000}, scale: 1, headless: true}
}

func TestWlrOutputMgmtFollowsAndApplies(t *testing.T) {
	f := newFakeWl(t)
	off := fakeDRMHead("HDMI-A-1", 1920, 1080, 1)
	off.enabled = false
	edp := fakeDRMHead("eDP-1", 2560, 1600, 1.25)
	s := f.serveOutputMgmt(edp, off, fakeHeadlessHead("HEADLESS-1", true))
	c := f.connect()
	changes := make(chan struct{}, 16)
	om, err := watchWlrOutputMgmt(c, func(*wlrOutputMgmt) { changes <- struct{}{} })
	if err != nil {
		t.Fatal(err)
	}
	heads := om.Heads()
	want := []wlrHeadState{
		{Name: "HDMI-A-1", Description: "HDMI-A-1 monitor", Make: "BOE"},
		{Name: "HEADLESS-1", Description: "Headless output 1", Make: "headless", Enabled: true, ModeW: 1920, ModeH: 1080, Scale: 1},
		{Name: "eDP-1", Description: "eDP-1 monitor", Make: "BOE", Enabled: true, ModeW: 2560, ModeH: 1600, Scale: 1.25},
	}
	if fmt.Sprint(heads) != fmt.Sprint(want) {
		t.Fatalf("heads =\n%+v\nwant\n%+v", heads, want)
	}

	// A listed mode is set as a mode, the highest refresh rate first; a
	// headless output takes a custom one; unnamed heads are left as they are.
	s.mu.Lock()
	s.cancelNext = true // the first try is out of date
	s.mu.Unlock()
	err = om.apply(map[string]wlrHeadConfig{
		"eDP-1":      {Enabled: true, Mode: true, ModeW: 1920, ModeH: 1080, Place: true, X: 0, Y: 0},
		"HEADLESS-1": {Enabled: true, Mode: true, ModeW: 1848, ModeH: 2960, Place: true, X: 1536, Y: 0, Look: true, Transform: 1, Scale: 1.5},
		"HDMI-A-1":   {Enabled: true, Mode: true, ModeW: 1920, ModeH: 1080},
	})
	if err != nil {
		t.Fatal(err)
	}
	applied := s.takeApplied()
	wantApplied := []fakeWlrApplied{
		{Name: "HDMI-A-1", Enabled: true, Mode: "1920x1080@60000"},
		{Name: "HEADLESS-1", Enabled: true, Mode: "1848x2960@60000", Pos: "1536,0", Transform: 1, Scale: 1.5, Look: true},
		{Name: "eDP-1", Enabled: true, Mode: "1920x1080@60000", Pos: "0,0"},
	}
	if len(applied) != 1 || fmt.Sprint(applied[0]) != fmt.Sprint(wantApplied) {
		t.Fatalf("applied %+v\nwant %+v", applied, wantApplied)
	}
	if h, _ := om.head("HEADLESS-1"); h.ModeW != 1848 || h.ModeH != 2960 || h.X != 1536 || h.Transform != 1 || h.Scale != 1.5 {
		t.Fatalf("HEADLESS-1 after apply = %+v", h)
	}

	// Showing the size it shows already keeps the mode; other heads keep
	// theirs, and a switched-off head stays off.
	err = om.apply(map[string]wlrHeadConfig{
		"HEADLESS-1": {Enabled: true, Mode: true, ModeW: 1848, ModeH: 2960, Place: true, X: 1536, Y: 0},
		"HDMI-A-1":   {Enabled: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantApplied = []fakeWlrApplied{
		{Name: "HDMI-A-1"},
		{Name: "HEADLESS-1", Enabled: true, Pos: "1536,0"},
		{Name: "eDP-1", Enabled: true},
	}
	if applied := s.takeApplied(); len(applied) != 1 || fmt.Sprint(applied[0]) != fmt.Sprint(wantApplied) {
		t.Fatalf("applied %+v\nwant %+v", applied, wantApplied)
	}

	// An output going away is heard, and its objects released.
	gone := headIDOf(s, "HEADLESS-1")
	s.remove(func(h *fakeWlrHead) bool { return h.name == "HEADLESS-1" })
	waitFor(t, "HEADLESS-1 to go", func() bool { _, ok := om.head("HEADLESS-1"); return !ok })
	if err := c.roundtrip(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for id, iface := range f.objects {
		if iface == "zwlr_output_head_v1" && id == gone {
			t.Errorf("head %d not released", id)
		}
	}
	f.mu.Unlock()
	c.mu.Lock()
	for id, h := range c.handlers {
		if id >= wlServerIDBase && h == nil {
			t.Errorf("server object %d kept after release", id)
		}
	}
	c.mu.Unlock()

	if err := om.apply(map[string]wlrHeadConfig{"HEADLESS-1": {Enabled: true}}); err == nil {
		t.Fatal("configuring a gone head succeeded")
	}
}

func headIDOf(s *fakeOutputMgmt, name string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.heads {
		if h.name == name {
			return h.headID
		}
	}
	return 0
}

func TestWlConnIgnoresDeleteIDOfServerObjects(t *testing.T) {
	c := &wlConn{handlers: map[uint32]wlHandler{}, next: 2}
	c.adopt(wlServerIDBase+3, func(uint16, *wlMessage) {})
	c.adopt(5, func(uint16, *wlMessage) {}) // not a server id: ignored
	if _, ok := c.handlers[5]; ok {
		t.Fatal("adopted a client id")
	}
	msg := &wlMessage{data: binary.NativeEndian.AppendUint32(nil, wlServerIDBase+3)}
	c.handleDisplay(1, msg) // delete_id of a server object
	if _, ok := c.handlers[wlServerIDBase+3]; !ok || len(c.free) != 0 {
		t.Fatalf("delete_id freed a server id: %v", c.free)
	}
	c.forget(wlServerIDBase + 3)
	if _, ok := c.handlers[wlServerIDBase+3]; ok {
		t.Fatal("forget kept the handler")
	}
}
