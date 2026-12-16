//go:build linux && compositor_integration

package main

// Integration tests against a real compositor, run by
// testdata/compositor-integration/run.sh in a container where the compositor
// runs headless. They drive the host as a tablet session does: find the
// session, make the extended display through newVirtualDisplay, record it
// with wlr-screencopy, and remove it, checking each step with wlr-randr.
// The compositor's background is pure red, so a recorded frame shows
// whether the pixels are the compositor's.
//
//	DS_IT_COMPOSITOR  mango, sway or hyprland
//	DS_IT_RUNTIME     the compositor's XDG_RUNTIME_DIR
//	DS_IT_WAYLAND     a WAYLAND_DISPLAY to start with, as a host started
//	                  inside that session has it (Hyprland runs nested in
//	                  sway, which the probe would rightly prefer)

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type itOutput struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Modes   []struct {
		Width   int  `json:"width"`
		Height  int  `json:"height"`
		Current bool `json:"current"`
	} `json:"modes"`
	Position  struct{ X, Y int } `json:"position"`
	Transform string             `json:"transform"`
	Scale     float64            `json:"scale"`
}

func (o itOutput) mode() (int, int) {
	for _, m := range o.Modes {
		if m.Current {
			return m.Width, m.Height
		}
	}
	return 0, 0
}

// itOutputs asks the compositor's own tools for the outputs: hyprctl on
// Hyprland (whose wlr-output-management lists no mode for a headless
// output), wlr-randr elsewhere.
func itOutputs(t *testing.T) map[string]itOutput {
	t.Helper()
	if os.Getenv("DS_IT_COMPOSITOR") == "hyprland" {
		return itHyprOutputs(t)
	}
	out, err := exec.Command("wlr-randr", "--json").Output()
	if err != nil {
		t.Fatalf("wlr-randr: %v", err)
	}
	var list []itOutput
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("wlr-randr: %v: %s", err, out)
	}
	m := map[string]itOutput{}
	for _, o := range list {
		m[o.Name] = o
	}
	return m
}

func itHyprOutputs(t *testing.T) map[string]itOutput {
	t.Helper()
	out, err := exec.Command("hyprctl", "-j", "monitors", "all").Output()
	if err != nil {
		t.Fatalf("hyprctl: %v", err)
	}
	var list []hyprJSONMonitor
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("hyprctl: %v: %s", err, out)
	}
	m := map[string]itOutput{}
	for _, h := range list {
		o := itOutput{Name: h.Name, Enabled: !h.Disabled, Scale: h.Scale, Transform: strconv.Itoa(h.Transform)}
		o.Position.X, o.Position.Y = h.X, h.Y
		o.Modes = append(o.Modes, struct {
			Width   int  `json:"width"`
			Height  int  `json:"height"`
			Current bool `json:"current"`
		}{h.Width, h.Height, true})
		m[h.Name] = o
	}
	return m
}

// itSetup points the host at the compositor's session the way a host
// started outside it finds it: from an empty environment.
func itSetup(t *testing.T) string {
	t.Helper()
	comp := os.Getenv("DS_IT_COMPOSITOR")
	if comp == "" {
		t.Skip("DS_IT_COMPOSITOR is not set")
	}
	for _, k := range []string{"WAYLAND_DISPLAY", "DISPLAY", "XDG_SESSION_TYPE", "SWAYSOCK", "HYPRLAND_INSTANCE_SIGNATURE",
		"MANGO_INSTANCE_SIGNATURE", "XDG_CURRENT_DESKTOP", "XAUTHORITY"} {
		os.Unsetenv(k)
	}
	os.Setenv("XDG_RUNTIME_DIR", os.Getenv("DS_IT_RUNTIME"))
	if w := os.Getenv("DS_IT_WAYLAND"); w != "" {
		os.Setenv("WAYLAND_DISPLAY", w)
	}
	x11SocketDir = "/tmp/.X11-unix"
	prevGrace := wlExtReleaseGrace
	wlExtReleaseGrace = 200 * time.Millisecond
	t.Cleanup(func() { wlExtReleaseGrace = prevGrace })
	return comp
}

// itCapture records target for d and returns the frames and the share of
// red pixels in the last one.
func itCapture(t *testing.T, target captureTarget, d time.Duration) (frames int, red float64) {
	frames, _, red = itCaptureFrame(t, target, d)
	return frames, red
}

