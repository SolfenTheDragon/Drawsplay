//go:build linux

package main

// A client of wlr-output-management (zwlr_output_manager_v1), the wlroots
// protocol wlr-randr speaks: it lists every output, the switched-off ones
// included, and applies a new layout in one step. The mango extended display
// (mango_extend_linux.go) sets its output up with it.
//
// Heads and modes are objects the compositor creates (server-side ids). A
// head the compositor enables starts from its current state (wlroots copies
// it), so a configuration only says what changes.

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	wlrOutputMgmtVersion = 4
	// wlrOutputReleaseSince: heads and modes have a release request.
	wlrOutputReleaseSince = 3
	// wlServerIDBase is where the ids of objects the compositor creates
	// start.
	wlServerIDBase = 0xff000000
	// wlrCustomRefresh is the refresh rate of a custom mode, in mHz.
	wlrCustomRefresh = 60000
	wlrApplyAttempts = 3
)

var errWlrCancelled = errors.New("the output configuration was cancelled")

// wlrHeadState is one head as of the compositor's last done event.
type wlrHeadState struct {
	Name, Description, Make string
	Enabled                 bool
	ModeW, ModeH            int // current mode, in pixels, before the transform
	X, Y                    int // place in the layout, in logical coordinates
	Transform               int
	Scale                   float64
}

// wlrHeadConfig is how apply sets a head up.
type wlrHeadConfig struct {
	Enabled bool
	// Mode sets ModeW x ModeH; otherwise the head keeps its mode.
	Mode         bool
	ModeW, ModeH int
	// Place sets X, Y; Look sets Transform and Scale.
	Place     bool
	X, Y      int
	Look      bool
	Transform int
	Scale     float64
}

type wlrMode struct {
	id   uint32
	head *wlrHead
	w, h int
	// refresh in mHz
	refresh int
}

type wlrHead struct {
	id, version uint32
	state       wlrHeadState
	modes       map[uint32]*wlrMode
	cur         *wlrMode
	gone        bool
}

// wlrOutputMgmt follows the compositor's heads.
type wlrOutputMgmt struct {
	c       *wlConn
	mgr     uint32
	version uint32 // the manager's, which its heads and modes share

	mu     sync.Mutex
	heads  map[uint32]*wlrHead
	serial uint32
	done   []wlrHeadState // as of the last done event
	ready  chan struct{}  // closed on the first done event
	once   sync.Once
	// finished: the compositor stopped the manager.
	finished bool
	// watch hears of every done event, from the reader goroutine.
	watch func(*wlrOutputMgmt)
}

// watchWlrOutputMgmt binds c's output manager and returns once the heads are
// known. watch, when not nil, hears of every change.
func watchWlrOutputMgmt(c *wlConn, watch func(*wlrOutputMgmt)) (*wlrOutputMgmt, error) {
	reg, err := c.getRegistry(nil)
	if err != nil {
		return nil, err
	}
	globals := reg.find("zwlr_output_manager_v1")
	if len(globals) == 0 {
		return nil, errors.New("the compositor has no wlr-output-management")
	}
	o := &wlrOutputMgmt{c: c, heads: map[uint32]*wlrHead{}, ready: make(chan struct{}), watch: watch}
	o.mu.Lock()
	o.mgr, o.version, err = reg.bind(globals[0], wlrOutputMgmtVersion, o.managerEvent)
	o.mu.Unlock()
	if err != nil {
		return nil, err
	}
	t := time.NewTimer(wlRoundtripTimeout)
	defer t.Stop()
	select {
	case <-o.ready:
		return o, nil
	case <-c.Done():
		return nil, c.Err()
	case <-t.C:
		return nil, errors.New("the compositor did not list its outputs")
	}
}

// Heads lists the heads as of the compositor's last done event, by name.
func (o *wlrOutputMgmt) Heads() []wlrHeadState {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]wlrHeadState(nil), o.done...)
}

