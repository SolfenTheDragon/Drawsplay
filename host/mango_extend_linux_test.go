//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMango answers mango's IPC as mango 0.19 does: one command per line,
// one line of JSON back, then the connection closes. Its virtual output
// dispatches add and remove heads of om.
type fakeMango struct {
	mu      sync.Mutex
	om      *fakeOutputMgmt
	devices []mangoJSONDevice
	cmds    []string
}

func (m *fakeMango) serve(c net.Conn) {
	defer c.Close()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return
	}
	cmd := strings.TrimSuffix(line, "\n")
	m.mu.Lock()
	m.cmds = append(m.cmds, cmd)
	om := m.om
	devices := m.devices
	m.mu.Unlock()
	reply := `{"success":true}`
	switch cmd {
	case "dispatch create_virtual_output,Drawsplay":
		om.add(fakeHeadlessHead("Drawsplay", true))
	case "dispatch destroy_all_virtual_output":
		om.remove(func(h *fakeWlrHead) bool { return h.headless })
	case "get version":
		reply = `{"version":"0.19.14"}`
	case "get all-devices":
		data, _ := json.Marshal(map[string]any{"devices": devices})
		reply = string(data)
	default:
		if !strings.HasPrefix(cmd, "dispatch ") {
			reply = `{"error":"unknown command"}`
		} else {
			reply = `{"error":"unknown function"}`
		}
	}
	c.Write([]byte(reply + "\n"))
}

func (m *fakeMango) takeCmds() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmds := m.cmds
	m.cmds = nil
	return cmds
}

// mangoFixture runs a fake mango with heads, its IPC socket in
// MANGO_INSTANCE_SIGNATURE, and returns the detected backend.
func mangoFixture(t *testing.T, heads ...*fakeWlrHead) (mangoBackend, *fakeMango, *fakeOutputMgmt) {
	t.Helper()
	dir := shortTempDir(t)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("SWAYSOCK", "")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	sock := filepath.Join(dir, "mango-1.sock")
	f := newFakeWl(t)
	om := f.serveOutputMgmt(heads...)
	m := &fakeMango{om: om}
	serveUnix(t, sock, m.serve)
	t.Setenv("MANGO_INSTANCE_SIGNATURE", sock)
	prev := mangoDialWayland
	mangoDialWayland = func() (*wlConn, error) { return f.connect(), nil }
	t.Cleanup(func() { mangoDialWayland = prev })
	b, ok := detectWlExtBackend().(mangoBackend)
	if !ok || b.sock != sock {
		t.Fatalf("MANGO_INSTANCE_SIGNATURE did not select mango: %v", detectWlExtBackend())
	}
	if got := m.takeCmds(); len(got) == 0 || got[0] != "get version" {
		t.Fatalf("detection asked %q", got)
	}
	return b, m, om
}

func TestMangoBackendMakesConfiguresAndRemovesItsOutput(t *testing.T) {
	b, m, om := mangoFixture(t, fakeDRMHead("eDP-1", 2560, 1600, 1.25))
	hd, err := b.Create(2960, 1848)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := m.takeCmds(); fmt.Sprint(got) != "[dispatch create_virtual_output,Drawsplay]" {
		t.Fatalf("commands = %q", got)
	}
	if hd.Name() != "Drawsplay" || hd.Target() != (captureTarget{Kind: captureScreencopy, OutputName: "Drawsplay"}) {
		t.Fatalf("output %q, target %+v", hd.Name(), hd.Target())
	}
	st, err := hd.State()
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := st.output("eDP-1"); o.Virtual || !o.Active || o.Rect != (displayRect{W: 2048, H: 1280}) {
		t.Fatalf("eDP-1 = %+v", o)
	}
	if o, _ := st.output("Drawsplay"); !o.Virtual || !o.Active || o.ModeW != 1920 {
		t.Fatalf("Drawsplay = %+v", o)
	}

	// Turned a quarter and scaled, right of the laptop's screen.
	err = hd.Configure(wlExtConfig{ModeW: 1848, ModeH: 2960, X: 2048, Y: 0, Transform: wlOutputTransform90, Scale: 1.5})
	if err != nil {
		t.Fatalf("Configure: %v", err)
	}
	want := []fakeWlrApplied{
		{Name: "Drawsplay", Enabled: true, Mode: "1848x2960@60000", Pos: "2048,0", Transform: 1, Scale: 1.5, Look: true},
		{Name: "eDP-1", Enabled: true},
	}
	if applied := om.takeApplied(); len(applied) != 1 || fmt.Sprint(applied[0]) != fmt.Sprint(want) {
		t.Fatalf("applied %+v\nwant %+v", applied, want)
	}
	st, _ = hd.State()
	o, _ := st.output("Drawsplay")
	if w, h := o.upright(); w != 2960 || h != 1848 || o.Rect != (displayRect{X: 2048, W: 1973, H: 1232}) {
		t.Fatalf("Drawsplay after Configure = %+v", o)
	}
	select {
	case <-hd.Changed():
	case <-time.After(5 * time.Second):
		t.Fatal("no change heard")
	}

	// The pen follows a device rule naming it; a type rule does not count.
	m.mu.Lock()
	m.devices = []mangoJSONDevice{
		{Name: "Drawsplay Pen", Identifier: "7504:20548:Drawsplay Pen", Matched: true, MatchedRule: "Drawsplay Pen"},
		{Name: "Drawsplay Touch", Identifier: "7504:20550:Drawsplay Touch", Matched: true, MatchedRule: "touch"},
	}
	m.mu.Unlock()
	if err := hd.MapTablet(); err != nil {
		t.Fatalf("MapTablet: %v", err)
	}
	if touchMapped.Load() {
		t.Fatal("touch counted as mapped by a type rule")
	}
	m.mu.Lock()
	m.devices = []mangoJSONDevice{
		{Name: "Drawsplay Pen", Identifier: "7504:20548:Drawsplay Pen"},
		{Name: "Drawsplay Touch", Identifier: "7504:20550:Drawsplay Touch", Matched: true, MatchedRule: "7504:20550:Drawsplay Touch"},
	}
	m.mu.Unlock()
	if err := hd.MapTablet(); err == nil || !strings.Contains(err.Error(), "device_rule=name:Drawsplay Pen,monitor:Drawsplay") {
		t.Fatalf("MapTablet without a pen rule: %v", err)
	}
	if !touchMapped.Load() {
		t.Fatal("touch not counted as mapped by its identifier's rule")
	}
	m.takeCmds()

	// The only headless output: destroyed, and the laptop's screen comes
	// back on.
	if err := hd.Remove(nil, "eDP-1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := m.takeCmds(); fmt.Sprint(got) != "[dispatch destroy_all_virtual_output]" {
		t.Fatalf("commands = %q", got)
	}
	want = []fakeWlrApplied{{Name: "eDP-1", Enabled: true}}
	if applied := om.takeApplied(); len(applied) != 1 || fmt.Sprint(applied[0]) != fmt.Sprint(want) {
		t.Fatalf("applied %+v\nwant %+v", applied, want)
	}
	select {
	case <-hd.Closed():
	default:
		t.Fatal("removed output not closed")
	}
}

