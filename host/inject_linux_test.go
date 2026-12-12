//go:build linux

package main

import (
	"golang.org/x/sys/unix"
	"math"
	"testing"
	"unsafe"
)

// xServerPixel is the X screen pixel an absolute axis value lands on with
// no transformation matrix: xf86-input-libinput scales the 0..absRange axis
// to 0..0xffffff, and the X server scales that to the screen.
func xServerPixel(v int32, length int) int {
	libinput := float64(v) * 0xffffff / (absRange + 1)
	return int(math.Floor(libinput * float64(length) / 0x1000000))
}

func TestTabletAbsCoordsSpanTheDeviceByDefault(t *testing.T) {
	extended := displayRect{X: 1920, W: 1920, H: 1080}
	for _, target := range []*captureTarget{
		nil,
		{Kind: captureX11Grab}, // mirror
		{Kind: capturePipeWire, Rect: extended},
		{Kind: captureDDAGrab, Rect: extended, DesktopWidth: 3840, DesktopHeight: 1080},
		{Kind: captureX11Grab, Rect: extended, DesktopWidth: 3840, DesktopHeight: 1080, TabletMapped: true},
		{Kind: captureX11Grab, Rect: extended}, // screen size unknown
	} {
		for _, n := range []float64{-0.5, 0, 0.3, 0.5, 0.999, 1, 1.5} {
			x, y := tabletAbsCoords(n, 1-n, target)
			wantX, wantY := int32(clamp01(n)*absRange), int32(clamp01(1-n)*absRange)
			if x != wantX || y != wantY {
				t.Errorf("tabletAbsCoords(%v, %v, %+v) = %d, %d; want %d, %d", n, 1-n, target, x, y, wantX, wantY)
			}
		}
	}
}

func TestTabletAbsCoordsAimAtTheX11ExtendedDisplay(t *testing.T) {
	for _, target := range []captureTarget{
		{Rect: displayRect{X: 1920, Y: 0, W: 1920, H: 1080}, DesktopWidth: 3840, DesktopHeight: 1080},
		{Rect: displayRect{X: 0, Y: 0, W: 2960, H: 1848}, DesktopWidth: 4880, DesktopHeight: 1848},
		{Rect: displayRect{X: 100, Y: 1080, W: 1280, H: 800}, DesktopWidth: 1920, DesktopHeight: 1880},
		{Rect: displayRect{X: 4480, Y: 200, W: 2960, H: 1848}, DesktopWidth: 7440, DesktopHeight: 2048},
	} {
		target.Kind = captureX11Grab
		r := target.Rect
		for _, k := range []int{0, 1, r.W / 3, r.W / 2, r.W - 2, r.W - 1} {
			x, _ := tabletAbsCoords(float64(k)/float64(r.W-1), 0, &target)
			if got := xServerPixel(x, target.DesktopWidth); got != r.X+k {
				t.Errorf("%+v: column %d lands on screen x %d, want %d", r, k, got, r.X+k)
			}
		}
		for _, k := range []int{0, 1, r.H / 3, r.H / 2, r.H - 2, r.H - 1} {
			_, y := tabletAbsCoords(0, float64(k)/float64(r.H-1), &target)
			if got := xServerPixel(y, target.DesktopHeight); got != r.Y+k {
				t.Errorf("%+v: row %d lands on screen y %d, want %d", r, k, got, r.Y+k)
			}
		}
		// Positions past the tablet's edges stay on the display's edges.
		x, y := tabletAbsCoords(-0.25, 1.25, &target)
		if gx, gy := xServerPixel(x, target.DesktopWidth), xServerPixel(y, target.DesktopHeight); gx != r.X || gy != r.Y+r.H-1 {
			t.Errorf("%+v: out-of-range touch lands on %d,%d", r, gx, gy)
		}
	}
}

func TestX11ScreenAbsStaysInRange(t *testing.T) {
	if got := x11ScreenAbs(3000, 10, 1920, 1); got != absRange {
		t.Errorf("x11ScreenAbs right of the screen = %d, want %d", got, absRange)
	}
	if got := x11ScreenAbs(-10, 20, 1920, 0); got != 0 {
		t.Errorf("x11ScreenAbs left of the screen = %d, want 0", got)
	}
}

func TestInjectTouchTracksSlotsAndContacts(t *testing.T) {
	var l linuxInjector
	l.touchFd = -1 // writes fail harmlessly; only slot state is checked
	pkt := func(action string, id int) *packet {
		return &packet{Action: action, PointerID: id, X: 10, Y: 10, Width: 100, Height: 100}
	}
	l.injectTouch(pkt("down", 7))
	l.injectTouch(pkt("pointer_down", 9))
	if l.touch.activeCt != 2 {
		t.Fatalf("active contacts = %d, want 2", l.touch.activeCt)
	}
	if s0, _ := l.touch.slotFor(7); s0 != 0 {
		t.Errorf("pointer 7 slot = %d, want 0", s0)
	}
	l.injectTouch(pkt("move", 3)) // unknown pointer: ignored
	if l.touch.activeCt != 2 {
		t.Errorf("stale move changed contacts: %d", l.touch.activeCt)
	}
	l.injectTouch(pkt("pointer_up", 7))
	l.injectTouch(pkt("up", 9))
	if l.touch.activeCt != 0 {
		t.Errorf("active contacts after release = %d, want 0", l.touch.activeCt)
	}
	l.injectTouch(pkt("down", 1))
	l.injectTouch(pkt("cancel", 1))
	if l.touch.activeCt != 0 || l.touch.used[0] {
		t.Errorf("cancel left contacts down: %+v", l.touch)
	}
}

// Tests must never write the user's real compositor settings.
func init() {
	setTouchscreenOutput = func(x11TabletCompositor, monitorSpec) error { return nil }
	kwinSetTouchOutput = func(string) error { return nil }
}

