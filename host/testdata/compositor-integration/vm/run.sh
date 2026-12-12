#!/bin/sh
# Runs the mango input test in a KVM guest whose /dev/uinput is its own, so
# the virtual pen and touchscreen never reach this machine's desktop.
#   ./run.sh [rules|norules]
# Needs docker, qemu-system-x86_64, /dev/kvm and the drawsplay-compositors
# image (../run.sh builds it).
set -e
here=$(cd "$(dirname "$0")" && pwd)
host=$(cd "$here/../../.." && pwd)
variant=${1:-rules}
cache=${DS_VM_CACHE:-${TMPDIR:-/tmp}/drawsplay-vm}
work=$cache/work
mkdir -p "$cache" "$work"
docker build -q -t drawsplay-vm "$here" >/dev/null
id=$(docker images -q drawsplay-vm)
if [ ! -f "$cache/root-$id.img" ]; then
	rm -f "$cache"/root-*.img
	c=$(docker create drawsplay-vm)
	docker cp "$c:/boot/vmlinuz-vm" "$cache/vmlinuz"
	docker cp "$c:/boot/initramfs-vm.img" "$cache/initramfs"
	docker export "$c" > "$cache/rootfs.tar"
	docker rm "$c" >/dev/null
	# As root in a container, so the disk keeps the files' owners.
	docker run --rm -v "$cache:/c" drawsplay-vm sh -c \
		"mkdir /r && tar -xf /c/rootfs.tar -C /r && mke2fs -q -t ext4 -d /r /c/root-$id.img 8G && chown $(id -u):$(id -g) /c/root-$id.img"
	rm -f "$cache/rootfs.tar"
fi
(cd "$host" && CGO_ENABLED=0 go test -c -tags compositor_integration -o "$work/host.test" .)
{
	if [ "$variant" = rules ]; then
		echo "device_rule=name:Drawsplay Pen,monitor:Drawsplay"
		echo "device_rule=name:Drawsplay Touch,monitor:Drawsplay"
	fi
	echo "window_rule=monitor:Drawsplay,is_fullscreen:1,app_id:wev"
} > "$work/mango.conf"
cp "$cache/root-$id.img" "$cache/run.img"
qemu-system-x86_64 -enable-kvm -m 2048 -smp 2 -nographic -no-reboot \
	-kernel "$cache/vmlinuz" -initrd "$cache/initramfs" \
	-append "root=/dev/vda rw console=ttyS0 init=/vminit quiet" \
	-drive file="$cache/run.img",format=raw,if=virtio \
	-virtfs local,path="$work",mount_tag=it,security_model=none,readonly=on