func (o *wlrOutputMgmt) head(name string) (wlrHeadState, bool) {
	for _, h := range o.Heads() {
		if h.Name == name {
			return h, true
		}
	}
	return wlrHeadState{}, false
}

// managerEvent runs on the reader goroutine.
func (o *wlrOutputMgmt) managerEvent(op uint16, m *wlMessage) {
	switch op {
	case 0: // head
		id := m.Uint()
		o.mu.Lock()
		h := &wlrHead{id: id, version: o.version, modes: map[uint32]*wlrMode{}}
		o.heads[id] = h
		o.mu.Unlock()
		o.c.adopt(id, func(op uint16, m *wlMessage) { o.headEvent(h, op, m) })
	case 1: // done
		serial := m.Uint()
		o.mu.Lock()
		o.serial = serial
		o.done = o.snapshotLocked()
		watch := o.watch
		o.mu.Unlock()
		o.once.Do(func() { close(o.ready) })
		if watch != nil {
			watch(o)
		}
	case 2: // finished
		o.mu.Lock()
		o.finished = true
		o.mu.Unlock()
	}
}

func (o *wlrOutputMgmt) snapshotLocked() []wlrHeadState {
	out := make([]wlrHeadState, 0, len(o.heads))
	for _, h := range o.heads {
		if h.gone {
			continue
		}
		st := h.state
		if h.cur != nil && st.Enabled {
			st.ModeW, st.ModeH = h.cur.w, h.cur.h
		}
		if !st.Enabled {
			st.ModeW, st.ModeH = 0, 0
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (o *wlrOutputMgmt) headEvent(h *wlrHead, op uint16, m *wlMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch op {
	case 0: // name
		h.state.Name = m.Str()
	case 1: // description
		h.state.Description = m.Str()
	case 3: // mode
		md := &wlrMode{id: m.Uint(), head: h}
		h.modes[md.id] = md
		o.c.adopt(md.id, func(op uint16, m *wlMessage) { o.modeEvent(md, op, m) })
	case 4: // enabled
		h.state.Enabled = m.Int() != 0
	case 5: // current_mode
		h.cur = h.modes[m.Uint()]
	case 6: // position
		h.state.X, h.state.Y = int(m.Int()), int(m.Int())
	case 7: // transform
		h.state.Transform = int(m.Int())
	case 8: // scale
		h.state.Scale = m.Fixed()
	case 9: // finished
		h.gone = true
		delete(o.heads, h.id)
		for _, md := range h.modes {
			o.releaseLocked(md.id, h.version)
		}
		o.releaseLocked(h.id, h.version)
	case 10: // make
		h.state.Make = m.Str()
	}
}

func (o *wlrOutputMgmt) modeEvent(md *wlrMode, op uint16, m *wlMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch op {
	case 0: // size
		md.w, md.h = int(m.Int()), int(m.Int())
	case 1: // refresh
		md.refresh = int(m.Int())
	case 3: // finished
		delete(md.head.modes, md.id)
		if md.head.cur == md {
			md.head.cur = nil
		}
		o.releaseLocked(md.id, md.head.version)
	}
}

// releaseLocked releases a head or mode the compositor finished.
func (o *wlrOutputMgmt) releaseLocked(id, version uint32) {
	if version >= wlrOutputReleaseSince {
		_ = o.c.request(id, 0) // release (op 0 on both interfaces)
	}
	o.c.forget(id)
}

// apply sets the named heads up; the others stay as they are. A change of
// outputs in the meantime cancels a configuration: apply then tries again.
func (o *wlrOutputMgmt) apply(want map[string]wlrHeadConfig) error {
	var err error
	for range wlrApplyAttempts {
		if err = o.applyOnce(want); !errors.Is(err, errWlrCancelled) {
			return err
		}
		if err := o.c.roundtrip(); err != nil {
			return err
		}
	}
	return err
}

func (o *wlrOutputMgmt) applyOnce(want map[string]wlrHeadConfig) error {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return errors.New("the compositor stopped its output manager")
	}
	serial := o.serial
	type plan struct {
		h   *wlrHead
		cfg wlrHeadConfig
		// mode is a listed mode to set, or 0 for a custom mode.
		mode uint32
		keep bool // the head shows the mode already
	}
	var plans []plan
	known := map[string]bool{}
	for _, h := range o.heads {
		if h.gone {
			continue
		}
		known[h.state.Name] = true
		cfg, ok := want[h.state.Name]
		if !ok {
			cfg = wlrHeadConfig{Enabled: h.state.Enabled}
		}
		p := plan{h: h, cfg: cfg}
		if cfg.Enabled && cfg.Mode {
			p.mode, p.keep = h.pickModeLocked(cfg.ModeW, cfg.ModeH)
		}
		plans = append(plans, p)
	}
	o.mu.Unlock()
	for name := range want {
		if !known[name] {
			return fmt.Errorf("output %s is gone", name)
		}
	}

	result := make(chan uint16, 1)
	cfgID, err := o.c.create(func(op uint16, _ *wlMessage) {
		select {
		case result <- op:
		default:
		}
	}, o.mgr, 0, func(id uint32) []wlArg { return []wlArg{wlUint(id), wlUint(serial)} })
	if err != nil {
		return err
	}
	defer func() { _ = o.c.destroy(cfgID, 4) }()
	for _, p := range plans {
		if !p.cfg.Enabled {
			if err := o.c.request(cfgID, 1, wlUint(p.h.id)); err != nil { // disable_head
				return err
			}
			continue
		}
		head, err := o.c.create(nil, cfgID, 0, func(id uint32) []wlArg { // enable_head
			return []wlArg{wlUint(id), wlUint(p.h.id)}
		})
		if err != nil {
			return err
		}
		var reqs []func() error
		switch {
		case !p.cfg.Mode || p.keep:
		case p.mode != 0:
			reqs = append(reqs, func() error { return o.c.request(head, 0, wlUint(p.mode)) })
		default:
			reqs = append(reqs, func() error {
				return o.c.request(head, 1, wlInt(p.cfg.ModeW), wlInt(p.cfg.ModeH), wlInt(wlrCustomRefresh))
			})
		}
		if p.cfg.Place {
			reqs = append(reqs, func() error { return o.c.request(head, 2, wlInt(p.cfg.X), wlInt(p.cfg.Y)) })
		}
		if p.cfg.Look {
			reqs = append(reqs,
				func() error { return o.c.request(head, 3, wlInt(p.cfg.Transform)) },
				func() error { return o.c.request(head, 4, wlFixed(p.cfg.Scale)) })
		}
		for _, r := range reqs {
			if err := r(); err != nil {
				return err
			}
		}
	}
	if err := o.c.request(cfgID, 2); err != nil { // apply
		return err
	}
	t := time.NewTimer(wlRoundtripTimeout)
	defer t.Stop()
	select {
	case op := <-result:
		switch op {
		case 0: // succeeded
			// The new layout's head events follow; wait for them.
			return o.c.roundtrip()
		case 1:
			return errors.New("the compositor refused the output configuration")
		default:
			return errWlrCancelled
		}
	case <-o.c.Done():
		return o.c.Err()
	case <-t.C:
		return errors.New("the compositor did not answer the output configuration")
	}
}

// pickModeLocked finds how h comes to show a w x hgt mode: it already does
// (keep), a listed mode of that size with the highest refresh rate, or
// otherwise (0) a custom mode. The one mode the compositor lists for an
// output in a custom mode (a headless one) only ever has the current size,
// so it is never picked.
func (h *wlrHead) pickModeLocked(w, hgt int) (id uint32, keep bool) {
	if h.state.Enabled && h.cur != nil && h.cur.w == w && h.cur.h == hgt {
		return 0, true
	}
	var best *wlrMode
	for _, md := range h.modes {
		if md.w == w && md.h == hgt && (best == nil || md.refresh > best.refresh || md.refresh == best.refresh && md.id < best.id) {
			best = md
		}
	}
	if best == nil {
		return 0, false
	}
	return best.id, false
}