// injectedFrames runs packets through a pen-only injector and returns the
// frames it wrote, split at each SYN_REPORT.
func injectedFrames(t *testing.T, pkts ...*packet) [][]inputEvent {
	t.Helper()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(p[0])
	defer unix.Close(p[1])
	l := &linuxInjector{fd: p[1], kbFd: -1, touchFd: -1}
	for _, pkt := range pkts {
		l.inject(pkt)
	}
	buf := make([]byte, 1<<16)
	n, err := unix.Read(p[0], buf)
	if err != nil {
		t.Fatal(err)
	}
	size := int(unsafe.Sizeof(inputEvent{}))
	var frames [][]inputEvent
	var cur []inputEvent
	for off := 0; off+size <= n; off += size {
		ev := *(*inputEvent)(unsafe.Pointer(&buf[off]))
		if ev.typ == evSyn {
			frames = append(frames, cur)
			cur = nil
			continue
		}
		cur = append(cur, ev)
	}
	return frames
}

func frameValue(f []inputEvent, typ, code uint16) (int32, bool) {
	for _, ev := range f {
		if ev.typ == typ && ev.code == code {
			return ev.value, true
		}
	}
	return 0, false
}

// A contact that brings the tool into range comes first as a hover at no
// pressure, then as the press: libinput would otherwise take the pressure
// for the pen's resting pressure and drop later tip downs.
func TestInjectBringsTheToolIntoRangeHovering(t *testing.T) {
	setActiveTarget(nil)
	for _, tool := range []string{"finger", "stylus"} {
		frames := injectedFrames(t,
			&packet{Action: "down", ToolType: tool, X: 50, Y: 50, Width: 100, Height: 100, Pressure: 0.5},
			&packet{Action: "move", ToolType: tool, X: 60, Y: 50, Width: 100, Height: 100, Pressure: 0.5},
			&packet{Action: "up", ToolType: tool, X: 60, Y: 50, Width: 100, Height: 100})
		if len(frames) != 4 {
			t.Fatalf("%s: %d frames, want 4 (hover, press, move, lift): %v", tool, len(frames), frames)
		}
		hover, press := frames[0], frames[1]
		if v, ok := frameValue(hover, evKey, btnToolPen); !ok || v != 1 {
			t.Errorf("%s: the hover frame does not bring the pen into range: %v", tool, hover)
		}
		if v, ok := frameValue(hover, evAbs, absPressure); !ok || v != 0 {
			t.Errorf("%s: hover pressure %d, want 0", tool, v)
		}
		if _, ok := frameValue(hover, evKey, btnTouch); ok {
			t.Errorf("%s: the hover frame touches: %v", tool, hover)
		}
		if x, ok := frameValue(hover, evAbs, absX); !ok || x != absRange/2 {
			t.Errorf("%s: hover x %d, want %d", tool, x, absRange/2)
		}
		if _, ok := frameValue(press, evKey, btnToolPen); ok {
			t.Errorf("%s: the press frame brings the pen into range again", tool)
		}
		if v, _ := frameValue(press, evKey, btnTouch); v != 1 {
			t.Errorf("%s: the press frame does not touch: %v", tool, press)
		}
		if v, _ := frameValue(press, evAbs, absPressure); v <= 0 {
			t.Errorf("%s: press pressure %d", tool, v)
		}
		// A pen already hovering presses in one frame.
		frames = injectedFrames(t,
			&packet{Action: "hover_move", ToolType: tool, X: 50, Y: 50, Width: 100, Height: 100},
			&packet{Action: "down", ToolType: tool, X: 50, Y: 50, Width: 100, Height: 100, Pressure: 0.5})
		if len(frames) != 2 {
			t.Errorf("%s: hover then press wrote %d frames, want 2: %v", tool, len(frames), frames)
		}
	}
}

// mango without a device rule spreads the tablet over its whole layout,
// which need not start at 0,0: the injector aims at the output within it.
func TestTabletAbsCoordsAimWithinMangosLayout(t *testing.T) {
	for _, target := range []captureTarget{
		{Rect: displayRect{X: 2304, Y: 0, W: 1280, H: 800}, DesktopWidth: 3584, DesktopHeight: 1080},
		{Rect: displayRect{X: 0, Y: 0, W: 1280, H: 800}, DesktopX: -1920, DesktopWidth: 3200, DesktopHeight: 1080},
		{Rect: displayRect{X: 100, Y: -800, W: 1280, H: 800}, DesktopY: -800, DesktopWidth: 1920, DesktopHeight: 1880},
	} {
		target.Kind = captureScreencopy
		r := target.Rect
		for _, k := range []int{0, 1, r.W / 2, r.W - 1} {
			x, _ := tabletAbsCoords(float64(k)/float64(r.W-1), 0, &target)
			if got := target.DesktopX + xServerPixel(x, target.DesktopWidth); got != r.X+k {
				t.Errorf("%+v: column %d lands on x %d, want %d", target, k, got, r.X+k)
			}
		}
		for _, k := range []int{0, r.H / 2, r.H - 1} {
			_, y := tabletAbsCoords(0, float64(k)/float64(r.H-1), &target)
			if got := target.DesktopY + xServerPixel(y, target.DesktopHeight); got != r.Y+k {
				t.Errorf("%+v: row %d lands on y %d, want %d", target, k, got, r.Y+k)
			}
		}
		// Mapped, the tablet spans the output itself.
		target.TabletMapped = true
		if x, y := tabletAbsCoords(0.5, 0.5, &target); x != absRange/2 || y != absRange/2 {
			t.Errorf("%+v: mapped middle = %d,%d", target, x, y)
		}
	}
}
