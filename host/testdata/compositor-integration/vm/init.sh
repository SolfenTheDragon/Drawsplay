#!/bin/sh
# PID 1 of the guest: udev, seatd, mango on vkms with libinput, then the
# input test from the shared folder /it. Everything runs as root.
export PATH=/usr/bin HOME=/root
mount -t proc proc /proc
mount -t sysfs sys /sys
mount -t devtmpfs dev /dev 2>/dev/null
mkdir -p /dev/pts /dev/shm
mount -t devpts devpts /dev/pts
mount -t tmpfs tmpfs /dev/shm
mount -t tmpfs tmpfs /run
mount -t tmpfs tmpfs /tmp
mkdir -p /it
modprobe 9pnet_virtio; modprobe 9p
mount -t 9p -o trans=virtio,version=9p2000.L,ro it /it
for m in vkms uinput evdev; do modprobe $m; done
/usr/lib/systemd/systemd-udevd --daemon
udevadm trigger --action=add
udevadm settle
seatd -g root > /tmp/seatd.log 2>&1 &
sleep 0.5
export XDG_RUNTIME_DIR=/run/user/0 LIBSEAT_BACKEND=seatd WLR_BACKENDS=drm,libinput WLR_RENDERER_ALLOW_SOFTWARE=1
mkdir -p -m 700 $XDG_RUNTIME_DIR ~/.config/mango
cp /it/mango.conf ~/.config/mango/config.conf
mango > /tmp/comp.log 2>&1 &
for i in $(seq 100); do [ -S $XDG_RUNTIME_DIR/wayland-0 ] && break; sleep 0.1; done
echo "==== mango config:"; cat ~/.config/mango/config.conf
cd /it
DS_IT_COMPOSITOR=mango DS_IT_RUNTIME=$XDG_RUNTIME_DIR DS_IT_INPUT=1 \
    /it/host.test -test.run 'CompositorIntegrationMangoInput' -test.v -test.count=1 2>&1 | tee /tmp/test.log
if [ -n "$DS_VM_DEBUG" ] || ! grep -q "^ok\|^PASS" /tmp/test.log 2>/dev/null; then
	echo "==== input devices:"
	for d in /sys/class/input/event*; do
		n=/dev/input/$(basename $d)
		echo "$n: $(cat $d/device/name) | $(udevadm info -q property -n $n | grep -E '^(ID_INPUT[A-Z_]*|ID_SEAT|LIBINPUT[A-Z_]*)=' | tr '\n' ' ')"
	done
	echo "==== mango log:"; grep -vE "xkbcomp|^\s*>|Could not resolve keysym" /tmp/comp.log | tail -50
fi
poweroff -f