func TestMangoBackendSparesTheUsersHeadlessOutputs(t *testing.T) {
	// A dead host process left its output switched off, next to one the
	// user made for streaming.
	b, m, om := mangoFixture(t, fakeDRMHead("DP-1", 2560, 1440, 1), fakeHeadlessHead("HEADLESS-1", true), fakeHeadlessHead("Drawsplay", false))
	hd, err := b.Create(2960, 1848)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := m.takeCmds(); len(got) != 0 {
		t.Fatalf("adopting ran %q", got)
	}
	st, _ := hd.State()
	if o, ok := st.output("Drawsplay"); !ok || o.Active || !o.Virtual {
		t.Fatalf("adopted output = %+v", o)
	}
	if err := hd.Configure(wlExtConfig{ModeW: 2960, ModeH: 1848, X: -2960, Y: 0, Scale: 1}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if st, _ := hd.State(); !st.Outputs[0].Active || st.Outputs[0].Name != "DP-1" {
		t.Fatalf("state = %+v", st)
	}
	om.takeApplied()

	if err := hd.Remove(nil, ""); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := m.takeCmds(); len(got) != 0 {
		t.Fatalf("removing ran %q", got)
	}
	want := []fakeWlrApplied{
		{Name: "DP-1", Enabled: true},
		{Name: "Drawsplay"},
		{Name: "HEADLESS-1", Enabled: true},
	}
	if applied := om.takeApplied(); len(applied) != 1 || fmt.Sprint(applied[0]) != fmt.Sprint(want) {
		t.Fatalf("applied %+v\nwant %+v", applied, want)
	}
}

func TestMangoOutputClosesWhenMangoRemovesIt(t *testing.T) {
	b, _, om := mangoFixture(t, fakeDRMHead("eDP-1", 1920, 1080, 1))
	hd, err := b.Create(1920, 1080)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-hd.Closed():
		t.Fatal("closed while present")
	default:
	}
	// `mmsg dispatch destroy_all_virtual_output` typed by the user.
	om.remove(func(h *fakeWlrHead) bool { return h.headless })
	select {
	case <-hd.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("not closed after mango removed the output")
	}
	if _, err := hd.State(); err != nil {
		t.Fatal(err)
	}
}

func TestMangoCreateFailsWhenNoOutputAppears(t *testing.T) {
	b, m, _ := mangoFixture(t, fakeDRMHead("eDP-1", 1920, 1080, 1))
	m.mu.Lock()
	m.om = &fakeOutputMgmt{f: m.om.f, configs: map[uint32]*fakeWlrConfig{}} // a mango that makes nothing
	m.mu.Unlock()
	prev := mangoCreateWait
	mangoCreateWait = 100 * time.Millisecond
	t.Cleanup(func() { mangoCreateWait = prev })
	if _, err := b.Create(1920, 1080); err == nil || !strings.Contains(err.Error(), "did not create") {
		t.Fatalf("Create = %v", err)
	}
}

func TestMangoIPCErrors(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "mango.sock")
	serveUnix(t, sock, (&fakeMango{}).serve)
	if err := mangoDispatch(sock, "no_such_function"); err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("dispatch = %v", err)
	}
	if _, err := mangoCall(sock, "get version\ndispatch quit"); err == nil {
		t.Fatal("a command with a newline was sent")
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("MANGO_INSTANCE_SIGNATURE", filepath.Join(dir, "missing.sock"))
	if mangoSocket() != "" {
		t.Fatal("a missing socket was accepted")
	}
}
