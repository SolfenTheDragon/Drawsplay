# Real compositors for compositor_integration_linux_test.go (see run.sh).
FROM archlinux:latest
RUN pacman -Syu --noconfirm --needed sway swaybg hyprland mangowm wlr-randr xorg-xwayland mesa procps-ng libcap >/dev/null \
 && setcap -r /usr/bin/sway \
 && useradd -m -u 1000 tester && mkdir -p /run/user/1000 && chown tester:tester /run/user/1000 && chmod 700 /run/user/1000 \
 && mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix
USER tester
ENV XDG_RUNTIME_DIR=/run/user/1000 HOME=/home/tester
