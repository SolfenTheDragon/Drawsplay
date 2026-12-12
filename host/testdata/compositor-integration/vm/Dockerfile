# A bootable guest for the input tests: the compositor image, a kernel and
# an initramfs that mounts a virtio disk. run.sh turns it into a disk image.
FROM drawsplay-compositors
USER root
RUN pacman -Syu --noconfirm --needed linux mkinitcpio seatd wev e2fsprogs \
    && kver=$(ls /usr/lib/modules | head -1) \
    && printf 'MODULES=(virtio_pci virtio_blk ext4)\nHOOKS=(base modconf)\n' > /etc/mkinitcpio-vm.conf \
    && mkinitcpio -c /etc/mkinitcpio-vm.conf -k "$kver" -g /boot/initramfs-vm.img \
    && cp "/usr/lib/modules/$kver/vmlinuz" /boot/vmlinuz-vm \
    && pacman -Scc --noconfirm
COPY init.sh /vminit
RUN chmod 755 /vminit