// itCaptureFrame records target for d and returns the frames, the last one
// (BGRx), and the share of red pixels in it.
func itCaptureFrame(t *testing.T, target captureTarget, d time.Duration) (frames int, last []byte, red float64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	w := &itFrames{size: target.Width * target.Height * 4}
	err := screencopyInput(target, 30)(ctx, w)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("screencopy: %v", err)
	}
	if w.total%w.size != 0 {
		t.Fatalf("screencopy wrote %d bytes, not whole %dx%d frames", w.total, target.Width, target.Height)
	}
	n := 0
	for i := 0; i+3 < len(w.last); i += 4 {
		// BGRx: red is the third byte.
		if w.last[i+2] > 200 && w.last[i+1] < 50 && w.last[i] < 50 {
			n++
		}
	}
	return w.total / w.size, w.last, float64(n) / float64(len(w.last)/4)
}

// itWallpaper shows a picture red in its top half and blue in its bottom
// half on output, stretched to it as the output shows: a recording turned
// the wrong way has the colours elsewhere.
func itWallpaper(t *testing.T, output string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			c := color.RGBA{255, 0, 0, 255}
			if y >= 32 {
				c = color.RGBA{0, 0, 255, 255}
			}
			img.Set(x, y, c)
		}
	}
	path := t.TempDir() + "/halves.png"
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	png.Encode(f, img)
	f.Close()
	cmd := exec.Command("swaybg", "-o", output, "-i", path, "-m", "stretch")
	if err := cmd.Start(); err != nil {
		t.Fatalf("swaybg: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

// itHalves reports the share of red pixels in the top quarter and of blue
// ones in the bottom quarter of a w x h BGRx frame.
func itHalves(frame []byte, w, h int) (topRed, bottomBlue float64) {
	count := func(y0, y1 int, want func(b, g, r byte) bool) float64 {
		n := 0
		for y := y0; y < y1; y++ {
			for x := range w {
				i := (y*w + x) * 4
				if want(frame[i], frame[i+1], frame[i+2]) {
					n++
				}
			}
		}
		return float64(n) / float64((y1-y0)*w)
	}
	topRed = count(0, h/4, func(b, g, r byte) bool { return r > 200 && g < 50 && b < 50 })
	bottomBlue = count(h-h/4, h, func(b, g, r byte) bool { return b > 200 && g < 50 && r < 50 })
	return topRed, bottomBlue
}

// itUpright records target with the halves wallpaper on and fails unless
// the picture is upright.
func itUpright(t *testing.T, target captureTarget, what string) {
	t.Helper()
	var top, bottom float64
	var frames int
	for deadline := time.Now().Add(6 * time.Second); ; {
		var last []byte
		frames, last, _ = itCaptureFrame(t, target, 700*time.Millisecond)
		if last != nil {
			top, bottom = itHalves(last, target.Width, target.Height)
			if top > 0.9 && bottom > 0.9 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d frames %dx%d, top %.0f%% red, bottom %.0f%% blue: not upright", what, frames, target.Width, target.Height, top*100, bottom*100)
		}
	}
	t.Logf("%s: %d frames %dx%d, top %.0f%% red, bottom %.0f%% blue", what, frames, target.Width, target.Height, top*100, bottom*100)
}

type itFrames struct {
	size, total int
	cur, last   []byte
}

func (f *itFrames) Write(p []byte) (int, error) {
	f.total += len(p)
	for len(p) > 0 {
		take := min(len(p), f.size-len(f.cur))
		f.cur = append(f.cur, p[:take]...)
		p = p[take:]
		if len(f.cur) == f.size {
			f.last, f.cur = f.cur, nil
		}
	}
	return f.total, nil
}

func TestCompositorIntegrationFindsTheSession(t *testing.T) {
	comp := itSetup(t)
	refreshLinuxSession()
	want := map[string]string{"mango": "mango", "sway": "sway", "hyprland": "Hyprland"}[comp]
	if os.Getenv("XDG_SESSION_TYPE") != "wayland" || os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("XDG_CURRENT_DESKTOP") != want {
		t.Fatalf("session: type %q, WAYLAND_DISPLAY %q, desktop %q", os.Getenv("XDG_SESSION_TYPE"), os.Getenv("WAYLAND_DISPLAY"), os.Getenv("XDG_CURRENT_DESKTOP"))
	}
	t.Logf("WAYLAND_DISPLAY=%s DISPLAY=%s SWAYSOCK=%s HYPRLAND_INSTANCE_SIGNATURE=%s MANGO_INSTANCE_SIGNATURE=%s",
		os.Getenv("WAYLAND_DISPLAY"), os.Getenv("DISPLAY"), os.Getenv("SWAYSOCK"), os.Getenv("HYPRLAND_INSTANCE_SIGNATURE"), os.Getenv("MANGO_INSTANCE_SIGNATURE"))
	b := detectWlExtBackend()
	if b == nil || !strings.EqualFold(b.Label(), want) {
		t.Fatalf("backend %v, want %s", b, want)
	}
}

// TestCompositorIntegrationSession runs a tablet session's display: made,
// recorded, turned, recorded again, and removed.
func TestCompositorIntegrationSession(t *testing.T) {
	itSetup(t)
	refreshLinuxSession() // for wlr-randr; newVirtualDisplay does it again
	before := itOutputs(t)
	vd, err := newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay: %v", err)
	}
	target := vd.Target()
	t.Logf("%s: target %+v", vd.Description(), target)
	if target.Kind != captureScreencopy || target.Width != 1280 || target.Height != 800 {
		t.Fatalf("target %+v", target)
	}
	outs := itOutputs(t)
	o, ok := outs[target.OutputName]
	if !ok || !o.Enabled {
		t.Fatalf("wlr-randr does not show %s on: %+v", target.OutputName, outs)
	}
	if w, h := o.mode(); w != 1280 || h != 800 {
		t.Fatalf("%s shows %dx%d", o.Name, w, h)
	}
	// Beside the other displays, not over them.
	for name, other := range outs {
		if name == o.Name || !other.Enabled {
			continue
		}
		ow, oh := other.mode()
		lw, lh := int(1280/o.Scale), int(800/o.Scale) // logical size, at its scale
		if o.Position.X < other.Position.X+int(float64(ow)/other.Scale) && other.Position.X < o.Position.X+lw &&
			o.Position.Y < other.Position.Y+int(float64(oh)/other.Scale) && other.Position.Y < o.Position.Y+lh {
			t.Errorf("%s at %+v overlaps %s at %+v", o.Name, o.Position, name, other.Position)
		}
	}
	frames, red := itCapture(t, target, 2*time.Second)
	t.Logf("recorded %d frames, %.0f%% red", frames, red*100)
	if frames < 5 || red < 0.9 {
		t.Fatalf("recorded %d frames, %.0f%% red: not the compositor's picture", frames, red*100)
	}
	itWallpaper(t, target.OutputName)
	itUpright(t, target, "upright")

	// The user turns the tablet display a quarter in the compositor's
	// settings: the host follows the new size.
	hd := wlExt.held
	if err := hd.Configure(wlExtConfig{ModeW: 1280, ModeH: 800, X: o.Position.X, Y: o.Position.Y, Transform: wlOutputTransform90, Scale: 1}); err != nil {
		t.Fatalf("turning: %v", err)
	}
	waitUntil(t, "the turned display", func() bool {
		target, err = vd.Refresh()
		return err == nil && target.Width == 800 && target.Height == 1280
	})
	itUpright(t, target, "turned a quarter")
	// Upside down: the size stays, so only the picture shows a wrong turn.
	if err := hd.Configure(wlExtConfig{ModeW: 1280, ModeH: 800, X: o.Position.X, Y: o.Position.Y, Transform: 2, Scale: 1}); err != nil {
		t.Fatalf("turning: %v", err)
	}
	waitUntil(t, "the upside-down display", func() bool {
		target, err = vd.Refresh()
		return err == nil && target.Width == 1280 && target.Height == 800
	})
	itUpright(t, target, "turned upside down")

	vd.Close()
	releaseWlExtOnExit()
	wlExt.mu.Lock()
	wlExt.exiting = false // the next test's session
	wlExt.mu.Unlock()
	after := itOutputs(t)
	if o, ok := after[target.OutputName]; ok && o.Enabled {
		t.Fatalf("%s still on after the session: %+v", target.OutputName, o)
	}
	for name, o := range before {
		if a := after[name]; a.Enabled != o.Enabled || a.Position != o.Position {
			t.Errorf("%s changed: %+v, was %+v", name, a, o)
		}
	}
	t.Logf("outputs after: %v", fmt.Sprint(after))
}

// itSession runs a session's display through to removal and returns the
// output's name.
func itSession(t *testing.T) string {
	t.Helper()
	vd, err := newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay: %v", err)
	}
	target := vd.Target()
	if frames, red := itCapture(t, target, time.Second); frames < 3 || red < 0.9 {
		t.Fatalf("recorded %d frames, %.0f%% red", frames, red*100)
	}
	vd.Close()
	itRelease()
	return target.OutputName
}

