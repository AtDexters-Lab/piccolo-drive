#!/bin/sh
# set-up.sh: from now on this box shares any Btrfs disk with the label "piccolo" that is plugged in, also after a restart.
# set-up.sh NAME: the same, and the disk that is plugged in now is a new one and gets this name.
set -e
cd "$(dirname "$0")"
install -m 755 piccolo-share /usr/local/bin/piccolo-share.new
mv /usr/local/bin/piccolo-share.new /usr/local/bin/piccolo-share
install -m 644 90-piccolo-disk.rules /etc/udev/rules.d/
install -m 644 90-piccolo-net.conf /etc/sysctl.d/
sysctl -q -p /etc/sysctl.d/90-piccolo-net.conf
install -m 644 disk.mount piccolo-drive.service /etc/systemd/system/
mkdir -p /disk
udevadm control --reload; systemctl daemon-reload; systemctl -q reenable disk.mount piccolo-drive.service
disk=$(readlink -f /dev/disk/by-label/piccolo) && [ -b "$disk" ] || { echo "ready, no disk is plugged in"; exit 0; }
udevadm trigger -c add "/sys/class/block/$(basename "$disk" | tr -d 0-9)"; udevadm settle
systemctl start disk.mount
if [ -n "$1" ]; then
	systemctl stop piccolo-drive.service # it writes the same file
	piccolo-share -dir /disk -new -name "$1"
fi
systemctl restart piccolo-drive.service; sleep 2; systemctl is-active disk.mount piccolo-drive.service
