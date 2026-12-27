#!/bin/busybox sh
/usr/bin/busybox --install -s /usr/bin
export PATH=/usr/bin TMPDIR=/tmp HOME=/tmp
mount -t proc proc /proc; mount -t sysfs sys /sys; mount -t devtmpfs dev /dev; mount -t tmpfs tmp /tmp
echo 3 > /proc/sys/kernel/printk
ifconfig lo 127.0.0.1 up
for m in nls_iso8859-1 nls_utf8 exfat ntfs3; do insmod /$m.ko; done
for m in raid6_pq xor xxhash_generic blake2b_generic btrfs; do insmod /$m.ko 2>/dev/null; done; mkdir -p /m/btrfs
mkdir -p /m/exfat /m/vfat /m/ntfs /m/ext4
. /todo
poweroff -f