func itRelease() {
	releaseWlExtOnExit()
	wlExt.mu.Lock()
	wlExt.exiting = false
	wlExt.mu.Unlock()
}

func itMango(t *testing.T) string {
	t.Helper()
	if itSetup(t) != "mango" {
		t.Skip("mango only")
	}
	refreshLinuxSession()
	return os.Getenv("MANGO_INSTANCE_SIGNATURE")
}

func TestCompositorIntegrationMangoAdoptsItsSwitchedOffOutput(t *testing.T) {
	itMango(t)
	// mango's own headless output stands for a user's virtual output, so
	// the host switches its output off rather than destroy both...
	itSession(t)
	n := len(itOutputs(t))
	// ...and the next session takes it up again rather than make another.
	itSession(t)
	if got := itOutputs(t); len(got) != n {
		t.Fatalf("outputs went from %d to %d: %v", n, len(got), got)
	}
}

func TestCompositorIntegrationMangoDestroysItsOnlyHeadlessOutput(t *testing.T) {
	sock := itMango(t)
	// No other headless output: the host destroys its own.
	if err := mangoDispatch(sock, "destroy_all_virtual_output"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "no outputs", func() bool { return len(itOutputs(t)) == 0 })
	name := itSession(t)
	if outs := itOutputs(t); len(outs) != 0 {
		t.Fatalf("%s left behind: %v", name, outs)
	}
}

