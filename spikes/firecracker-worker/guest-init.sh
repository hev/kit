#!/bin/sh
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts
mount -t devpts devpts /dev/pts
mount -t tmpfs -o size=768m tmpfs /run
mkdir -p /run/home /run/tmp
mount -t tmpfs -o size=128m tmpfs /tmp
ip link set lo up
exec /usr/bin/python3 /guest.py
