# DrawSplay Functionality Reference

This document defines current behavior, target behavior, and implementation boundaries for the project.

## 1. Product Goal

Use a tablet client as a **secondary display** for a desktop host (Windows and Linux), with **touch and pen input returned to the host**. Android is implemented today; host protocol now carries generic client identity fields to support future Windows/Linux tablet clients.

## 1.1 Latency Targets (Priority Requirement)

Target profile for pen/touch interactions:

1. **Pen input end-to-end latency:** p95 `< 20 ms`.
2. **Transport latency (tablet -> host) for input packets:** p95 `< 5 ms` over USB.
3. **No backlog growth during sustained drawing:** stale move events should be dropped in favor of latest state.

## 2. Current Implemented Functionality (Starter)

### 2.1 Host service (`host/`)

- Cross-platform Go service with two channels, reached by default over USB through Android Open Accessory (AOA), which hands its virtual connections to the handlers in-process (no network port). The legacy ADB reverse transport is optional and needs two loopback listeners, which are open only while that setting is on (`adb_loopback.go`); while open they refuse connections whose client socket belongs to another user (Linux: owner uid in `/proc/net/tcp`; Windows: the owning process's token user; root/SYSTEM accepted), and turning the setting off closes them and their sessions:
  - `127.0.0.1:27183` — input channel (tablet → host).
  - `127.0.0.1:27184` — video channel (host → tablet).
  - Plus `127.0.0.1:27180` — settings web UI (local browser only, not tunneled). It answers only requests whose `Host` is `localhost` or a loopback address (DNS-rebinding protection).
- The current tablet app uses AOA or paired Wi-Fi, not an ADB loopback endpoint. The host's optional ADB listeners remain for legacy clients and diagnostics. USB power/debugging alone does not suppress paired Wi-Fi; a usable accessory connection takes priority.
- A single host per user: an exclusive lock on `host.lock` in the config folder.
- The token-based Wi-Fi transport (`wifiEnabled`, shared auth token, TOFU TLS pin, `_drawsplay._tcp` advertisement) was removed; the paired mutual-TLS transport (§3.7, §3.8) replaces it. On start the host deletes its old TLS key pair and the saved token from `config.json`, and the tablet deletes its `known-host` preferences and their Jetpack Security key.
- A separate development command, `host/cmd/wifi-discover`, browses tablet advertisements (`_drawsplay-tablet._tcp.local.`, `v=2`) on an explicitly chosen IPv4 LAN interface, validating on-link addresses and bounded DNS/TXT/cache sizes. It reports only untrusted candidates and never dials, pairs, captures or injects input. It is not run by normal host startup. See `docs/wifi-discovery.md`; the integrated host-discovered session remains work in progress.
- Does not start or resolve ADB by default. If the optional `adbTunnelEnabled` / `-adb-tunnel` transport is enabled, the host maintains `adb reverse` rules for both ports in a background retry loop (`2s` base, bounded exponential backoff with jitter, `5s` per-command timeout). Devices are enumerated and rules applied per-serial (`-s`). `preferredADBSerial` / `-adb-serial` can restrict tunnels to one device; `requirePreferredADB` / `-require-adb-serial` enforces strict device trust. Unauthorized and Linux `no permissions` states are surfaced in setup warnings.
- Optional `autoLaunchAndroidApp` / `-auto-launch-android-app` launches `com.drawsplay.tablet/.MainActivity` for newly connected devices when the selected transport supports automatic launch.
- An internal mux frame codec is implemented for the planned custom USB transport layer (`magic/version/stream/flags/seq/len/payload`) so input/control/video/stats can share one future USB session with explicit stream IDs and policy-aware queueing.
- **Virtual display (extend mode)**: on video-client connect the host creates a per-session virtual monitor and captures it; on disconnect the monitor is removed. Display setup that fails transiently (topology still settling after the previous session's teardown, monitor hot-plug) is retried up to 5 times at 500 ms before the session is abandoned. Flags `-width`/`-height` (default 1920×1080) request its size when host-managed resolution is active.
  - **Windows**: DrawSplay's own IddCx indirect display driver (source in `drivers/windows/idd`, bundled into the host binary with `go:embed` and installed natively via `pnputil` staging + SetupAPI devnode creation — no network download for this preferred driver). It is controlled via IOCTLs (add/remove monitor). The driver advertises the tablet's native/preferred mode plus standard resolutions from 720p through 4K and supported refresh rates, so users can choose another mode in Windows display settings. The native mode uses the tablet panel's refresh rate (`tabletPanelHz`, defaulting to 120 Hz when the client reports none) bounded by `maxCaptureFPS`, so the display is currently created at 60 Hz and the driver offers 60 Hz only. Elevated install/repair updates an older or changed bundled package on existing devnodes without creating duplicates, preserving packages with a newer DriverVer date/version; normal startup does not elevate for upgrades. After plugging, the host activates it with `SetDisplayConfig(SDC_TOPOLOGY_EXTEND|SDC_APPLY)`; there is no custom-resolution registry key, no adapter reload and no keepalive ping (closing the control handle removes the monitor). The new monitor is located by diffing DXGI outputs before/after plug; its adapter/output indices feed `ddagrab` and its desktop rectangle feeds input mapping. Capture fps follows the live Windows display refresh, capped at the tablet panel rate and `maxCaptureFPS` (60). If the driver is unavailable, setup may reuse or install the pinned Parsec fallback; runtime finally mirrors the primary display if no extend backend works. The driver installs on Windows 10 1903 (build 18362, IddCx 1.4) and later. It is GPU-vendor neutral: it creates its swap-chain device on whichever render adapter IddCx assigns (NVIDIA, AMD, Intel down to Direct3D feature level 9.1, or the Microsoft Basic Render Driver), retries device creation briefly while a GPU driver is updating or resetting, and hands a failed swap chain back to the OS so it is reassigned instead of freezing the monitor. Until IddCx reports the adapter initialized, add-monitor returns "not ready" and the host retries for up to 5 s.
  - **Linux (X11)**: a virtual RandR output (`vkms`'s `Virtual-1-1`, or `DRAWSPLAY_X11_OUTPUT`) switched on with `xrandr` as an extended display next to the other monitors (`x11_extend_linux.go`); without one the X screen is mirrored. If vkms makes its virtual output available after startup, the mirrored session detects it and restarts into extended mode; the Web UI setup repair checks for the same condition. After a session ends the output is switched off after a 5 s grace period; at host start, a virtual output a previous host process left on (crash, kill, suspend) is switched off; a failed switch-off is retried every second, and the output is re-checked for a few seconds afterwards and switched off again if the window manager brought it back on. **Fallback without vkms** (`x11_force_connector_linux.go`): when no virtual output exists, the host forces an unplugged HDMI-A connector of the PCI GPU to "connected" (`echo on > /sys/class/drm/cardN-HDMI-A-M/status`, as root, `sudo -n`, or one `pkexec` prompt when a tablet connects), then extends the desktop onto that RandR output exactly like a vkms output; nothing is loaded into the X server and nothing persists across boots (the port stays forced after a session until reboot or a manual `detect`; the host resets it only when setup fails). A connected HDMI port with no EDID is recognised as forced. Such a port lists no mode above 1024x768 by itself, so when the tablet reports its native size the host adds CVT reduced-blanking 60 Hz modes for that size, the standard sizes that fit inside it (1280x800, 1600x1000, 1920x1200, 2560x1600, ...) and 80%, 2/3 and 50% steps of its aspect ratio (`x11OfferedSizes`), so they can be picked in the desktop's display settings; a size the driver refuses is skipped. Tested up to 3200x2000 on an Intel Xe HDMI port. vkms is the **primary** method and the spare connector the fallback; vkms is guarded (see Crash recovery) because hot-adding it crashed an X session on Linux 7.0 (OEM): X's modesetting driver trips a kernel warning in `vkms_prepare_fb`; a kernel-log failure is remembered across reboots for that kernel series (`major.minor`: a point update such as 7.0.0-1017 to 7.0.0-1018 keeps the denial), so a known-bad kernel is not retried; `DRAWSPLAY_X11_VKMS_AUTOLOAD=0` disables loading vkms. The forced connector needs no root once `packaging/linux/70-drawsplay-drm-connector.rules` is installed (the installer does this on every session type): it makes the connector's `status` file group-writable for `plugdev`, and the host writes it directly before trying `sudo -n` or `pkexec`. When the rule is missing and the host has to go through the display helper's `pkexec` prompt, the helper installs the rule and opens the HDMI status files to `plugdev` in the same root run, so the password is asked once and later boots fall back without a prompt. **Checked before X sees it** (`vkms_probe_linux.go`, `packaging/linux/72-drawsplay-vkms-hold.rules`): under X11 the modesetting driver adds vkms as a PRIME output sink whose frames are dma-bufs exported by the real GPU, which vkms maps in `vkms_prepare_fb` (`dma_buf_vmap`). Intel's `xe` driver has no GEM `.vmap`, so every xe buffer fails with `-EOPNOTSUPP` (plus a one-time `WARN` in `dma_buf_vmap`); and the desktop (Cinnamon's display daemon, for one) enables a new output by itself as soon as X adds the GPU, so not calling `xrandr` is no protection. The hold rule therefore gives every vkms DRM card `ID_SEAT=drawsplay-hold` until `/run/drawsplay/vkms-verified` exists: Xorg's `check_seat()` skips devices not on its seat (at startup and on hotplug), Wayland compositors filter by seat too, and logind ignores the name (seat names must start with `seat`), so no greeter starts on it. `/run` is empty at boot, so every boot starts held, whoever loads vkms (the host, a manual `modprobe`, an old boot config). The display helper's `vkms-load` installs the rule, refuses when `kernel.panic_on_warn` is set (the refused buffer's `WARN` would panic), loads vkms, checks it is held and hands the held node to the calling user; the host, now its only user and so its DRM master, repeats X's path for each PCI GPU: `CREATE_DUMB` on the GPU, `PRIME_HANDLE_TO_FD`, `PRIME_FD_TO_HANDLE` on vkms, `ADDFB2`, `SETCRTC` (where `vkms_prepare_fb` runs) and a `PAGE_FLIP` whose completion event must arrive within 2 s. Only when every GPU passes does `vkms-release` create the flag and replay the card's `add` uevent, upon which X adds it. A refusal denies vkms for the kernel series and unloads it; X never knew the device, so the spare-connector fallback runs in the same pass. An inconclusive check (another master, unreadable node) neither releases nor denies. After release, the kernel log and the X log (`(EE) modeset(G…): failed to set mode`, read from where it stood at release, since the kernel `WARN` prints once per boot) are watched while the output appears and for 3 s after; a failure there denies vkms, and `vkms-unload` takes vkms away from X live (without the flag, a replayed `add` uevent makes X remove the GPU screen) and unloads it, with **no** spare-connector setup in that pass (a previous freeze happened while a connector was being forced on with a failed vkms screen still attached to X). `vkms-unload` does the same for the **Unload vkms** button, so it no longer needs a re-login. The installer installs the hold rule on every session type and the uninstaller removes it (unloading a still-held vkms first). **Crash recovery** (`x11_display_guard_linux.go`): before loading vkms, forcing a spare connector or first changing a vkms/forced output, the host records the method in `display-guard.json` (config dir) and clears it afterwards. A mark found at the next start means the host or X server died mid-setup: that method is denied for 7 days, a forced connector is returned to `detect`, and the host falls through to the next method (spare connector, then mirroring). vkms outputs are also ignored whenever this boot's or the previous boot's kernel log contains `vkms_prepare_fb` (whoever loaded the module; the previous boot counts because the failure freezes the display and the user usually reboots before the host can record it), and the setup checklist says so; when the module is still loaded, the Web UI shows an **Unload vkms** button (next to the warning and in the checklist) that removes `/etc/modules-load.d/drawsplay-vkms.conf` and `/etc/modprobe.d/drawsplay-vkms.conf` and runs `modprobe -r vkms` as root (directly, `sudo -n`, or one `pkexec` password prompt through the display helper's `vkms-unload` action); if the X server still holds the module, the boot config is gone and logging out or rebooting finishes the job. The kernel log is re-read, bypassing the once-a-minute cache, right after vkms is loaded and right after a vkms output is first switched on, since the failure strikes within that second while the X server may stay alive: a failure found then denies vkms for the kernel series and takes vkms away from X as described above; `DRAWSPLAY_X11_VKMS_AUTOLOAD=1` overrides both, but never the check before release. The Linux installer no longer loads or autoloads vkms. When enabled, on X11 sessions without a virtual output, the host loads `vkms` (`modprobe vkms create_default_dev=1`, falling back to a plain load) at start and whenever a device is newly connected (`vkms_setup_linux.go`): as root or via passwordless sudo (`sudo -n`); at host start it never prompts, and when a tablet connects (ADB reverse ready or USB accessory opened) it may show one polkit (`pkexec`) password prompt (it no longer persists vkms across boots). A dismissed or failed prompt is not repeated for 2 minutes; nothing is done when `DRAWSPLAY_X11_OUTPUT` is set or vkms is already loaded without a visible output (a new X session is needed). Existing mirrored sessions restart onto the extended display once the output appears.
  - **Linux (GNOME Wayland, Ubuntu 22.04+)**: Mutter ScreenCast D-Bus API (`CreateSession` → `RecordVirtual` → `Start`); the compositor plugs a virtual monitor and exposes it as a PipeWire node (`mutter_extend_linux.go`). It behaves like the X11 extended display:
    - `RecordVirtual` declares the standard resolutions, the configured one (preferred) and the tablet's native one, so resolution and position are OS-managed from Settings → Displays.
    - Mutter has no stored configuration for a set of monitors that includes a virtual monitor (each one gets a new serial), so it lays every display out again in a row at default settings. The host reads `DisplayConfig.GetCurrentState` and applies one temporary configuration (never saved to `monitors.xml`): the other displays as they were (position, mode, scale, transform, primary, layout mode, DRM leases, underscanning, colour mode, RGB range) and the virtual monitor at the configured resolution where the user last had it (side and offset), else to the right. Layouts are checked against Mutter's verification rules (supported scales, one primary, origin at 0,0, no overlap, edge-connected) before being applied, and re-planned when the monitors change in between.
    - Touch/pen input is mapped to the monitor through GNOME's per-tablet "Map to Monitor" setting.
    - A `MonitorsChanged` watcher follows moves without a restart (capture follows the monitor) and restarts the session when the monitor's resolution changes (saved as the configured resolution unless GNOME chose the mode itself after a hotplug), when it starts mirroring another display, or when it is switched off or removed. Stopping screen sharing from GNOME's indicator removes it; the next session creates a new one where it was. Repeated capture failures replace the monitor (`Recover`).
    - The monitor is kept for 5 s after the client disconnects, so a reconnect reuses it; then, and when the host exits, it is removed. Mutter restores a stored configuration for the remaining displays itself; otherwise it lays them out in a row in its default layout mode, ending leases, and the host puts them back as they were (moved to the origin; the first takes over the primary role if the virtual monitor had it).
    - Unsupported: rotating the virtual monitor (Mutter streams it unrotated) and switching it off in Settings (GNOME Shell 50 crashes on a configuration without it, so the host never applies one).
  - **Linux (KDE Plasma 6, sway, Hyprland)**: a shared manager (`wl_extend_linux.go`) gives these the X11 extended display's behaviour: one virtual output per connection at the configured resolution, placed right of the other displays or where the user last had it (anchored at 0,0 on sway as on X11; Hyprland allows negative positions), kept across quick reconnects, removed after the grace period and on exit (switching the fallback display on when it was the only one), pen mapped to it, followed by a watcher (move: re-target; resize/rotate: save the resolution and restart; disable/mirror/removal: restart; a config reload or hotplug: restart without saving).
    - **sway** (`sway_extend_linux.go`): i3-ipc `create_output` → `output HEADLESS-N enable mode … pos … transform … scale …`, `input 7504:20548:Drawsplay_Pen map_to_output`, `output … unplug` (1.9+, else `disable` + adoption via `$XDG_RUNTIME_DIR/drawsplay/sway-output`); captured with wlr-screencopy (`wl_screencopy_linux.go`, raw frames into ffmpeg stdin).
    - **Hyprland** (`hypr_extend_linux.go`): `.socket.sock` `output create headless Drawsplay`, `keyword monitor …` (or `eval hl.monitor(…)` for Lua configs), `device[drawsplay-pen…]:output`, `output remove`; `.socket2.sock` events; captured with wlr-screencopy.
    - **KWin, spare HDMI port** (`kwin_connector_linux.go`, opt-in backup: the `kdeSpareHdmiPort` setting, the Web UI's **Show the tablet on a spare HDMI port** toggle, shown only when the extended display is KWin's; off by default): an unplugged HDMI port of a PCI GPU is forced on (`status` = `on`) with the tablet's EDID (`edid.go`: EDID 1.4 plus a CTA-861 block with an HDMI vendor block; manufacturer `DSP`, serial = native size; preferred mode = native size with CVT reduced blanking at 60 Hz, or less above HDMI 1.4's 340 MHz; range limits up to that clock so the kernel adds the standard modes that fit; physical size undefined) loaded through `drm.edid_firmware=HDMI-A-N:edid/drawsplay-WxH.bin`, the host's entry placed first and every other entry kept. KWin sees an ordinary monitor called DrawSplay; Display Configuration lists its modes and remembers the user's mode, scale, rotation and place per tablet size, and the host streams it with `stream_output` and follows the mode KWin shows (saved as the configured resolution; the web UI hides its resolution controls). Root is needed once per tablet size: the display helper's `edid-install` writes `/lib/firmware/edid/drawsplay-WxH.bin` and installs `71-drawsplay-edid-override.rules` (plugdev may write `drm.edid_firmware`); without that rule each change goes through the helper's `edid-firmware`. The port goes back to detection and the entry is removed when the display is released, on exit, and at the next start after a crash (a port that shows the tablet EDID counts as forced, as an EDID-less one does). Its own crash guard method (`kwin-connector`) covers it, so an interrupted KDE setup does not rule out the X11 forced connector, nor the other way round. Release never prompts, so the port is used only when the host can release it without a password: in the `plugdev` group (checked before any prompt, and the port's `status` and `drm.edid_firmware` checked writable after the EDID install), as root or with passwordless sudo. A port whose connector name another DRM card also has (`card0-HDMI-A-1` and `card1-HDMI-A-1`) is never used: `drm.edid_firmware` and KWin name ports by that name alone. Releasing removes the EDID entry before switching the port back to detection, so a monitor plugged in later reads its own EDID; on exit the KDE display is released before the forced-connector sweep. With the option on but the port unusable, the virtual output standing in is kept across sessions like any held output; the port is tried again when that output goes. Without a spare HDMI port, not in `plugdev`, a kernel without `drm.edid_firmware`, a read-only `/lib/firmware`, or after a dismissed password prompt (neither is tried again until the option is turned off and on or the host restarts), KDE gets the virtual output below. Toggling the option restarts the video session, and the KWin backend's `Keeps` hook makes the shared manager replace a held output of the other kind. The installer leaves `drm.edid_firmware` root-only; the display helper's `edid-install` adds `71-drawsplay-edid-override.rules` the first time the option is used.
    - **KWin, virtual output** (`kwin_extend_linux.go`, the default): `zkde_screencast_unstable_v1.stream_virtual_output(_with_description)` creates `Virtual-Drawsplay` and its PipeWire node (captured like GNOME's); the host installs a `.desktop` file with `X-KDE-Wayland-Interfaces` so KWin grants the restricted protocol. KWin lays the output out from its remembered per-name configuration and its mode is fixed at creation, so the resolution comes from the host settings (re-created once with the swapped mode when KWin remembers it rotated); pen mapped with KWin's `org.kde.KWin.InputDevice` `outputName`.
  - **Linux fallback**: the Mutter and KWin paths are only taken when the GStreamer PipeWire consumer tooling (`gst-launch-1.0` + `pipewiresrc`) is runnable; otherwise — and on other Wayland desktops (Cinnamon on Wayland), where the host cannot create a monitor — the host logs the reason and mirrors the X screen via ffmpeg `x11grab`. Under Wayland that is XWayland's screen, which shows only X11 applications (native Wayland windows are black) and is not extended: the host logs a warning, preflight reports a `wayland-compositor` warning, and the first-run checklist shows a **Wayland virtual display** item.
- **Video pipeline**: capture/encode candidates are built per platform and tried in order until one produces output (startup failures fall through; failures after first output end the session).
  - Windows: ffmpeg `ddagrab` with `draw_mouse=1` and `setpts=N/(FPS*TB)`, followed by encoders `h264_nvenc` → `h264_amf` → `h264_qsv` → `libx264`, except that the encoder of the GPU owning the captured output (DXGI adapter vendor: NVIDIA → NVENC, AMD → AMF, Intel → QSV) is tried first. On hybrid laptops the display often lives on the Intel iGPU, where NVENC's zero-copy mapping fails and its readback fallback would otherwise win at a fraction of QSV zero-copy's frame rate. PTS normalization is required because the indirect display can emit duplicate/non-monotonic timestamps that cause hardware encoders to repeatedly encode stale textures while still reporting 60 output frames per second. QSV uses `async_depth=2` to overlap one upload with one encode. The Windows bitrate ladder is capped at 30 Mbps after display-pixel scaling: on the USB accessory link higher rates caused 0.4–1.1 s send stalls (mostly keyframe bursts) at 2960×1848@120, without lowering the selected display resolution or refresh rate. The Android client reports whether its activity is visible; ffmpeg runs at high priority while visible and below normal during background keep-alive.
    - NVENC and QSV probe a zero-copy path first and automatically fall back to the established readback path when the driver/ffmpeg combination does not support it. NVENC maps `ddagrab` GPU frames to CUDA (`scale_cuda=format=nv12`); QSV maps them into a derived QSV device and converts BGRA?NV12 on the GPU (`hwmap=derive_device=qsv,format=qsv,vpp_qsv=format=nv12`, with `dup_frames=1` and rebuilt PTS). A zero-copy startup failure (e.g. "Only fixed-size pools can be mapped to QSV frames" on older ffmpeg) disables only that encoder's zero-copy probe for the host run; it never marks the encoder itself unavailable.
    - Experimental temporal layering mode (`temporalLayering` / `-temporal-layering`) enables NVENC non-reference P-frames and runtime adaptation that first drops non-reference enhancement frames under congestion before forcing a pipeline bitrate-rung restart.
  - Linux PipeWire: `gst-launch-1.0 pipewiresrc path=<node>` with encoders `nvh264enc` → `vah264enc` → `vaapih264enc` → `x264enc` (plus an unpinned-caps software safety net), byte-stream H.264 on stdout. `pipewiresrc` source caps are left unconstrained; width/height/framerate are normalized downstream via `videoscale`/`videorate` instead, since Mutter negotiates variable framerate and pinning source caps can fail negotiation outright on some setups. `videorate` converts the damage-driven stream to constant framerate for the encoder, and `pipewiresrc keepalive-time` (one frame period) re-emits the last frame on a static desktop so the encoder-start timeout cannot trip and the tablet decoder's held pictures are flushed (otherwise the pointer appeared to keep moving a couple of ticks after the user stopped). `videoconvert` is the branch's single-threaded hot spot (~4.7 ns per pixel), so its `n-threads` is sized from the frame's own cost — `ceil(pixels x 4.7 ns x fps)`, capped at `NumCPU/2` and at 4 — which leaves 1080p60 single-threaded (threading it measured no gain and more than doubled capture CPU) and gives 1440p and larger the extra workers they need. The VA-API candidates (`vah264enc`/`vaapih264enc`) need a GPU driver installed (e.g. `intel-media-va-driver-non-free`); without one the host falls back to a conservative software `x264enc` profile that can look artifacted and struggle to hold frame rate under CPU load. Dependency preflight checks `gst-launch-1.0`, the `pipewiresrc` plugin, and `x264enc` (software fallback) and reports targeted remediation warnings when missing. It also starts a one-time background probe (`va_upload_linux.go`): 60 BGRx 1280x720 test frames through `vapostproc`, once copied into its own pool by a single-threaded `videoconvert` to BGRA (same byte layout) and once directly. Only when the copy works and the direct upload fails or takes over three times as long does the system-memory `vah264enc` candidate put that copy in front of `vapostproc`; elsewhere the pipelines are unchanged. Measured on Intel Lunar Lake (`xe`, iHD 26.4, GStreamer 1.24.2, KDE Plasma 5.27): the direct upload of PipeWire's frames ran at ~4 fps at 1920x1200, and the copy restored ~52 fps for ~32 % of one core. A session that starts before the probe finishes waits for it up to 6 s, then keeps the usual pipelines.
  - Linux X11 fallback: ffmpeg `x11grab` with the same ffmpeg encoder chain, plus an `h264_vaapi` candidate inserted ahead of the software encoder (Linux only; the shared candidate list and the Windows/blackout pipelines are unchanged). It is offered only when ffmpeg advertises `h264_vaapi`, the build's `scale_vaapi` filter exists and supports the `out_range` option (checked by reading `ffmpeg -h filter=scale_vaapi` output, since ffmpeg exits 0 even for a filter it lacks), a DRM render node exists and the session codec is H.264; colour conversion is done on the GPU (`hwupload,scale_vaapi=format=nv12:out_range=tv`) because converting in software first costs more CPU than encoding with `libx264` outright. If VA-API is present but unusable the candidate fails at startup and the loop falls through to `libx264` as before. `h264_vaapi` runs with `-async_depth 1` (ffmpeg's default of 2 held every finished frame behind the next submission, a frame period at 60 fps) and `-rc_mode VBR` under the shared `-maxrate`/`-bufsize` cap (in CBR the iHD driver pads every frame to the bitrate budget: 48.8 KiB per static-desktop frame at 24M versus ~1.5 KiB). The `libx264` fallback gets an explicit `-threads N` instead of ffmpeg's auto (1.5 frame threads per logical CPU, each one a frame of delay because the tablet requires `sliced-threads=0`; 12 threads measured 188 ms capture-to-stdout at 1080p60): the smallest count whose estimated cost `ceil(pixels x 7 ns x fps)` fits the frame period, capped at `NumCPU/2` and at 4, with the size probed once per display from the X root window (`xdpyinfo`, then `xrandr`; the cap when unknown), so 1080p60 runs single-threaded. Linux vendor-runtime load failures (`Cannot load libcuda.so…`/`libnvidia-encode.so…`, AMF's `libamfrt64.so.1`) count as permanent encoder errors like their Windows DLL counterparts, so a machine without that GPU pays the failed launch (~0.1 s) once per process instead of at every session start. Measurements: `docs/performance/linux-x11-performance-2026-10-07.md`.
  All profiles are low-latency (no B-frames, zerolatency where supported, 2 s keyframe interval). Output is split into Annex-B NAL units and framed to the client. On the Linux `x11grab` H.264 path each frame's last NAL unit is sent as soon as ffmpeg's final write for it is read, instead of when the next frame's start code arrives a frame period (16.7 ms at 60 fps) later: with `-flush_packets 1` ffmpeg writes each access unit as 32 KiB writes plus one shorter write, the stdout pipe is grown to 256 KiB before the encoder starts, and a read is trusted to end on a write boundary only when Linux pipe semantics prove it (`au_boundary.go`, `pipe_linux.go`). If the bytes after an early-sent unit don't open with a start code, the pipeline restarts and early emission stays off for the process. Frames that can't be proven (exact multiples of 32 KiB, roughly 124 KiB and up, or read while the reader lags) keep the one-frame wait. Windows `ddagrab` H.264 pipelines do the same (`pipe_windows.go`): the named-pipe file system queues each `WriteFile` whole, so any read shorter than its 64 KiB buffer ends on a write boundary and only exact multiples of 32 KiB keep the wait. GStreamer and HEVC pipelines use the plain splitter. One video session at a time; the pipeline and the virtual display are torn down when the client disconnects. Flags: `-ffmpeg`, `-fps` (default and maximum 60), `-bitrate` (24M at 1080p reference), `-width`/`-height`. **The stream rate is locked at 60 fps on every platform** by the single constant `maxCaptureFPS` (`host/capture_fps_limit.go`): the settings default to it, higher values in an existing config are clamped on load and rejected by the web UI, every platform ceiling below and the tablet's first-connect/remembered rate are bounded by it, the Windows virtual display is created at it, and the web UI reads it from `/api/status` (`maxFps`) and hides the framerate choice and the X11 high-rate toggle while it is 60 or lower. Raising that one constant re-enables the higher-rate paths described next (the code and tests for them are kept). On Linux the effective capture rate is clamped to 60 fps on the PipeWire and screencopy backends (Mutter renders the virtual monitor on the compositor's 60 Hz frame clock). The `x11grab` path may run up to `x11HighFPSCeiling` (120 bounded by `maxCaptureFPS`, so currently 60) when the `h264_vaapi` candidate is available and `x11HighRateCapture` is on: the tablet must ask for it (remembered mode or web UI), the Linux first-connect default stays 60. Only the VAAPI candidate runs above 60; NVENC/QSV/`libx264` candidates stay at 60. A 60 Hz X11 compositor (e.g. Cinnamon) produces no new content above 60 Hz, so the gain is a shorter capture-phase wait (average 8.3 ms at 60 fps, 4.2 ms at 120), not more distinct frames. The VAAPI args carry an explicit `-level 5.2` (without it iHD rejects 1080p above 60 fps) and, above 60 fps, `-r <fps>` because the raw H.264 output carries no timestamps and ffmpeg otherwise encodes every grab (~234 fps measured for a 120 request); `-r` is used rather than an `fps` filter, which would hold a frame. Cost: roughly 2x encode CPU (one ffmpeg thread near 100% at 1080p120 on Intel UHD) and up to 2x bitrate on animated content.
  Older Windows ffmpeg builds (before ~7.x) cannot map dynamic `ddagrab` D3D11 textures into QSV's fixed-size frame pool, so QSV falls back to D3D11 readback to BGRA system memory plus a QSV upload. The readback path caps native-resolution capture near 30 fps on Intel iGPUs (zero-copy measured ~1.7?3? faster at 2736?1824); with readback, 1680×1050 is the default smooth mode, 1920×1200 is a balanced sharper mode, and native tablet resolutions may run below 60 fps.
- **Adaptive bitrate (M4)**: the configured `-bitrate` is a 1080p reference, scaled by the display's pixel count and clamped to a USB 2.0 link budget of 60 Mbps (floor 500 kbps); the result is the top of a ladder of ~60% reductions. Congestion — a single host send blocking > 300 ms, or a client stats report with decode queue ≥ 8 that does not also report stale-frame skips — restarts the pipeline one rung down (new config packet + fresh SPS/PPS/IDR, so the client recovers seamlessly). A deep queue reported together with `staleFrames` is the client draining the backlog of a stall that has already ended (a Wi-Fi roam, a USB hiccup); a lower bitrate would not have prevented it and a restart would only add a second freeze, so it does not count. This applies on **every** backend, including the Linux Mutter/PipeWire path: a restart there keeps the ScreenCast session, the virtual monitor, its PipeWire node and the client's video socket, respawning only the GStreamer process. Because no Linux encoder offers the temporal-drop mitigation that would otherwise absorb a first blip, Linux step-downs (PipeWire and `x11grab`) additionally require two congestion reports within 2 s (the client reports every 250 ms), so an isolated stats sample or one slow send cannot restart the encoder while sustained congestion still walks the ladder down at the normal rate. Windows (`ddagrab`) uses the same two-reports-in-2 s confirmation, also ignores reports during the first 3 s after each encoder (re)start (they describe the restart hiccup, which otherwise cascaded the ladder down to ~0.7 Mbps and a blocky picture), and never steps below a quarter of the ladder top. Windows ffmpeg encoders also get a 125 ms VBV (`-bufsize` = bitrate/8) instead of the shared ~1.25-frame buffer, which at high refresh rates starved keyframes and made the picture blocky every 2 s and after each restart (the same fix as Linux `x11grab`). Step-downs are rate-limited to one per 1.5 s; a rung is probed back up only after 30 s of clean streaming, and a rung that congests within 15 s of being probed is held off for 5 minutes (anti-oscillation). Restarts reuse the last known-good encoder first. **Decoder-bound detection**: if two consecutive queue-only step-downs (no slow socket write) each fail to stop the congestion while the stream sends under half of its rung, the tablet's decoder — not the link — is the bottleneck. The host then restores the pre-series rung once, ignores queue-only congestion and ladder step-ups for the rest of that session (slow sends still step down), and logs `Decoder-bound client detected`. Clients that never hit this pattern are unaffected. Resolution is deliberately not adapted (a mode change would re-plug the virtual display and disturb the desktop layout).
- Windows applies a tighter 30 Mbps cap after display-pixel scaling; other backends retain the shared 60 Mbps ceiling. While an Android client remains connected in background keep-alive, its visibility report lowers ffmpeg to below-normal process priority; when visible, priority returns to high. The default background behavior already stops video encoding, freeing its CPU/GPU work.
- If the host's read pump falls behind the encoder (12+ of 16 queued output chunks on 4 consecutive reads, e.g. under heavy host CPU load), the pipeline restarts at the same bitrate rung (at most once per 3 s) so the tablet gets a fresh keyframe instead of seconds-old video.
- When the first video session starts, the host process itself is also raised so host load from other applications cannot starve the pump that drains the encoder: Windows uses above-normal priority class, 1 ms timer resolution and an EcoQoS/power-throttling opt-out; Linux requests nice -5 (best effort, capped by `RLIMIT_NICE`).
- **Session health & dead-peer detection (M4)**: every video send carries a 5 s write deadline; the upstream stats reader doubles as a fast disconnect signal (EOF). Either path ends the session promptly, removing the virtual display. As a backstop against ghost displays (e.g. after suspend/resume), a watchdog checks connectivity every 30 s and ends the active video session — removing its virtual display — once no tablet has been connected for two consecutive checks (`display_watchdog.go`); a single absent sample is ignored because the input connection drops for about a second whenever the tablet reconnects it (an input setting changed, a transient link hiccup) while video keeps streaming. The same watchdog also removes every virtual display — including ones held by a finished session or left by another host process, which the session teardown alone does not reach (X11 vkms output, Mutter/wlroots monitors, Windows VDD monitors) — once no tablet has been connected for the advanced setting `idleDisplayTimeoutSec` (default 600 s, 0 disables). A summary line (`Video [encoder @ bitrate]: sent … ; client: recv/rend/decode/queue`) is logged every 5 s during streaming, preceded by `client skipped N stale frames since the last summary` when the client had to catch up after a stall.
- **Input injection**: every `input` packet is injected into the OS pointer stack, mapped from normalized tablet coordinates onto the active session's display rectangle (primary display when no video session is running).
  - **Windows** (10 1809+): synthetic pointer devices (`CreateSyntheticPointerDevice`/`InjectSyntheticPointerInput`) — a PT_PEN device with pressure (0–1024), per-axis tilt, hover, barrel button and eraser inversion, and a PT_TOUCH device carrying up to 10 simultaneous contacts (full contact frame re-injected per event).
  - **Linux**: a `/dev/uinput` virtual pen tablet ("DrawSplay Pen") advertising ABS X/Y (0–32767), pressure (0–4096), per-axis tilt (±90°), pen/eraser/finger tools and stylus buttons. On an extended display the host maps the device to it through the per-tablet "Map to Monitor" setting (keyed by the monitor's vendor/product/serial) of GNOME, under Xorg or Wayland, or Cinnamon; under other X11 window managers the injector aims at the output's rectangle within the X screen instead. Requires `/dev/uinput` write access (udev rule or sudo, see README).
  - **Palm rejection**: finger events are dropped while the pen was in range/contact within the last 500 ms.
  - **Per-type enable controls**: persisted `touchEnabled` and `penEnabled` settings independently gate finger events and stylus/eraser events before injection. Both default to enabled. Changing either from the web UI closes active input sessions so `cancelAll` immediately lifts held contacts; Android reconnects automatically. Tablet-attached mouse and keyboard input are unaffected.
  - **Single-tablet host mode**: the host accepts one concurrent input session (one tablet) per host process. Additional tablet/session connections are rejected until the active one disconnects.
  - **Per-device calibration**: host-side pen mapping supports per-tablet calibration (`scaleX`, `scaleY`, `offsetX`, `offsetY`) keyed by the tablet `hello.device` identity. Calibration is applied before OS injection and persisted to `calibration.json` in the user config directory.
  - If the injection mechanism is unavailable, the host logs the reason and continues capture-only (diagnostic logging still works).
- **Keyboard passthrough (M5)**: `key` packets from a physical keyboard attached to the tablet are injected into the host.
  - A shared Android-keycode table (`keymap.go`) maps to both Windows virtual-key codes and Linux evdev codes: letters, digits, F1–F12, modifiers (Shift/Ctrl/Alt/Meta, left/right), navigation, editing, punctuation, and the numpad. Mapped keys go through the OS key stack, so host shortcuts (Ctrl+C, Alt+Tab, …) work.
  - **Windows**: `SendInput` with virtual-key codes; unmapped keys that carry text fall back to per-character `KEYEVENTF_UNICODE` injection on key-down.
  - **Linux**: a second `/dev/uinput` device ("DrawSplay Keyboard") advertising every mapped evdev code; unmapped keys are dropped (uinput has no Unicode path).
  - **Security control**: persisted `keyboardEnabled` can disable all keyboard packet injection while keeping display and pen/touch input active.
- Accepts mux-v1 framed JSON packets from the Android client on the input channel. A connection that does not open with the mux magic (an app from before mux framing, or not DrawSplay) is closed, and the settings page shows "Update DrawSplay on the tablet".
- Enables low-latency TCP behavior (`TCP_NODELAY`) on host connection.
- Enforces maximum packet size (`64 KiB`) and closes oversized packets.
- Requires an initial `hello` packet within `5s` and closes sessions that do not send it; the read deadline is cleared once after `hello` (no per-packet deadline syscalls).
- Limits concurrent input sessions (currently `8`) to avoid resource exhaustion.
- Per-session goroutines (input and video) run under panic recovery: a panic in one session is logged with a stack trace and drops only that session; the listeners keep accepting and the client reconnects. A second host launch detects the running instance (web UI port probe) and exits with a clear message instead of a raw bind error.
- Recognized input packet types:
  - `hello`
  - `input`
  - `key` (M5)
- Per-event diagnostics are logged through a bounded async channel (capacity `2048`); under console backlog, diagnostic lines are dropped and counted instead of ever blocking the network read path.
- **Settings web UI**: `http://127.0.0.1:27180` serves an embedded settings page plus a JSON API (`GET/PUT /api/settings`, `GET /api/status`, `GET /api/setup-check`, `POST /api/setup/remediate`, `GET /api/diagnostics`, `GET/PUT /api/calibration`, `POST /api/session/input-lock`, `POST /api/session/disconnect`, `POST /api/session/reconnect-video`, `POST /api/autostart`, `POST /api/stop`, and tablet display-preference clearing). State-changing calls require a per-process anti-CSRF token in `X-DrawSplay-CSRF`; browser requests also require a matching loopback origin/authority. `/api/status` exposes degraded-mode warnings (ADB, encoder/tooling, Linux uinput), active tablet identity, session input-lock state, first-run checklist status, latest client decode stats, and lightweight reconnect/restart counters. Advanced controls include strict preferred-ADB-serial trust, keyboard passthrough enable/disable, and automatic tool download/install control. On Windows+Android/tablet sessions, resolution/fps controls are hidden and Windows Display Settings controls those values; capture fps follows the active Windows display refresh, capped at the tablet panel's highest refresh rate and `maxCaptureFPS` (60). On every platform the framerate select is hidden while `maxFps` (from `/api/status`) is 60 or lower and saves send `fps: maxFps`; a static hint states the locked rate. The status line shows the tablet's reported refresh rates. Executable settings accept only the default bare names or existing absolute local executable files; URLs, relative paths, UNC/mapped network locations, and empty values are rejected. Settings persist to the per-user config file (`%APPDATA%\DrawSplay\config.json` / `~/.config/DrawSplay/config.json`).
- **Updates from the settings page** (`update.go`, `update_linux.go`, `update_windows.go`): an Updates card shows whether a newer release exists, with its release notes. `GET /api/update` returns the state and, when the `updateCheck` setting is on (default; Advanced settings "Check for DrawSplay updates automatically"), starts a check if the last one is over 6 hours old; `POST /api/update/check` checks now. A check reads `https://api.github.com/repos/SolfenTheDragon/Drawsplay/releases/latest` and compares its `vMAJOR.MINOR.PATCH` tag with the running version; development builds only show the latest release. `POST /api/update/install` (always a click; never automatic) downloads the platform bundle and `SHA256SUMS.txt` from that release (HTTPS, GitHub hosts only), rejects a SHA-256 mismatch, then: **Linux**: only when the running binary is `~/.local/bin/drawsplay-host` (the install script's copy) on amd64, extracts the new host next to it, runs it with `-version` and requires the release tag, renames it over the old one, refreshes the menu icon, shuts down gracefully and re-executes itself with the same arguments. udev rules, the display helper and its polkit policy need sudo, so a release that changes them only adds a note to run `install-drawsplay-host-linux.sh`. **Windows**: only for a copy the installer installed, extracts `drawsplay_installer_<tag>.exe` and, when `SHA256SUMS.txt` lists it (newer releases do), checks its hash too; official releases are not Authenticode-signed, so an unsigned installed host accepts the installer on the strength of the signed checksums, while an installed host that is validly signed only accepts an installer signed with the same certificate (and one with an invalid signature accepts none; `installer_publisher.go`, also applied by the elevated installer when it replaces an installed copy); it starts the installer with `-install -quiet` and `DRAWSPLAY_UPDATE_WAIT_PID`, and shuts down. The installer waits up to 30 s for that process to exit, then reinstalls as before (one UAC prompt) and starts the new host; if setup fails (e.g. approval declined) it restarts the copy it stopped. Before restarting, the host writes `update-pending.json` (config dir); the next process reports "Updated from X to Y" or that the update did not finish. The page reloads itself once the host comes back. The tablet app updates itself (§2.2). `-version` prints the host version and exits.
- **Security event log** (`securitylog.go`): `security-events.jsonl` in the user config directory (created 0600) is the durable record of security-relevant host events: Wi-Fi pairing (started, approval, approved, denied, cancelled, failed, paired), revocation (`wifi.revoked`), session start/stop, trust-store failures, update installs and refused loopback connections. Each line is a UTC timestamp, an event name and identifiers — tablet label, 6-byte fingerprint prefix, transport, error text — never a full public key or a pairing code; events a misbehaving peer can trigger in bulk are throttled to one per key per 60 s. A failed append is logged and dropped, so recording never breaks the operation behind it; the file rotates at 256 KiB keeping the most recent 96 KiB. `GET /api/diagnostics` serves the tail of the 50 most recent events (`securityEvents`).
- **Settings interaction**: rounded icon navigation with a selected-section indicator and semantic section links, named controls, native staged checkboxes, keyboard focus indicators, high-contrast primary/destructive actions, platform visibility and a system/light/dark appearance selector. A sticky Save/Discard bar tracks all preference edits and warns before leaving; partial settings updates preserve untouched OS-managed resolution and other preferences. A disabled fieldset and submit guard prevent PC-only/offline changes. Setup checklist rows retain their controls and focus across status refreshes. **Every setup step the user can take on the computer is one button, never a command to copy** (`host/setup_fixes*.go`): each checklist item names a `fix` that the row, and the warnings area at the top of the page, show as a button posting it to `POST /api/setup/remediate`: Restart ADB (`adb kill-server` + `start-server`), Retry / Look for the tablet again (forces a USB accessory switch), Restart video, and on Linux Allow USB access (installs `70-drawsplay-aoa.rules`, restarts adb, retries the accessory switch), Allow pen and touch input (installs `99-drawsplay-uinput.rules`, loads `uinput`, re-triggers udev so the session ACL applies without logging out when possible), Install ffmpeg / Install capture packages (apt, dnf, pacman or zypper), Set up virtual display (the same guarded vkms → spare-connector setup as on connect, ignoring the failure cooldown) and Unload vkms; on Windows Download ffmpeg. Root steps run the display helper's `udev-rule`, `packages` and `vkms-unload` actions as root directly, through `sudo -n`, or through one `pkexec` password prompt; when the installed helper predates an action, the host runs its embedded copy (`host/linuxhelper/`, kept identical to `packaging/linux/drawsplay-display-helper` by a test) through `pkexec bash -c`. The checks are re-run before the request answers, and a mirrored X11 stream moves onto a newly available virtual display. Steps that happen on the tablet (accept the USB prompt, open the app) or need a new login remain text. Feedback is local to the action, with live status/error semantics; update downloads use native progress semantics, without announcing each countdown tick.
- **Interface copy**: routine controls rely on their labels. Helper text covers non-obvious caveats, consequences and recovery; calibration instructions appear inside the guide. Connection guidance is shown only when attention is needed.
- **Targeted application**: settings saves restart video only for capture/encoding, size or frame-rate changes, and restart input only for pointer/session-policy changes. Keyboard enablement is read live. Update/startup preferences do not interrupt video. Executable/tool changes alone rerun background preflight. Responses include the normalized saved settings.
- **Pen calibration guide**: fullscreen targets on the tablet display fit independent X/Y affine corrections, composed with the existing saved transform. Four taps must be spatially consistent and remain within the existing scale/offset limits. A corrected-position preview precedes explicit staging and saving; cancelling never writes calibration. Manual editing, staged default reset and discard remain available. Target samples stay in memory; only the four saved coefficients are persisted per device.
- **Login autostart ("service" mode)**: `-service install|uninstall|status` (also toggleable from the web UI). The host must live in the user's desktop session — session-0 Windows services cannot use DXGI duplication or synthetic input injection, and Linux needs the user D-Bus/desktop session — so autostart is per-user: an `HKCU\...\CurrentVersion\Run` entry on Windows launching `host -background` (which respawns itself console-less and logs to `%APPDATA%\DrawSplay\host.log`), and an XDG autostart entry (`~/.config/autostart/drawsplay-host.desktop`) on Linux. Installing it disables the legacy systemd user-unit startup link; an enabled legacy install is migrated automatically on status checks. Linux background logs go to `~/.config/DrawSplay/host.log`.
- **Windows tray by default**: on Windows `-background` defaults to true, so the host runs console-less with a tray icon (Open Settings / Start / Stop / Exit); release builds use the GUI subsystem so no console window ever appears. `-background=false` runs in the foreground and logs to the launching terminal. Launching it again while it is running opens the settings page instead of starting a second instance.
- **Windows install / uninstall**: `DrawSplay.exe -install` (the release asset `drawsplay_installer_<version>.exe` runs it when launched with no arguments, as does any executable whose name contains "installer"; it is also offered when an uninstalled `DrawSplay.exe` is launched with no arguments, and declining is remembered). One native setup window groups desktop shortcut, sign-in startup and optional extra-screen driver choices before UAC, discloses certificate changes, and can be cancelled before any installation changes. Fresh interactive driver installation is opt-in; an existing driver is kept. Explicit CLI choices are locked in the form. `-autostart` / `-no-autostart` work with `-quiet`; a quiet reinstall keeps the current autostart state. An unprivileged progress window shows preparation, administrator/driver setup, shortcut/preferences and launch phases; it uses indeterminate progress rather than invented percentages. Quiet mode opens no UI. It runs one elevated phase that copies the host to `%ProgramFiles%\DrawSplay\DrawSplay.exe` plus `DrawSplay-Uninstall.exe`, downloads the verified ffmpeg runtime there, installs DrawSplay's bundled IddCx virtual-display driver with on-demand Parsec fallback (unless `-no-driver-install`), installs the signed WinUSB package for `18d1:2d00`-`2d05` (plus `&MI_00` of 2d01/2d04/2d05) and attached Android devices, registers `\DrawSplay\Bind Tablet USB Driver` (runs `DrawSplay.exe -winusb-bind-attached`), and adds an Apps & Features entry. The per-user phase persists the driver-install preference, writes (or removes) the HKCU Run autostart, Start Menu shortcuts (Roaming), an optional desktop shortcut (`-desktop-shortcut` for `-quiet`, and a quiet reinstall keeps an existing one; path recorded in `install.json`), and `%APPDATA%\DrawSplay\install.json`. While `install.json` exists the host never elevates on its own: virtual-display installation is skipped at launch; runtime tries existing DrawSplay and Parsec drivers before mirroring. `DrawSplay-Uninstall.exe` (or `-uninstall`; `-quiet`, `-keep-settings`) relaunches from `%TEMP%`, stops running hosts, removes the task, Apps & Features entry, install folder, autostart, Start Menu and desktop shortcuts after one UAC prompt, and deletes `%APPDATA%\DrawSplay` unless settings are kept. Dependencies are removed too: WinUSB driver packages generated by DrawSplay are always deleted (`pnputil /delete-driver /uninstall`) together with the DrawSplay driver-signing certificates; the DrawSplay IddCx virtual-display driver is removed with its local certificates after package removal succeeds. A newly installed Parsec fallback is cleaned up when the Parsec app is absent; pre-existing/shared or ambiguously owned legacy Parsec drivers require confirmation (`-remove-shared` with `-quiet`), as do Zadig (libwdi) WinUSB packages for the AOA IDs. Other vendors' drivers (e.g. Samsung, SuperDisplay) are never touched.

- **Windows ffmpeg auto-install** (`ffmpeg_manifest.go`, `tools_bootstrap_windows.go`): the installer's verified ffmpeg runtime download and the runtime's **Download ffmpeg** fix both pick their archives from `ffmpeg-manifest.json`, which every release publishes beside `SHA256SUMS.txt` and signs with the same Ed25519 release key. The host downloads and verifies the manifest before trusting any digest — it never queries gyan.dev's or BtbN's APIs itself — so a release whose manifest is missing, unsigned or malformed is an error rather than a live-API fallback: put ffmpeg on PATH or update DrawSplay. Entries carry source, version, download URL (github.com only) and SHA-256, per Windows architecture (amd64, arm64), and the release pipeline builds the manifest from both publishers' newest releases, skipping assets without a published digest. Installed runtimes record their files in `drawsplay-runtime.json`; one without it is verified against the pinned `legacyRuntimeHashes` before it is trusted.

- **Windows local virtual-display signing**: before installing an unsigned
  IddCx catalog, elevated setup checks the extracted INF/DLL/catalog against
  the embedded package and signs the existing Inf2Cat catalog with a unique
  per-PC certificate. It stages under Program Files, adds only the public
  certificate to LocalMachine Root/TrustedPublisher, and deletes the private
  signing key immediately. Already trusted catalogs are preserved; invalid
  signed catalogs fail explicitly. Interactive setup discloses the trust change
  and permits mirror-only installation; quiet setup authorizes local signing
  unless `-no-driver-install` is supplied. Secure Boot, test mode, and signature
  enforcement are unchanged. Failed staging rolls back newly created trust;
  once a package is staged its trust is retained for retry/reboot until
  uninstall successfully removes the driver packages. Package-removal failures
  retain certificates with an actionable warning. No protocol changes.

- **Windows virtual-display fallback**: setup first installs/signs the bundled
  DrawSplay driver and checks its control interface. If it is available, no
  Parsec download or installation occurs. Otherwise setup reuses installed
  Parsec VDD, or downloads version 0.41 only when absent and automatic tool
  installation is allowed. `-no-driver-install` skips both driver installs.
  The fallback installer is staged under Program Files and must match both
  the pinned SHA-256 and a valid `Parsec Cloud, Inc.` Authenticode signature
  before execution. An existing unavailable Parsec package is not overwritten.
  Runtime selection (USB and Wi-Fi alike) is DrawSplay IddCx, then existing
  Parsec VDD, then mirroring; it never downloads or elevates per session.
  Parsec uses overlapped control IOCTLs and a 50 ms keepalive, with cancellation
  drained before releasing timed-out I/O buffers. Session removal/recovery and
  input mapping use the same lifecycle as the preferred driver. Only Parsec's
  existing modes are used; no shared registry changes or adapter restarts.
  Repeated capture-loss mirror cooldown still bypasses both virtual backends.
  `install.json` records `parsecVddOwned` independently of `vddOwned`, plus a
  separate `parsec-vdd-installed-by-drawsplay` marker. Pre-existing/shared or
  ambiguously owned legacy Parsec installs require confirmation before removal.
  IDD setup failure remains in logs/status even if Parsec succeeds. No wire changes.

- **Windows elevated driver-staging hardening**: WinUSB, IddCx and Parsec
  setup share randomly named workspaces directly under the machine's
  Known Folder Program Files path (no environment-variable fallback).
  Directories are created atomically with Administrators ownership and a
  protected DACL granting inheritable full access only to SYSTEM and
  Administrators. The signing helper verifies ownership, exact access rules,
  inheritance protection and absence of a directory reparse point, rejecting
  user-writable staging before running PowerShell. WinUSB setup verifies its
  INF against the generated in-box binding before signing and before package
  installation; catalog generation also verifies the INF/catalog match.
  Cleanup errors are explicit. No changes to transport, wire protocol,
  driver trust consent or Parsec's only-if-needed download condition.

### 2.2 Android app (`android/`)

- **Zero-touch connection model**: the app auto-connects (retrying every `1s`), reconnects automatically after drops, and has no manual USB connect/disconnect controls. A host policy packet can enable background persistence: when enabled, Android keeps the input channel and a headless video sink alive while the app is backgrounded, so the host monitor/session persists until the app is closed or the link is severed. A "Waiting for host…" overlay shows until video flows. Native display size and supported refresh modes use modern Activity/display APIs on Android 11+, with the deprecated default-display path retained only for Android 8–10 compatibility.
- Fullscreen immersive display UI: hardware-decoded video surface with a transparent input overlay aligned 1:1, screen kept on, and `fullSensor` orientation so the display follows the tablet sensor. Local setup uses visible Android navigation and inset-aware controls without moving the remote surface/input geometry.
- **Video**: receives framed Annex-B NAL units, configures MediaCodec for negotiated `codec` (`h264` or `hevc`) from in-band parameter sets, and decodes to the surface. Decoded frames are released with explicit presentation timestamps on an even cadence derived from the config packet's `fps`, so network/decode arrival jitter does not map onto screen time (video judder); the cadence stays at most one frame interval ahead of the clock and late frames resync and render immediately, keeping the pen-latency profile intact. The stream fps is also passed to `Surface.setFrameRate` (Android 11+; `CHANGE_FRAME_RATE_ALWAYS` on Android 12+) and the activity requests the panel's highest supported display mode at its current resolution (never a faster mode at a lower resolution). The window-level request prevents adaptive-refresh firmware from classifying the video surface as idle and silently dropping a 60 fps stream to 30 Hz; on a 120 Hz panel each 60 fps frame is presented for exactly two refreshes. Requests `KEY_LOW_LATENCY` on Android 11+ and sizes decoder input buffers to 4 MB (`KEY_MAX_INPUT_SIZE`) so large high-bitrate IDR frames are never truncated by a decoder's default buffer size (an oversized NAL that still doesn't fit is dropped with a log line rather than crashing the feed). **Decoder compatibility:** tablet SoCs differ in which optional MediaFormat keys and which decoders work (e.g. Unisoc `OMX.sprd.h264.decoder` fails `configure()` on `KEY_LOW_LATENCY`), so startup walks a fixed ladder (`DecoderConfigPlan`): the platform-default hardware decoder with the full format first (so capable devices are unaffected), then progressively fewer optional keys (`FULL` → `STANDARD` → `RATE_HINTS` → `BASIC` → `MINIMAL`), then the other hardware decoders the device lists, and only then a software decoder (`c2.android.*`/`OMX.google.*`). The first combination that starts is remembered and tried first on reconnect; the walk happens once at decoder start and adds nothing per frame. If a started hardware decoder keeps erroring at runtime (3 times across reconnects), software decoding is tried first; the count resets once a hardware decoder proves healthy (120 decoded frames). Mid-session parameter sets (adaptive-bitrate restarts on the host) are fed in-band to the running decoder. **Stall recovery:** a stall anywhere between the host's encoder and the decoder (Wi-Fi roam, USB/adb hiccup, busy host) leaves the frames captured meanwhile buffered on the way, and they arrive together when it clears. In latency mode (the host's default) a decoded frame is released without rendering when at least two more newer pictures than the decoder's usual pipeline depth are already queued behind it (`StaleFrameTracker`, matching outputs to queued pictures by input timestamp) **and** the decoder is catching up (its last four outputs came over 4/3 faster than the stream's frame interval), so the picture jumps to the newest frame instead of replaying the stall in fast forward; one frame is still shown every 100 ms of a long catch-up. A decoder that is merely slower than the stream is never thinned this way. Independently, when a keyframe (H.264 IDR, HEVC IDR/BLA; not CRA) arrives with three or more older pictures still waiting for decoder input, those pictures are dropped (keeping the latest parameter sets). Skipping turns itself off if the decoder doesn't preserve input timestamps. Reports per-interval decode statistics upstream on the video socket every 250 ms (see §3.0).
- **In-app updates** (`update/AppUpdater.kt`): release builds (versionName `MAJOR.MINOR.PATCH`, set from the release tag with versionCode `100 + major*1000000 + minor*1000 + patch`; local builds report `dev` and never update) check `https://api.github.com/repos/SolfenTheDragon/Drawsplay/releases/latest` when the app comes to the foreground, at most every 6 hours. A newer `DrawSplay.APK` downloads by itself on an unmetered network (on tap otherwise), over HTTPS from GitHub hosts only, into the app's cache. It is kept only if it matches the release's `SHA256SUMS.txt` (whose Ed25519 signature `SHA256SUMS.sig` must verify against the release key built into the app, the same key the host pins), is `com.drawsplay.tablet` with the release's versionName and a higher versionCode, and is signed with the installed app's key (a release signed with another key, e.g. an unsigned CI build's debug key, is refused with a message to reinstall by hand). An update card on the waiting screen (never over the picture) then offers **Install**; installing always starts from that tap, through a `PackageInstaller` session. Android asks the user to allow "Install unknown apps" for DrawSplay once, and to confirm the install; on Android 12+ (`USER_ACTION_NOT_REQUIRED`, `UPDATE_PACKAGES_WITHOUT_USER_ACTION`) that confirmation is skipped once DrawSplay installed its own previous version. The app closes while it is replaced.
- Connects through Android's USB accessory API when AOA is attached, with a `3s` connect timeout per attempt; loopback TCP/ADB and Wi-Fi remain selectable fallback endpoints.
- Enables socket low-latency settings (`tcpNoDelay`, keepalive, tuned buffers); input writes are UTF-8 with one flush per batch.
- Captures touch/stylus events from input pad view, including:
  - Historical (intra-frame batched) move samples, so full stroke resolution is preserved (pens report 240 Hz+ on many tablets).
  - Pen hover events (`hover_enter`, `hover_move`, `hover_exit`).
  - Stylus button events (`button_press`, `button_release`) and the live `buttons` bitmask.
  - Pen `tilt` and `orientation` axes (radians).
- Requests unbuffered input dispatch per gesture, removing display-refresh input batching latency.
- Timestamps are derived from the input driver event time mapped to epoch ms (per historical sample), not from the delivery time.
- Sending is event-driven with no artificial pacing: batches are written immediately when the link is idle.
- Under transport backpressure only, contiguous move/hover batches are coalesced (newest kept) and the send queue is bounded (`32` batches, oldest move batches dropped first); `down`/`up`/`cancel`/button boundary events are never dropped.
- **Keyboard passthrough (M5)**: hardware key events are consumed by the activity and forwarded as `key` packets (with the Android keycode, meta state, and produced characters for the host's Unicode fallback). Device-local keys stay local: back, home, app-switch, power, volume.
- The desktop cursor is included in the captured video on Windows (`ddagrab:draw_mouse=1`) and by the Linux capture backends; there is no separate Android cursor overlay or cursor packet.

## 3. Protocol Reference (Current)

Formats that more than one program implements are pinned by shared test vectors in `testdata/protocols/` (see its README): the USB accessory and mux framings (host and app), the virtual display driver's control interface (host and dd-host), and the display claims and dd-host status files (host and dd-host). Change the vectors together with the format.

### 3.0 Channels

| Port  | Direction     | Framing                          | Content            |
|-------|---------------|----------------------------------|--------------------|
| 27183 | tablet ↔ host | **Mux-v1 binary frames** `[magic/version/stream/flags/seq/len/payload]` | Upstream `hello`/`input`/`key`, downstream `displayMode`/`clearDisplayMode`/`sessionPolicy` |
| 27184 | host → tablet | binary `[type:1][len:4][payload]` (big-endian) | video config + H.264 NALs |
| 27184 | tablet → host (same socket, upstream) | newline-delimited UTF-8 JSON | decode statistics (`stats`) |

Video channel packet types (downstream):

- `0` (config): JSON payload `{"codec":"h264|hevc","hostCodecs":["h264","hevc"],"encoder":"h264_nvenc","fps":60,"bitrate":"8000k"}`, sent at session start **and after every adaptive-bitrate restart**, always before the bitstream that follows. `codec` is the selected codec; `hostCodecs` is an additive capability scaffold. Clients must tolerate unknown fields and repeated config packets mid-session.
- `1` (nal): one H.264 Annex-B NAL unit, start code included. SPS/PPS are delivered in-band before pictures (and re-delivered after every pipeline restart).

Video channel upstream (`stats`, every 250 ms; all counters are per-interval deltas; further optional fields such as `avgPresentMs`, `frameDrops`, `refreshHz`, `renderMode` and `pacingGuardrail` are informational):

```json
{
  "type": "stats",
  "intervalMs": 250,
  "framesReceived": 15,
  "framesRendered": 15,
  "avgDecodeMs": 6.4,
  "queuedFrames": 1,
  "staleFrames": 0
}
```

- `framesReceived`: picture NALs (types 1–5) queued for decode.
- `framesRendered`: decoded frames released to the surface for display (stale frames skipped in latency mode are not counted).
- `avgDecodeMs`: mean in-codec latency (queue → output) over the interval, across all decoded frames.
- `queuedFrames`: decode backlog at report time — the host's congestion signal (≥ 8 triggers a bitrate step-down unless `staleFrames` > 0 in the same report).
- `staleFrames`: frames never shown because the client was catching up after a stall: decoded but not rendered, dropped ahead of a newer keyframe, or dropped by the 128-NAL backlog bound. Omitted by older clients.
- `wifiRssiDbm`, `wifiLinkMbps`, `wifiFrequencyMhz`: paired Wi-Fi tablets only — the tablet's current association (signal dBm, link rate, channel frequency), additive and omitted when unknown. Surfaced via `/api/status` `clientVideoStats` for the web UI signal indicator.

Input packets on port 27183 are now carried inside mux frames (stream `control` for `hello`/host-control messages, stream `input` for `input`/`key`); payloads remain UTF-8 JSON.

### 3.0.1 USB accessory (AOA) transport (default, no ADB)

On by default (`aoaEnabled`, flag `-aoa-enabled`; settings UI "USB accessory transport (no ADB)"). It lets the tablet connect over USB **without Developer options or USB debugging**. The adb-reverse tunnel is now opt-in (`adbTunnelEnabled`, flag `-adb-tunnel`): when off, the host does not run adb, does not download it, and the web UI hides the adb settings and the ADB setup-checklist item (showing a "USB accessory link" item instead).

- `aoaAutoSwitch` (flag `-aoa-auto-switch`, default on) controls automatic switching; when off the host only switches when the web UI button (`POST /api/tablet/switch-aoa`) is pressed. That request also overrides the Linux File-transfer protection below.
- On Linux, a device that exposes an MTP/PTP interface (user selected File transfer) is not switched to accessory mode, so file transfer keeps working; select "No data transfer" to resume the accessory link.
- The host finds Android devices (known vendor IDs; extra vendor IDs via `DRAWSPLAY_AOA_VIDS`, comma-separated hex) and sends the AOA control requests (get-protocol, identification strings `DrawSplay`/`Tablet`, start). The tablet re-enumerates as `18d1:2d00`-`2d05`; when `autoLaunchAndroidApp` is on, Android can launch the app (accessory intent filter, `res/xml/accessory_filter.xml`) after the user accepts the one-time USB permission prompt.
- On Windows, WinUSB must be bound to both the tablet's normal USB identity (to send the switch requests) and its AOA accessory identity (to carry data). The host installs its own signed WinUSB package for both (no Zadig). The Windows setup checklist reports when the normal-mode identity has no WinUSB interface.
- **Switching a device to accessory mode ends its adb session**, so a tablet cannot be used over adb at the same time.
- The accessory bulk pipe carries one byte stream of link frames: `[type:1][channelId:2][len:2]` (big-endian) plus payload, payload ≤ 16000 bytes. Types: `1` HELLO (channel 0, payload `"DSAOA"` + version byte `1`), `2` OPEN (tablet → host, payload = kind: `1` input, `2` video), `3` DATA, `4` CLOSE.
- The tablet sends HELLO first (and repeats it every 3 s so a restarted host can handshake); the host answers once. A second HELLO from the host resets all virtual connections.
- Each OPEN becomes a virtual connection handed to the same handlers as the TCP listeners, with transport name `usb` (same session ownership as adb). Input uses the mux-v1 framing above; video uses the video protocol above.
- Writes that are an exact multiple of the endpoint packet size are followed by a zero-length packet.
- Linux: pure-Go usbfs backend; the Linux install script installs `packaging/linux/70-drawsplay-aoa.rules` (udev `uaccess`) automatically. Windows: WinUSB must be bound to the tablet and the accessory device; `-install` installs a WinUSB package covering the accessory IDs and attached tablets. The WinUSB package is signed on the PC itself (as Zadig/libwdi does): setup generates the INF and catalog, creates a self-signed code-signing certificate unique to the PC (`CN=DrawSplay USB Driver Signing (<PC name>)`), signs the catalog, trusts the certificate in LocalMachine `Root` and `TrustedPublisher`, and deletes its private key immediately, so nothing else can ever be signed with it. When an attached identity has no WinUSB interface, an installed host runs the `\DrawSplay\Bind Tablet USB Driver` task (no prompt; once per identity per run; result in `%APPDATA%\DrawSplay\winusb-bind-result.json`, written only after the elevated helper has confirmed that folder is not a junction or symlink, so an unelevated process cannot redirect the administrator's write), which regenerates and re-signs the package with that identity added and removes the previous package and certificate. A portable host elevates `-winusb-bind-attached` via UAC at most once per identity ever (`winusb-attempts.json`). If binding still fails, the setup checklist says to reconnect or rerun the installer. The Windows USB backend is compile-tested; protocol and link behavior are unit-tested against fakes.
- There is no app-level authentication beyond the OS USB permission prompt and physical access.

### 3.1 `hello`

```json
{
  "type": "hello",
  "device": "Manufacturer Model",
  "android": "14",
  "app": "version-name",
  "screenWidth": 2560,
  "screenHeight": 1600,
  "screenRefreshRates": [60, 120],
  "prefWidth": 0,
  "prefHeight": 0,
  "prefFps": 0,
  "videoCodecs": ["h264"],
  "timestamp": 1720000000000
}
```

`prefWidth`/`prefHeight`/`prefFps` are the mode the tablet remembered (0 = none). For Android clients the host creates the session display at that mode, or on first connect at the tablet's native resolution and the panel's highest refresh rate at that size (60 fps if it reports none), bounded by `maxCaptureFPS` (60 on every platform); a remembered `prefFps` above it is clamped too (the host's width/height/fps settings apply only to clients that report no native size). When the mode changes mid-session (OS display settings or web UI) the host pushes `{"type":"displayMode","width":W,"height":H,"fps":F}` (`fps` omitted when unchanged) and the tablet stores it. On Windows, a session display replaced by virtual-display self-recovery or by the mirror fallback starts a new baseline instead of counting as a mode change, and a mirrored display never pushes one (its mode is the host monitor's, not the tablet's). A new video session waits up to 3 s for the hello before creating the display.

Relaunch handling: the tablet's AOA link hello carries a random per-app-instance nonce after the fixed header. If the host sees a hello with a different nonce on a live link, the app was relaunched (install, crash, force-stop): the host closes the old virtual connections and answers with a new hello, so the app reconnects without unplugging or restarting the host. Hellos with the same nonce are keepalives; apps without a nonce behave as before.

Web UI Save: the settings page resends the host's current width/height unless the user edited the resolution controls, so a resolution picked in the OS display settings is never overwritten by a stale page.

Recommended resolution: the Android client may add `recommendedWidth`, `recommendedHeight` and `recommendedReason` to hello. It derives them from the tablet's RAM tier (≈1.1 MP budget at ≤3.5 GB, ≈2.1 MP at ≤4.5 GB, uncapped above) and the hardware H.264 decoder's 60 fps size limit, rounded down to the largest standard resolution that fits (e.g. 1320x824 → 1280x800). Omitted when the native size is fine. The host only displays it in the web UI (never enforced), and clients that omit it behave as before.

Per-host preferences: newer tablets send `"hostPrefs":true` in hello instead of pref values. The host replies `{"type":"hostInfo","hostId":"<32 hex>","hostName":"..."}` (hostId is persisted in the host config dir as `host_id`), and the tablet answers on the control stream with `{"type":"modePrefs","prefWidth":W,"prefHeight":H,"prefFps":F}` for that host (zeros if none). The tablet stores prefs under `host.<hostId>.width|height|fps`, so multiple hosts keep independent choices. Session display creation waits (up to 3 s) for `modePrefs`. Tablets without `hostPrefs` fall back to the prefs in hello.

`screenRefreshRates` (optional, additive) lists the refresh rates in Hz, rounded, ascending, that the tablet panel supports at its native resolution. The host keeps values in 24–240 and uses the highest as the panel rate: on Windows the virtual monitor is created at that rate, so it defaults to the tablet's refresh (for example 120 Hz), and capture fps is capped at it. Clients that omit it default to 120 Hz.

`videoCodecs` lists the codecs the tablet decodes; every released app sends it. When it is missing or matches nothing the host selects H.264. Current negotiation selects the best common codec from the host/client advertised lists (today: `h264`, and `hevc` when both sides support it on the active host path).

### 3.2 `input`

`sessionPolicy` (host → tablet) carries the additive boolean `penPrediction` (web UI "Pen motion prediction", default on). When true the tablet appends one extrapolated `hover_move` sample (≈12 ms look-ahead, capped at 48 px, suppressed when slow or turning) to stylus hover batches; contact strokes are never predicted. Changing the setting restarts active input sessions so the new policy is pushed. Tablet-side the input channel serializes samples on a display-priority IO thread, writes each batch with a single socket write, keeps only the latest queued `hover_move`, and merges queued contact `move` samples (bounded) instead of dropping them.


```json
{
  "t": "input",
  "a": "down|move|up|pointer_down|pointer_up|cancel|hover_enter|hover_move|hover_exit|button_press|button_release|other",
  "x": 123.45,
  "y": 456.78,
  "p": 0.42,
  "ti": 0.35,
  "o": -1.2,
  "b": 0,
  "tt": "finger|stylus|mouse|eraser|unknown",
  "id": 0,
  "pc": 1,
  "w": 1920,
  "h": 1200,
  "ts": 1720000000000
}
```

Field notes:

- `ti` (tilt): pen tilt from the surface normal, radians (`0` = perpendicular). `0` for tools without tilt.
- `o` (orientation): tool orientation, radians, as reported by Android (`getOrientation`).
- `b` (buttons): Android `MotionEvent` button-state bitmask (e.g., stylus primary/secondary buttons); `0` when none pressed.
- `ts` (timestamp): epoch ms derived from the input driver event time (per historical sample), not the app delivery time.
- `sq`: per-session input sequence the host echoes in frame metadata.
- Missing fields decode as zero values on the host.
- Input and key packets use only these compact keys. Control packets (`hello`, `modePrefs`) name their type in `type`; the host reads `type` or `t`. The long key names some early drafts used (`action`, `pressure`, `toolType`, ...) are not accepted; no released app sent them.

### 3.3 `key` (M5, tablet → host)

```json
{
  "t": "key",
  "a": "down|up",
  "k": 29,
  "m": 4096,
  "c": "a",
  "ts": 1720000000000
}
```

- `k` (keycode): Android `KeyEvent` keycode. Mapped through `keymap.go` to VK / evdev codes.
- `m` (meta): Android meta-state bitmask (diagnostic; modifiers are tracked by the host OS from the forwarded modifier keys themselves).
- `c` (chars): character(s) this key produces with the current meta state; used only as the Windows Unicode fallback for unmapped keycodes.

### 3.4 Notes

- In the current low-latency profile, no per-event `ack` packet is required.
- Move packets may arrive at the full digitizer sample rate: each Android `MotionEvent` is expanded into its historical samples (oldest first), each as its own `input` packet.
- Cross-device latency instrumentation is not yet finalized in code.

### 3.5 Native media helper and video-channel extensions (additive)

* Optional `drawsplay-media` helper (`native/drawsplay-media/`, Linux X11 + VA-API). It is one extra pipeline candidate in front of the ffmpeg candidates; a missing binary, failed `--probe`, unsupported driver or invalid first frame falls back to ffmpeg. Setting `nativeMediaHelper`: `auto` (default; Intel iHD only), `on` (any VA driver that passes the test encode, e.g. AMD), `off`. NVIDIA on Linux keeps ffmpeg NVENC. Windows is unchanged (ffmpeg).
* Helper capture is damage-driven (no fixed tick); config packet gains `captureMode:"damage"`, and the tablet presents frames immediately.
* Hello gains `videoFeatures` (`tile1`, `meta1`); input packets gain `sq` (sequence). Host only sends the new video packets to clients that advertised them:
  * type 2 TILE (lossless zlib sparse tiles), type 3 MODE (0 video, 1 tile), type 4 FRAME_META (`u32 inputSeq`, `u32 pipeUs`, big-endian).
  * Stats gain `echoMs` (input send to the frame carrying it); logged in the session summary.
* Helper wire format, the same for the Linux (`native/drawsplay-media/main.c`) and Windows (`native/drawsplay-media-win/main.cpp`) helpers and read by `host/native_media.go`:
  * stdout: frames, each a 16-byte little-endian header `u32 payload length, u8 kind, u8 flags, u16 reserved (0), u32 input sequence, u32 pipeline µs` and the payload. Kinds: 1 H.264 access unit (Annex-B), 2 tile, 3 mode (1-byte payload: 0 video, 1 tile), 4 cursor. Flags: 1 keyframe. Payloads are at most 8 MiB.
  * stdin: newline-terminated commands: `K <seq>` input kick, `A <n>` frames acknowledged by the tablet since the helper started, `I` force a keyframe, `B <kbps>` retune the bitrate, `Q` quit.
  * stderr is a free-form log. Exit codes: 0 quit or stdin closed, 1 error, 3 display mode changed (the host restarts the pipeline).

### 3.6 Wi-Fi major-2 envelope component (not yet a product session)

The independent Go/Kotlin Wi-Fi codec uses a fixed 36-byte big-endian
header: `type:u8, flags:u8, headerLen:u16, payloadLen:u32, epoch:u64,
sequence:u32, captureMonoUs:u64, durationUs:u32, reserved:u32`.
Types are 1 hello, 2 control, 3 input, 4 attach, 5 config, 6 video AU.
Flags/reserved are zero, headerLen is 36. Bootstrap hello alone uses zero
epoch/sequence; all session records require nonzero values. Payload maxima
are 4 KiB for hello/control/input/attach, 64 KiB for config and 1 MiB per AU.
Duration is zero except for AU records. Unknown/oversized/malformed values
fail before payload reading. A separate session sequence guard rejects
replay, wrong epochs and uint32 wrap.

Header-first reads permit validation before leasing caller-owned payload
storage; codecs reuse header storage and never allocate payload buffers.
The Kotlin header object is borrowed until the next read. This code is not
yet admitted by normal app/host sessions and does not change USB framing,
major versions or current packet meanings. Pairing, authenticated major-2
negotiation and channel association still need implementation. See
`docs/wifi-wire.md` for layout, ownership and actual Tab A8 interoperability
results.

### 3.7 Wi-Fi enrollment, mutual TLS and trust components (not integrated)

The Wi-Fi-only SRP-6a enrollment components bind an eight-digit code, both
SPKI identities, protocol version and a fresh transcript. Invitations are
local-only, 120 seconds, five attempts and single-active-exchange. Tablet
proof precedes host proof; failed or replayed confirmation grants no trust.
The Go/Kotlin implementations passed a real cross-language offline exchange.

Independent paired-session TLS factories require mutual P-256 identities,
SPKI pinning and TLS 1.2 ECDHE-ECDSA/AES-GCM or TLS 1.3. The new Android
factory bounds total handshake time even for slow-dribble peers.
Host trust persists under private Linux permissions or Windows user
DPAPI/ACLs; Android uses non-exportable Keystore keys and bounded
AES-GCM-authenticated records with no plaintext fallback. An isolated
Tab A8 test verified Android trust persistence and tamper rejection.

The opt-in `cmd/wifi-pair` preview now discovers a selected tablet, performs
numeric PAKE and pinned mTLS on the same host-initiated connection, then
requires local approval and confirms durable trust. An isolated API-34
Tab A8 test exercised both stores with actual Keystore-backed TLS.
The pre-TLS enrollment format starts `DSEP, major:u16=2, reserved:u16=0`
and binds the actual host/tablet SPKI hashes to the PAKE transcript; it is
separate from both USB and the post-authentication major-2 envelope.

These components do not yet expose enrollment in the normal tablet app or
authorize product video/input sessions. Live revocation/disconnect,
automatic reconnect and production lifecycle wiring remain required.
Authenticated capability/channel negotiation is described below.
The isolated probe requires API 33; Windows strict-LAN dialing
and older-Android availability fallbacks remain outstanding.
Existing USB/scaffold trust behavior is unchanged. Full details
and limitations: `docs/wifi-pairing.md`.

### 3.8 Paired Wi-Fi channel negotiation (isolated development preview)

These messages use the Wi-Fi major-2 binary envelope, not USB JSON or
AOA framing. After saved-trust mutual TLS, the tablet sends a Hello and the
host returns negotiated limits in its Hello. The host initiates TCP but
remains TLS server on both independent control and video sockets.
Hello payloads are exactly 96 bytes, unsigned big-endian:

| Offset | Field |
| --- | --- |
| 0, 2 | Minimum/maximum protocol major, u16 each; range must include 2 |
| 4, 5 | Role u8 (tablet 1, host 2); reserved u8 = 0 |
| 6 | Codec mask u16; bit 0 = H.264 baseline |
| 8, 10, 12 | Maximum width, height, FPS, u16 each |
| 14 | H.264 level u16: 31, 32, 40, 41, 42, 50, 51 or 52 |
| 16, 20 | Maximum access-unit bytes and compressed-queue bytes, u32 each |
| 24, 26 | Queue slots u16; statistics schema u16 = 1 |
| 28 | Feature mask u32; bit 0 = low latency, bit 1 = upstream video stats |
| 32, 64 | Actual authenticated SPKI SHA-256 and fresh nonce, 32 bytes each |

Dimensions are 320..8192, FPS 1..120, access units 64 KiB..1 MiB,
slots 2..4, queue at most 8 MiB and at least access-unit maximum times
slots, checked without integer overflow. Pins/nonces must be nonzero;
the role and pin must match the authenticated peer. Negotiation takes
minimum limits and known-feature intersection. Independent maxima are
**not a selected display mode**: the capture owner must still validate
encoder/decoder support and H.264 macroblock limits before starting media.

The host then sends control sequence 1 with a fresh nonzero epoch and
56-byte payload: subtype u8 = 1, reserved u8 = 0, schema u16 = 1,
session ID[16], secret ticket[32], lifetime-ms u32 = 5000.
One control session is active per coordinator; a bounded ring remembers
64 recent session ID/epoch generations. IDs, epochs and tickets use
cryptographic randomness. Tickets are never logged or persisted.

The separately authenticated video socket must present an attach envelope
with that epoch, sequence 1 and 52-byte payload: subtype u8 = 2,
reserved u8 = 0, schema u16 = 1, session ID[16], ticket[32].
The host checks the same tablet identity and matching ID/epoch/ticket.
The ticket expires exactly five seconds after host session creation,
is single-use even on a failed attachment, and is cleared on close.
Successful attachment receives video control sequence 1, same epoch,
payload `[3, 0, 0, 1]`. Subsequent control and video sequences each
start at 2 in independent sequence spaces.

Setup has an absolute five-second deadline and cancellation closes blocked
I/O. A failed video setup invalidates the binding; its owner closes control
too. Closing the Android control owner closes its associated video socket.
These are admission primitives, **not running capture/decoder/input pumps**.
`wifi-pair -verify-session` and the isolated API-33+ probe exercise fresh
saved-trust channels without media. API-34 Tab A8 evidence is recorded in
`docs/performance/tab-a8-wifi-session-2026-10-22.json`; automatic reconnect,
normal-app availability and performance acceptance are still outstanding.

**Synthetic Wi-Fi media (isolated test preview only).** The Android Wi-Fi
receiver (`video/WiFi*.kt`) validates a bounded baseline-AVC stream before
any MediaCodec use; this is not wired into the product display path. The
config SPS must be progressive constrained baseline within the negotiated
level and maxima; the coded size may exceed the visible size only by
macroblock alignment padding (crop under 16 px) and must stay within the
maxima rounded up to 16; `max_num_ref_frames` must fit the level's decoded
picture buffer (MaxDpbMbs / coded macroblocks, capped at 16). Each access
unit is one AUD-delimited picture: all its slices must share PPS, IDR flag,
`nal_ref_idc` zero/non-zero status, `frame_num`, `idr_pic_id` and (POC type
0) `pic_order_cnt_lsb`, with strictly increasing `first_mb_in_slice`;
otherwise the stream is rejected. On end-of-stream the decoder drains only
after any held post-flush recovery IDR has been submitted.

Host side, `internal/wifilan.AUPacketizer` converts the encoder's per-NAL
stream into this AU format (not yet connected to the product capture
pipeline): it prepends an AUD (`primary_pic_type` 0 for IDR, 1 otherwise),
strips in-band SPS/PPS/SEI/filler (SPS/PPS are kept for the decoder config
and a changed pair is reported), and requires one slice per picture so a
picture NAL ends its AU with no added frame of latency. Multi-slice,
partitioned or start-code-less input is rejected.

The video session sends packets to a `videoSink` and reads tablet messages
from a `feedbackSource` (`host/video_sink.go`); USB and ADB use the
`[type][len][payload]` byte stream and JSON lines. A paired Wi-Fi video
socket supplies its own (`host/wifi_video_sink.go`): `wifiVideoSink` sends
one config frame (schema 1,
width/height read from the SPS (the tablet requires the config size to equal the SPS size), fps from the config packet, SPS, PPS)
when both parameter sets are known, then waits for the tablet's decoder-ready
control record, then sends AU frames from sequence 3 with capture time and
`1000000/fps` duration. Unknown packet types, oversized packets, pictures
before parameter sets and mid-session SPS/PPS changes fail the sink closed
(the first implementation reconnects). `wifiInputConn` presents the control
socket as a byte stream: tablet-to-host and host-to-tablet bytes travel in
`FrameInput` payloads of at most 4096 bytes, each direction authenticated by
the session epoch with strictly increasing sequence numbers; the bytes are the same mux frames as on USB. `wifiVideoConn` is the video socket as the session sees it, and its `wifiFeedback` is the session's feedback source. Without the negotiated video-stats feature (bit 1) the feedback source stays silent until close and adaptive bitrate stays idle. With it, the tablet sends control records on the video socket (same epoch, sequence 2 upward after the attach record), each read as one tablet message:

| Control subtype | Payload | Meaning |
| --- | --- | --- |
| 8 | `[8,0,0,1]` + one-line JSON in the §3.0 `clientStatsMsg` schema | Decode stats, every 500 ms |
| 9 | `[9,0,0,1]` | Keyframe request: the tablet discarded queued access units and is waiting for an IDR |

Any other record type, epoch or a replayed sequence ends the video session. A keyframe request restarts the encoder at the same rung (at most once per second; a request inside that window is held, not dropped), so the tablet recovers in about 300 ms instead of waiting up to the 2 s GOP.

#### 3.8.1 Host product startup and Android client pieces (development preview)

- The host starts the paired Wi-Fi path only when `DRAWSPLAY_FEATURE_WIFI` is
  not `0`/`false`/`no`/`off` (available by default), the **Wi-Fi** toggle in the web UI configuration (above Advanced
  settings, setting `pairedWifiEnabled`) is on, a network interface is chosen
  (`pairedWifiInterface`, falling back to `DRAWSPLAY_WIFI_INTERFACE`) and a
  paired peer is saved. Otherwise nothing changes. Saving the toggle or
  interface restarts only the paired runtime, never USB. A discovery loop
  yields to USB: it skips candidates while a non-Wi-Fi transport owns the
  session.
- Pairing is done in the web UI Host overview, which shows a Wi-Fi pairing card
  only while the toggle is saved on. Turning the toggle on with nobody paired
  generates an eight-digit code (valid 120 s) shown there; the card also offers
  "Show pairing code" / "Pair another tablet". The tablet must have its Wi-Fi
  connect panel open (it advertises `pairing=1`); the host then dials it, and
  once the code and both TLS identities verify the card asks for **Approve** or
  **Deny**. Only approval saves trust. A failed code check (a mistyped code, or
  another device on the network that advertised or connected first) does not
  end pairing: the host keeps the same code, says a check failed, and looks
  again, preferring tablets that have not failed (one that has is retried
  after 3 s if nobody else answers), up to the invitation's 5 checks; the
  tablet asks for the code again, up to 3 checks per panel. Each failed check
  gives a wrong peer one guess at the code. Pinned identities are checked by
  key only: certificate validity dates are ignored on both sides, so a wrong
  clock on either device cannot break a pairing. The paired runtime is stopped while
  pairing (it holds the trust-store lock) and restarted afterwards. API:
  `GET /api/wifi/pairing`, `POST /api/wifi/pairing/{start,approve,deny,cancel}`,
  `POST /api/wifi/revoke` (CSRF protected, 404 when the feature flag is off).
  The `wifi-pair` CLI remains for development.
- While a tablet is paired, the card's idle states name it with its approval
  fingerprint and offer **Forget this tablet**. It asks to confirm (naming the
  tablet), then posts `/api/wifi/revoke`: a pairing attempt in flight is
  cancelled, the runtime stops (releasing the trust-store lock), the peer is
  removed from the trust store and the runtime restarts, so the revoked
  tablet's session ends and discovery stops. It can pair again with a fresh
  code and this host keeps nothing of it; the revocation lands in the
  security event log (§2.1). Revoking with nothing paired is 409. This is the
  host-side mirror of the tablet's "Forget wireless host" below: that clears
  the tablet's own record, this clears the computer's trust.
- While a `wifi-paired` session is active, `/api/status` reports
  `activeTransport` and the Host overview shows "Wi-Fi: connected to <name>"
  instead of the USB/ADB lines and hides the accessory-mode button. The tablet's
  native info is shown on its own line as "Target Information: …".
  Below the connection line a live signal indicator (4 bars plus
  "Signal: Excellent/Good/Fair/Weak (dBm) · Mbps · band") renders the
  tablet-reported Wi-Fi link (≥ −55 / ≥ −67 / ≥ −75 dBm thresholds),
  refreshed with each status poll (~2 s).
- Paired sessions use transport `wifi-paired` and an opt-in H.264 baseline
  encoder shape (ffmpeg only, level 5.0, no native media, no temporal
  layering). USB encoder arguments are unchanged.
- Adaptive bitrate on Wi-Fi uses the upstream stats above with two Wi-Fi-only rules: tablet frame drops count as congestion only when they reach 10% of the frames received in the report, excluding `staleFrames` (the catch-up skips after an airtime stall; the stall already ended and a step-down restart would only add a freeze, while real saturation still steps down through the 300 ms slow-write signal) (isolated jitter drops would otherwise walk the ladder to ~0.7 Mbps without helping), and the ladder never steps below an eighth of its top. USB thresholds are unchanged.
- Wi-Fi session fps is resolution agnostic: it follows the display refresh like USB (60 on this X11 host) at every resolution, with no decoder-derived cap. A cap tried at 54 fps for the SM-X200 decoder (`OMX.sprd.h264.decoder`, rated 491,520 MB/s; 1920x1200@60 needs 540,000) removed its queue overflows at native size, but a non-divisor rate on a 60 Hz desktop repeats a frame about every 9 and showed as stutter on motion. At native 1920x1200@60 that decoder therefore still overflows occasionally; the tablet requests a keyframe and recovers in about 300 ms.
- Wi-Fi delivery stalls (airtime contention can hold pictures for 100-500 ms, then deliver them in one burst) are absorbed, not discarded: when the tablet's access-unit queue is full the network reader waits up to the queue age bound for the decoder to free a slot (TCP backpressure), and late pictures are still decoded while newest-output rendering skips the stale ones. Discarding cannot make the link deliver sooner; it only adds a keyframe request, an encoder restart (130-325 ms with no frames) and an IDR. Queue discards, and therefore keyframe requests, are left to a decoder that frees no slot within the bound or a picture that waits past it.
- Android has `WiFiControlLink` (control socket as a byte stream),
  `WiFiVideoPlayer` (receive plus decode, sends decoder-ready `[7,0,0,1]`
  after the decoder exists, then the stats and keyframe-request records
  when negotiated) and an additive paired-socket input candidate that
  is always last, so USB and accessory ordering are unchanged.
- The tablet app hosts the paired session itself while `MainActivity` is
  started (`WiFiPairedSessionHost`): with a saved paired host it advertises
  `_drawsplay-tablet._tcp` (v=2, videoPort, streaming=1), accepts the host's
  control and video sockets only from a directly connected IPv4 peer, offers
  the control link to `InputChannel`, and plays video on the existing surface.
  Without saved trust it does nothing.
- USB always wins. The tablet does not offer or keep Wi-Fi while a USB
  accessory is attached or the tablet is USB-powered with adb enabled; it
  closes any Wi-Fi session, stops advertising, and the host releases the
  display so USB connects. The host refuses USB while a Wi-Fi session is
  active, so this tablet-side rule is what hands over.
- Pairing is part of the regular app's main screen, styled like the host web
  UI (dark panel, blue accent). The "Wi-Fi connect" button on the "Waiting for
  host" screen reveals a pairing panel (`WiFiPairingSession`). Enter the eight-digit code shown in the
  host web UI Host overview. The paired session is paused while the panel is
  open and the panel closes when the app leaves the foreground. Trust is
  stored in the Android Keystore backed store.
- When a saved Wi-Fi pairing exists, the waiting screen also offers
  **Forget wireless host**. It disables pairing/reset controls while cancelling
  reconnect, closes listening/handshaking/active paired sockets, withdraws the
  paired input candidate, and removes the tablet's saved encrypted host record
  (including AtomicFile backup/pending records) on a worker, not the UI thread.
  Cancelled session generations cannot publish old sockets or overwrite a new
  session's state. The reset gate and serial file worker are process-owned,
  so recreating the activity cannot reconnect during deletion or abandon a
  reset; late UI callbacks are ignored after destruction. The button also works for unreadable trust without opening
  the Keystore. Successful reset hides the button and directs the user to
  **Wi-Fi connect** for a different host; deletion failures are logged and
  displayed with retry, without resuming the old pairing. USB transport,
  tablet identity keys, and per-host display preferences are not reset.
  This is tablet-local forgetting, not remote removal of the old host's peer
  record; pairing a host again still requires the normal code/approval flow.
  No wire protocol changes.
- Local setup controls scroll and adapt to the available width, system bars,
  display cutouts and IME without changing remote video/input coordinates.
  Buttons have at least 48 dp targets, explicit focus/disabled states and
  contrast-aware colors; headings, a persistent code label and polite status
  announcements support accessibility. Physical keys are forwarded only while
  the remote picture owns focus; waiting, pairing, connection dialogs and
  focused native controls handle their own keys locally.
- Pairing explains the computer-side setup and approval steps. Only successful
  SRP/TLS authentication shows **Code verified / Approve on the computer**.
  Failures use resource-based recovery guidance rather than raw exceptions;
  **Try again** cancels the old attempt and creates new code/listener futures.
  Generation checks reject stale UI callbacks. Pairing network setup runs on
  a worker. A host-confirmed durable pairing commits process reconnect state
  independently of UI/socket cancellation; a reset epoch prevents a delayed
  success from undoing a subsequent Forget. Missing Wi-Fi, saved-trust failures and Android identity failures
  have distinct statuses; neither trust nor identity is silently reset.
- The waiting screen explains USB accessory setup, permission refusal and
  retry, saved-host reconnect and USB priority (an opened USB accessory
  pauses wireless reconnect; charging or USB debugging alone does not).
  **Forget wireless host** requires a
  local-only-scope confirmation. Trying to pair with a saved host directs the
  user to forget it first instead of silently replacing trust.
- While streaming, Android **Back** opens a small **Connection options**
  dialog (resume, wireless pairing, conditional forgetting); setup Back closes
  pairing before leaving the app. AndroidX Back dispatch handles modern system
  navigation. System bars are visible during local setup and hidden only while
  displaying, with transient swipe access. There is no persistent drawing toolbar.
- Local setup follows system light/dark appearance, with expandable connection
  help. A passive, once-only Back hint can be dismissed with Back before
  opening Connection options; it never intercepts pen/touch input. Keep-awake
  and high-refresh requests are limited to foreground streaming; idle restores
  the activity's original display preference.
- A stream configuration/decoder creation is not a visible picture. The
  waiting overlay remains until first-picture readiness for USB/legacy video,
  paired video or complete tile frames; disconnect resets readiness.
- Limits advertised by the tablet: 1920x1200, 60 fps, level 5.0, 512 KiB access units, 3 queue slots. Queued access
  units older than `max(100 ms, 4 frames)` are discarded (then the tablet waits
  for an IDR and requests one). The decoder output loop drains every ready
  output and renders only the newest; superseded outputs are dropped and
  counted. Level 5.0 is required: 1920x1200 is 9000 macroblocks, above level 4.2's 8704.
- Verified on one Samsung SM-X200 (API 34) against an X11 host over Wi-Fi
  while adb ran over Wi-Fi and the USB cable stayed attached, with USB power
  and adb simulated off via `dumpsys battery unplug`: pairing, discovery, a
  1920x1200 libx264 baseline stream rendered on the tablet, tablet touch moving
  the host cursor on the virtual display, and the Wi-Fi session ending within
  seconds of USB power and adb returning. Not verified: a real cable pull,
  pen input, other tablets or hosts, and sustained-latency numbers. This
  tablet's decoder is `OMX.sprd.h264.decoder` and holds one frame back. VAAPI
  is skipped for paired Wi-Fi because it does not emit a baseline SPS. No API
  26 discovery fallback beyond skipping network-scoped NSD; Android 16+ local
  network permission is not requested.

## 4. Target MVP Functionality

1. Extend desktop onto a virtual display represented by the Android tablet. **(done — M2)**
2. Stream host-rendered frames to tablet over USB with low latency. **(done — M1)**
3. Return touch/stylus events to host and inject them into OS input stack. **(done — M3)**
4. Recover gracefully from cable disconnect/reconnect. **(done — M4: client auto-reconnect + host write deadlines/upstream-EOF dead-peer detection + adaptive bitrate)**
5. Provide per-device calibration and orientation mapping.

## 5. Planned Major Components

### 5.1 Host

- Session management and device lifecycle.
- Video capture + encode pipeline (prefer HW encode path). **(done)**
- OS virtual display integration: **(done)**
  - Windows: DrawSplay's own bundled IddCx indirect display driver.
  - Linux: Mutter ScreenCast virtual monitor (GNOME Wayland); KWin virtual output (KDE Plasma 6); headless outputs with wlr-screencopy (sway, Hyprland); virtual RandR output (X11, `vkms`); x11grab mirror fallback.
- Input injection bridge (touch/pen). **(done)**

### 5.1.1 Known verification limitations

- Linux paths (Mutter D-Bus, GStreamer pipelines, uinput injection) compile (`GOOS=linux go vet` clean) but were authored on a Windows machine and need runtime verification on Ubuntu GNOME Wayland. The GNOME virtual monitor's arrangement logic follows Mutter's source (46 and 50: configuration verification, the linear fallback layout, the stored/previous configuration lookup) and was checked against a headless GNOME Shell 50 and a simulated DisplayConfig in unit tests; recording the monitor's PipeWire node with GStreamer and the Settings interactions still need a live session. The KDE Plasma, sway and Hyprland paths follow those compositors' sources and protocols and are unit-tested against fake compositors (i3-ipc, Hyprland sockets, Wayland wire protocol); they still need live verification.
- Windows extend mode is verified live with DrawSplay's own bundled IddCx driver (Surface Pro 8 / Intel Iris Xe driving a Samsung tablet at its native 2960×1848, 120 Hz). Live `ddagrab` capture and visible pointer movement cannot be verified while the desktop session is locked (DXGI duplication returns "access denied" on locked desktops); injection calls themselves succeed.

### 5.2 Android

- Hardware decode/render pipeline (e.g., `MediaCodec` + Surface).
- Input capture subsystem (multi-touch + stylus metadata).
- Optional calibration and diagnostics UI.

## 6. Non-Goals

- Wi-Fi remains optional and disabled by default; USB is the primary transport path.
- Manual connect/disconnect UI inside the tablet app remains out of scope — the app-side connection model is zero-touch by design.
- Multi-tablet support (post-MVP).
- Advanced gesture mapping and shortcut layers (post-MVP).
- Cloud or account features.

## 7. Functional Change Policy

When behavior changes:

1. Update this file in the same change.
2. Keep protocol examples in sync with code.
3. Document backward compatibility expectations for packet changes. Protocol changes are additive. A field or framing may be removed only once no released tablet app uses it; an input connection the host cannot read is refused with an "Update DrawSplay on the tablet" warning on the settings page.

### 7.1 Windows IddCx driver: connector slots

Each virtual monitor gets an IddCx connector index from a small pool (`ConnectorPool` in `drivers/windows/idd/Driver.h`): the lowest free slot in `[0, 8)`, returned only when the monitor object is destroyed. Earlier builds used an ever-growing counter as the connector index, so after 8 monitor plugs per driver load the adapter refused new monitors ("The parameter is incorrect"). The monitor id used in shared-surface and cursor names is still unique and increasing. The fix takes effect only after the driver is rebuilt, signed and reinstalled.

## 8. DrawSplay Desktop (separate component)

`desktop/` contains an independent Rust host (`dd-host`) and client (`dd-client`) that make one Windows or Linux PC an extra display for another. It has its own wire protocol (Noise-encrypted TCP, port 47800, H.264 through ffmpeg, HID key codes) and does not use the Android protocol in section 3. User-facing behaviour is in the DrawSplay Desktop section of `README.md`; protocol, session lifecycle, timeouts and known issues are in the maintainer notes `desktop/docs/architecture.md`, `desktop/docs/known-issues.md` and the backlog in `desktop/docs/open-bugs.md`.

Desktop interaction: a no-HOST client launcher offers address entry, fitted window/fullscreen or 1:1 window, and trusted-device management. A no-argument graphical host offers Start host / Trusted devices / Quit without changing its loopback-only bind default; LAN use requires an explicit bind address. Windows uses native PowerShell/WinForms dialogs and Linux uses zenity; unavailable dialogs fall back to terminal input, while closing an available dialog cancels. `--terminal` forces terminal prompts. Pairing shows identity and SAS on both sides, expires after 120 seconds, and dismisses pending dialogs on peer loss; no answer never grants trust. `--manage-trusted` on either binary edits friendly names and confirms removals, preserving the original address label for changed-identity warnings. No last-host/display-choice preference is persisted. Reconnect clears stale frames and suppresses input, shows status inside the window/fullscreen, retries for about 60 seconds, and offers retry/management/quit on failure. Protocol and CLI connection forms remain compatible.

Pen input: winit 0.30, the client's window library, reports a pen as a touch carrying only its pressure on Windows, and as a mouse on Linux. On Windows the client therefore registers a winit message hook (`desktop/client/src/pen.rs`) that reads `POINTER_PEN_INFO` for every `WM_POINTERDOWN/UPDATE/UP` from a pen, keyed by pointer id. The matching touch is then sent as a pen with its pressure, two-axis tilt (degrees, positive x right, positive y toward the user), barrel button (bit 8) and eraser (bit 16). Linux clients send the pen as a mouse until winit's tablet support (0.31, X11 still pending upstream) can be adopted. `dd-host` injects pens through Windows Ink pointer injection, or on Linux through a uinput pen whose tilt axes declare 57 units per radian, so libinput reports real degrees (without a resolution it assumed ±64 degrees and scaled tilt to 71%).

Coordination with the Go host on Linux: both record the virtual displays they hold (RandR/Wayland outputs in use, forced HDMI connectors) in `$XDG_RUNTIME_DIR/drawsplay/display-claims.json` (flock-guarded, same format in `host/display_claims_linux.go` and `desktop/host/src/display_claims.rs`) and leave alone anything another live process has claimed, when picking an output and when cleaning up. The web UI talks to `dd-host` through a loopback control endpoint announced in `control.json` (port and 128-bit token, private to the user): one line `TOKEN status` or `TOKEN disconnect`, one JSON line back; `status.json` and `disconnect-request` remain as the fallback for older versions.

Relationship to this document: it reuses the DrawSplay Windows virtual display driver (`drivers/windows/idd`) for its Windows extra monitor, and its Linux X11 virtual-display approach (a spare RandR output) follows the same idea as the Go host. Changes to that driver's IOCTLs or monitor lifecycle must be checked against `desktop/host/src/vdisplay.rs`.