func TestCompositorIntegrationMangoRemovingTheOutputEndsTheDisplay(t *testing.T) {
	sock := itMango(t)
	vd, err := newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay: %v", err)
	}
	defer itRelease()
	defer vd.Close()
	hd := wlExt.held
	// The user runs `mmsg dispatch destroy_all_virtual_output`.
	if err := mangoDispatch(sock, "destroy_all_virtual_output"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-hd.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("the output's removal was not heard")
	}
	if _, err := vd.Refresh(); err == nil {
		t.Fatal("Refresh found the removed output")
	}
}

// itCursor asks mango where its cursor is.
func itCursor(t *testing.T, sock string) (x, y float64, monitor string) {
	t.Helper()
	x, y, monitor, err := mangoCursor(sock)
	if err != nil {
		t.Fatalf("cursorpos: %v", err)
	}
	return x, y, monitor
}

// itLines collects a command's output lines as they come.
type itLines struct {
	mu    sync.Mutex
	lines []string
	read  int
}

func (l *itLines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		l.lines = append(l.lines, s)
	}
	return len(b), nil
}

// fresh returns the lines that came since the last call.
func (l *itLines) fresh() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.lines[l.read:]
	l.read = len(l.lines)
	return s
}

// itPressed: wev saw a contact begin.
func itPressed(lines []string) bool {
	for _, l := range lines {
		if strings.Contains(l, "zwp_tablet_tool_v2] down") || strings.Contains(l, "wl_touch] down") ||
			(strings.Contains(l, "wl_pointer] button") && strings.Contains(l, "pressed")) {
			return true
		}
	}
	return false
}

var (
	itTouchAt   = regexp.MustCompile(`wl_touch\].*(?:down|motion).*x, y: (-?[\d.]+), (-?[\d.]+)`)
	itPointerAt = regexp.MustCompile(`wl_pointer\].*(?:enter|motion).*x, y: (-?[\d.]+), (-?[\d.]+)`)
)

