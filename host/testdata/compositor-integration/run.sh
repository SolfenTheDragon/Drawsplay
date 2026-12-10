#!/bin/sh
# Runs compositor_integration_linux_test.go against real compositors, each
# headless in a container, on the host's GPU render node (mango's renderer
# needs one). Usage: run.sh [mango|sway|hyprland]...
#
# Needs Docker and Go. Builds the test binary here and runs it in the
# container as an unprivileged user.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
host=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
(cd "$host" && go test -tags compositor_integration -c -o "$work/host.test" .)
docker build -q -t drawsplay-compositors "$here" >/dev/null
render=/dev/dri/renderD128
group=$(stat -c %g "$render")

status=0
for comp in "${@:-mango sway hyprland}"; do
	echo "=== $comp"
	docker run --rm --device "$render" --group-add "$group" -v "$work:/it:ro" -e COMP="$comp" drawsplay-compositors sh -c '
		export WLR_BACKENDS=headless WLR_LIBINPUT_NO_DEVICES=1
		case $COMP in
		mango)
			mkdir -p ~/.config/mango
			echo "root_color=0xff0000ff" > ~/.config/mango/config.conf
			mango > /tmp/comp.log 2>&1 & ;;
		sway)
			printf "output * bg #ff0000 solid_color\nxwayland enable\n" > /tmp/sway.conf
			sway -c /tmp/sway.conf > /tmp/comp.log 2>&1 & ;;
		hyprland)
			# Hyprland cannot run headless: it runs nested in a headless
			# mango (sway 1.12 lacks the xdg_wm_base version it needs).
			mkdir -p ~/.config/mango && : > ~/.config/mango/config.conf
			mango > /tmp/parent.log 2>&1 &
			for i in $(seq 50); do [ -S $XDG_RUNTIME_DIR/wayland-0 ] && break; sleep 0.1; done
			mkdir -p ~/.config/hypr
			# Hyprland 0.57 loads only a Lua configuration.
			printf "hl.config({ misc = { background_color = \"rgb(ff0000)\", disable_hyprland_logo = true, disable_splash_rendering = true } })\n" > ~/.config/hypr/hyprland.lua
			WAYLAND_DISPLAY=wayland-0 Hyprland > /tmp/comp.log 2>&1 &
			for i in $(seq 100); do [ -n "$(ls $XDG_RUNTIME_DIR/hypr/*/.socket.sock 2>/dev/null)" ] && break; sleep 0.1; done
			export DS_IT_WAYLAND=$(cd $XDG_RUNTIME_DIR && ls wayland-? | grep -vx wayland-0 | head -1) ;;
		esac
		for i in $(seq 50); do ls $XDG_RUNTIME_DIR/wayland-* >/dev/null 2>&1 && break; sleep 0.1; done
		sleep 1
		DS_IT_COMPOSITOR=$COMP DS_IT_RUNTIME=$XDG_RUNTIME_DIR /it/host.test -test.count=1 -test.v -test.run CompositorIntegration
		rc=$?
		[ $rc = 0 ] || { echo "--- compositor log:"; tail -30 /tmp/comp.log; }
		exit $rc' || status=1
done
exit $status
