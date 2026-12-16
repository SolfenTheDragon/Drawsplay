//go:build linux

package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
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
	mu     sync.Mutex
	om     *fakeOutputMgmt
	cursor string // get cursorpos's answer
	cmds   []string
	// noReload makes reload_config fail as an older mango without it does.
	noReload bool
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
	cursor := m.cursor
	noReload := m.noReload
	m.mu.Unlock()
	reply := `{"success":true}`
	switch cmd {
	case "dispatch create_virtual_output,Drawsplay":
		om.add(fakeHeadlessHead("Drawsplay", true))
	case "dispatch destroy_all_virtual_output":
		om.remove(func(h *fakeWlrHead) bool { return h.headless })
	case "dispatch reload_config":
		if noReload {
			reply = `{"error":"unknown function"}`
		}
	case "get version":
		reply = `{"version":"0.19.14"}`
	case "get cursorpos":
		reply = cursor
		if reply == "" {
			reply = `{"x":0,"y":0,"monitor":"eDP-1"}`
		}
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

	// The pen's rule is tried by hovering the pen at the tablet's middle:
	// mapped, mango's cursor lands at the output's middle.
	home := t.TempDir()
	t.Setenv("HOME", home)
	conf := filepath.Join(home, ".config", "mango", "config.conf")
	os.MkdirAll(filepath.Dir(conf), 0o755)
	var hovers []string
	prevHover := hoverPen
	hoverPen = func(x, y int32) (func(), bool) {
		hovers = append(hovers, fmt.Sprintf("in %d,%d", x, y))
		return func() { hovers = append(hovers, "out") }, true
	}
	t.Cleanup(func() { hoverPen = prevHover })
	prevWait := mangoProbeWait
	mangoProbeWait = 100 * time.Millisecond
	t.Cleanup(func() { mangoProbeWait = prevWait })
	m.mu.Lock()
	m.cursor = `{"x":3034.5,"y":616,"monitor":"Drawsplay"}`
	m.mu.Unlock()
	os.WriteFile(conf, []byte("device_rule=type:touch,monitor:Drawsplay\n"), 0o644)
	if err := hd.MapTablet(); err != nil {
		t.Fatalf("MapTablet: %v", err)
	}
	if fmt.Sprint(hovers) != fmt.Sprintf("[in %d,%d out]", absRange/2, absRange/2) {
		t.Fatalf("hovers = %q", hovers)
	}
	if touchMapped.Load() {
		t.Fatal("touch counted as mapped by a type rule")
	}
	// The touch rule may sit in a sourced file and name the identifier.
	os.WriteFile(conf, []byte("# device_rule=name:Drawsplay Touch,monitor:Drawsplay\nsource=./input.conf\n"), 0o644)
	os.WriteFile(filepath.Join(filepath.Dir(conf), "input.conf"), []byte("  device_rule = name:7504:20550:Drawsplay Touch, monitor:Drawsplay\n"), 0o644)
	if err := hd.MapTablet(); err != nil {
		t.Fatalf("MapTablet: %v", err)
	}
	if !touchMapped.Load() {
		t.Fatal("touch not counted as mapped by its identifier's rule")
	}
	// Unmapped, the pen spans the layout: the cursor lands elsewhere, and
	// fingers stay on the pen whatever the configuration says.
	m.mu.Lock()
	m.cursor = `{"x":2010.5,"y":616,"monitor":"Virtual-1"}`
	m.mu.Unlock()
	if err := hd.MapTablet(); err == nil || !strings.Contains(err.Error(), "device_rule=name:Drawsplay Pen,monitor:Drawsplay") {
		t.Fatalf("MapTablet without a pen rule: %v", err)
	}
	if touchMapped.Load() {
		t.Fatal("touch counted as mapped while the pen is not")
	}
	// The touch rule is there, so the note blames the pen's.
	if n := lastTouchMapping.Load(); n == nil || n.Label != "mango" || n.Err == nil || !strings.Contains(n.Err.Error(), "pen's device rule") {
		t.Fatalf("touch note with only the touch rule = %+v", n)
	}
	// Neither rule: the note names both.
	os.WriteFile(conf, nil, 0o644)
	if err := hd.MapTablet(); err == nil {
		t.Fatal("MapTablet without rules worked")
	}
	if n := lastTouchMapping.Load(); n == nil || n.Err == nil ||
		!strings.Contains(n.Err.Error(), "device_rule=name:Drawsplay Pen,monitor:Drawsplay` and `device_rule=name:Drawsplay Touch,monitor:Drawsplay") {
		t.Fatalf("touch note without rules = %+v", n)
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

// mangoConfigFixture runs a fake mango whose socket names pid, with HOME a
// fresh directory and mango started as args.
func mangoConfigFixture(t *testing.T, pid int, args ...string) (sock, home string, m *fakeMango) {
	t.Helper()
	dir := shortTempDir(t)
	sock = filepath.Join(dir, fmt.Sprintf("mango-%d.sock", pid))
	m = &fakeMango{}
	serveUnix(t, sock, m.serve)
	home = t.TempDir()
	t.Setenv("HOME", home)
	prevCmd, prevSys := procCmdline, mangoSystemConfig
	procCmdline = func(p int) []string {
		if p == pid {
			return append([]string{"mango"}, args...)
		}
		return nil
	}
	mangoSystemConfig = filepath.Join(t.TempDir(), "system.conf")
	t.Cleanup(func() { procCmdline, mangoSystemConfig = prevCmd, prevSys })
	return sock, home, m
}

func TestMangoAddDeviceRulesAddsWhatIsMissingAndReloads(t *testing.T) {
	sock, home, m := mangoConfigFixture(t, 4242)
	conf := filepath.Join(home, ".config", "mango", "config.conf")
	os.MkdirAll(filepath.Dir(conf), 0o755)
	os.WriteFile(conf, []byte("bind=SUPER,r,reload_config\ndevice_rule=name:Drawsplay Pen,monitor:Drawsplay\n"), 0o644)
	msg, err := mangoAddDeviceRules(sock)
	if err != nil {
		t.Fatalf("mangoAddDeviceRules: %v", err)
	}
	if !strings.Contains(msg, conf) {
		t.Fatalf("message %q does not name %s", msg, conf)
	}
	data, _ := os.ReadFile(conf)
	if strings.Count(string(data), "device_rule=name:Drawsplay Pen") != 1 || !strings.HasSuffix(string(data), "device_rule=name:Drawsplay Touch,monitor:Drawsplay\n") {
		t.Fatalf("config =\n%s", data)
	}
	if got := m.takeCmds(); fmt.Sprint(got) != "[dispatch reload_config]" {
		t.Fatalf("commands = %q", got)
	}
	// Again: nothing to add, but mango reloads all the same.
	msg, err = mangoAddDeviceRules(sock)
	if err != nil || !strings.Contains(msg, "already maps") {
		t.Fatalf("second run = %q, %v", msg, err)
	}
	if again, _ := os.ReadFile(conf); string(again) != string(data) {
		t.Fatalf("second run changed the config:\n%s", again)
	}
	if got := m.takeCmds(); fmt.Sprint(got) != "[dispatch reload_config]" {
		t.Fatalf("second run's commands = %q", got)
	}
}

func TestMangoAddDeviceRulesFollowsTheConfigMangoLoaded(t *testing.T) {
	// -c with a path relative to where mango started.
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "my.conf"), []byte("source=rules.conf\n"), 0o644)
	t.Chdir(work)
	pid := os.Getpid() // /proc/<pid>/cwd is work
	sock, home, _ := mangoConfigFixture(t, pid, "-c", "my.conf")
	if _, err := mangoAddDeviceRules(sock); err != nil {
		t.Fatalf("mangoAddDeviceRules: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(work, "my.conf")); strings.Count(string(data), "device_rule=") != 2 {
		t.Fatalf("my.conf =\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "mango", "config.conf")); err == nil {
		t.Fatal("the user's default config was written as well")
	}
}

func TestMangoAddDeviceRulesStartsFromTheSystemConfig(t *testing.T) {
	sock, home, _ := mangoConfigFixture(t, 4242)
	os.WriteFile(mangoSystemConfig, []byte("bind=SUPER,r,reload_config\n"), 0o644)
	if _, err := mangoAddDeviceRules(sock); err != nil {
		t.Fatalf("mangoAddDeviceRules: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".config", "mango", "config.conf"))
	if err != nil || !strings.HasPrefix(string(data), "bind=SUPER,r,reload_config\n") || strings.Count(string(data), "device_rule=") != 2 {
		t.Fatalf("user config = %q, %v", data, err)
	}
	if sys, _ := os.ReadFile(mangoSystemConfig); strings.Contains(string(sys), "device_rule") {
		t.Fatal("the system config was changed")
	}
}

func TestMangoAddDeviceRulesLeavesTOMLAlone(t *testing.T) {
	sock, home, m := mangoConfigFixture(t, 4242)
	toml := filepath.Join(home, ".config", "mango", "config.toml")
	os.MkdirAll(filepath.Dir(toml), 0o755)
	os.WriteFile(toml, []byte("[global]\n"), 0o644)
	if _, err := mangoAddDeviceRules(sock); err == nil || !strings.Contains(err.Error(), "TOML") {
		t.Fatalf("TOML config: %v", err)
	}
	if data, _ := os.ReadFile(toml); string(data) != "[global]\n" {
		t.Fatalf("config.toml = %q", data)
	}
	if got := m.takeCmds(); len(got) != 0 {
		t.Fatalf("commands = %q", got)
	}
}

func TestMangoAddDeviceRulesSaysWhenMangoDoesNotReload(t *testing.T) {
	sock, home, m := mangoConfigFixture(t, 4242)
	m.noReload = true
	conf := filepath.Join(home, ".config", "mango", "config.conf")
	os.MkdirAll(filepath.Dir(conf), 0o755)
	os.WriteFile(conf, nil, 0o644)
	if _, err := mangoAddDeviceRules(sock); err == nil || !strings.Contains(err.Error(), "Super+R") {
		t.Fatalf("without reload_config: %v", err)
	}
	if data, _ := os.ReadFile(conf); strings.Count(string(data), "device_rule=") != 2 {
		t.Fatalf("config =\n%s", data)
	}
}