// TestCompositorIntegrationMangoInputFollowsTheTablet drives the host's own
// uinput devices into mango (in a VM, where /dev/uinput is the guest's) and
// checks that a contact at a point of the tablet lands at that point of the
// Drawsplay output: mango's cursor and a window filling the output (wev)
// must agree with the target.
func TestCompositorIntegrationMangoInputFollowsTheTablet(t *testing.T) {
	if os.Getenv("DS_IT_INPUT") == "" {
		t.Skip("DS_IT_INPUT is not set (needs a /dev/uinput of its own: run in the VM)")
	}
	sock := itMango(t)
	store := newSettingsStore(defaultSettings())
	prevStore := globalSettingsStore
	globalSettingsStore = store
	t.Cleanup(func() { globalSettingsStore = prevStore })

	inj, ok := newInjector().(*linuxInjector)
	if !ok {
		t.Fatal("no uinput injector")
	}
	defer inj.close()
	// mango's device list leaves tablets and touchscreens out: wait for
	// udev to announce them, and for libinput to take them up.
	waitUntil(t, "the Drawsplay devices", func() bool {
		out, _ := exec.Command("sh", "-c", "cat /sys/class/input/event*/device/name").Output()
		return strings.Contains(string(out), mangoPenDevice) && strings.Contains(string(out), mangoTouchDevice)
	})
	time.Sleep(500 * time.Millisecond)

	vd, err := newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay: %v", err)
	}
	defer itRelease()
	defer vd.Close()
	target := vd.Target()
	setActiveTarget(&target)
	defer setActiveTarget(nil)
	t.Logf("target %s rect %+v in desktop %d,%d %dx%d, tablet mapped %v, touch mapped %v", target.OutputName, target.Rect, target.DesktopX, target.DesktopY, target.DesktopWidth, target.DesktopHeight, target.TabletMapped, touchMapped.Load())

	var wev itLines
	cmd := exec.Command("stdbuf", "-oL", "wev") // a line at a time
	cmd.Stdout, cmd.Stderr = &wev, &wev
	if err := cmd.Start(); err != nil {
		t.Fatalf("wev: %v", err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	waitUntil(t, "wev's window", func() bool {
		r, err := mangoCall(sock, "get all-clients")
		return err == nil && strings.Contains(string(r), "wev")
	})
	time.Sleep(500 * time.Millisecond) // fullscreen, configured
	wev.fresh()

	r := target.Rect
	path := [][2]float64{{0.2, 0.3}, {0.5, 0.5}, {0.8, 0.7}}
	type inputCase struct {
		name     string
		tool     string
		gestures bool
	}
	var cases []inputCase
	for range 3 { // again: libinput learns from each contact
		cases = append(cases,
			// Fingers first: after the pen, palm rejection holds them back.
			inputCase{"finger on the pen device", "finger", false},
			inputCase{"finger on the touch device", "finger", true},
			inputCase{"pen", "stylus", true})
	}
	for _, c := range cases {
		if c.tool != "stylus" {
			time.Sleep(penGateHold) // past palm rejection
		}
		t.Run(c.name, func(t *testing.T) {
			s := store.get()
			s.TouchGestures = c.gestures
			store.update(s)
			t.Logf("touch device in use: %v", c.tool == "finger" && inj.useTouchDevice())
			for i, p := range path {
				action := "move"
				if i == 0 {
					action = "down"
				}
				inj.inject(&packet{Action: action, ToolType: c.tool, X: float32(p[0] * 1000), Y: float32(p[1] * 1000), Width: 1000, Height: 1000, Pressure: 0.5})
				time.Sleep(200 * time.Millisecond)
				wantX, wantY := float64(r.X)+p[0]*float64(r.W), float64(r.Y)+p[1]*float64(r.H)
				x, y, mon := itCursor(t, sock)
				lines := wev.fresh()
				t.Logf("%s at (%.1f, %.1f): cursor (%.1f, %.1f) on %s, want (%.1f, %.1f)", action, p[0], p[1], x, y, mon, wantX, wantY)
				for _, l := range lines {
					t.Logf("    wev: %s", strings.TrimSpace(l))
				}
				// What the window saw, in its own coordinates.
				sx, sy := p[0]*float64(r.W), p[1]*float64(r.H)
				seen := false
				for _, l := range lines {
					m := itTouchAt.FindStringSubmatch(l)
					if m == nil {
						m = itPointerAt.FindStringSubmatch(l)
					}
					if m == nil {
						continue
					}
					gx, _ := strconv.ParseFloat(m[1], 64)
					gy, _ := strconv.ParseFloat(m[2], 64)
					seen = true
					if math.Abs(gx-sx) > 3 || math.Abs(gy-sy) > 3 {
						t.Errorf("%s at (%.1f, %.1f): the window got (%.1f, %.1f), want (%.1f, %.1f)", action, p[0], p[1], gx, gy, sx, sy)
					}
				}
				if !seen {
					t.Errorf("%s at (%.1f, %.1f): the window got no position", action, p[0], p[1])
				}
				if i == 0 && !itPressed(lines) {
					t.Errorf("down at (%.1f, %.1f): the window got no press (tablet down, touch down or button press)", p[0], p[1])
				}
			}
			inj.inject(&packet{Action: "up", ToolType: c.tool, X: 800, Y: 700, Width: 1000, Height: 1000})
			time.Sleep(200 * time.Millisecond)
			for _, l := range wev.fresh() {
				t.Logf("    wev: %s", strings.TrimSpace(l))
			}
		})
	}
}

// TestCompositorIntegrationMangoInputFixAddsTheRules starts from a mango
// without DrawSplay's device rules (run.sh norules): the setup checklist's
// fix adds them and reloads mango's configuration, and mapping the tablet
// again finds both devices on the Drawsplay output.
func TestCompositorIntegrationMangoInputFixAddsTheRules(t *testing.T) {
	if os.Getenv("DS_IT_INPUT") == "" {
		t.Skip("DS_IT_INPUT is not set (needs a /dev/uinput of its own: run in the VM)")
	}
	sock := itMango(t)
	if mangoConfigHasRule(sock, mangoPenDevice) {
		t.Skip("mango's configuration has the rules already (run.sh norules)")
	}
	store := newSettingsStore(defaultSettings())
	prevStore := globalSettingsStore
	globalSettingsStore = store
	t.Cleanup(func() { globalSettingsStore = prevStore })
	inj, ok := newInjector().(*linuxInjector)
	if !ok {
		t.Fatal("no uinput injector")
	}
	defer inj.close()
	waitUntil(t, "the Drawsplay devices", func() bool {
		out, _ := exec.Command("sh", "-c", "cat /sys/class/input/event*/device/name").Output()
		return strings.Contains(string(out), mangoPenDevice) && strings.Contains(string(out), mangoTouchDevice)
	})
	time.Sleep(500 * time.Millisecond)

	vd, err := newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay: %v", err)
	}
	defer itRelease()
	if target := vd.Target(); target.TabletMapped || touchMapped.Load() {
		t.Fatalf("mapped without rules: tablet %v, touch %v", target.TabletMapped, touchMapped.Load())
	}
	item, shown := touchSetupItem(store.get())
	if !shown || item.OK || item.Fix != setupFixTouchMapping {
		t.Fatalf("checklist item = %+v, shown %v", item, shown)
	}
	msg, err := mangoAddDeviceRules(sock)
	if err != nil {
		t.Fatalf("mangoAddDeviceRules: %v", err)
	}
	t.Log(msg)
	conf, _ := os.ReadFile(mangoConfigFile(sock))
	t.Logf("config now:\n%s", conf)
	// What the fix's video restart does: a new session on the same output.
	vd.Close()
	time.Sleep(300 * time.Millisecond)
	vd, err = newVirtualDisplay(videoOptions{Width: 1280, Height: 800, FPS: 30})
	if err != nil {
		t.Fatalf("newVirtualDisplay after the fix: %v", err)
	}
	defer vd.Close()
	target := vd.Target()
	if !target.TabletMapped || !touchMapped.Load() {
		t.Fatalf("after the fix: tablet mapped %v, touch mapped %v (%v)", target.TabletMapped, touchMapped.Load(), lastTouchMapping.Load())
	}
	if item, _ := touchSetupItem(store.get()); !item.OK {
		t.Fatalf("checklist item after the fix = %+v", item)
	}
	// Where the fingers then land is TestCompositorIntegrationMangoInputFollowsTheTablet's
	// business (run.sh rules).
	setActiveTarget(&target)
	defer setActiveTarget(nil)
	if !inj.useTouchDevice() {
		t.Fatal("fingers do not use the touch device after the fix")
	}
}
