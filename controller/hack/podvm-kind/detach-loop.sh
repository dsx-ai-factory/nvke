#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Detach loop devices, each with every loop device that sits on it.
#
# down.sh calls it for the loop devices of the volumes. The kubelet of a kind
# node holds a block volume of a pod that runs through a loop device of its
# own, with the volume as its file. kind delete cluster kills that kubelet with
# its node, and its loop device stays in the kernel. A volume with such a
# device on it does not go: losetup --detach only marks it, and the kernel
# keeps it, with the file under it, until the last user lets it go.
#
# So this script first detaches each loop device whose file is the device
# itself, and then the device. Run it as root.
#
# Usage: detach-loop.sh /dev/loopN...

set -euo pipefail

# loops_on DEVICE: the loop devices whose file is the block device DEVICE.
# losetup cannot tell: the file of a loop device of a kubelet is a path of a
# mount namespace that is gone, and losetup prints "/" for it. The kernel
# gives the device number of the file of each loop device, lo_rdevice of
# LOOP_GET_STATUS64. A loop device that was made in a kind node has no node in
# a /dev that is not a devtmpfs, as in a container, so a missing node is made.
loops_on() {
  python3 - "$1" <<'EOF'
import fcntl
import glob
import os
import stat
import struct
import sys

LOOP_GET_STATUS64 = 0x4C05
LOOP_INFO64_SIZE = 232
LO_RDEVICE_OFFSET = 16

target = os.stat(sys.argv[1]).st_rdev
for entry in sorted(glob.glob("/sys/block/loop*")):
    node = "/dev/" + os.path.basename(entry)
    if node == sys.argv[1] or not os.path.exists(entry + "/loop/backing_file"):
        continue
    if not os.path.exists(node):
        with open(entry + "/dev") as number:
            major, minor = (int(part) for part in number.read().split(":"))
        os.mknod(node, 0o660 | stat.S_IFBLK, os.makedev(major, minor))
    try:
        fd = os.open(node, os.O_RDONLY)
    except OSError:
        continue
    try:
        info = fcntl.ioctl(fd, LOOP_GET_STATUS64, bytes(LOOP_INFO64_SIZE))
    except OSError:
        continue
    finally:
        os.close(fd)
    # The kernel packs a device number as the minor's low byte, twelve bits of
    # the major, and the rest of the minor above them.
    packed = struct.unpack_from("=Q", info, LO_RDEVICE_OFFSET)[0]
    major = (packed >> 8) & 0xFFF
    minor = (packed & 0xFF) | ((packed >> 12) & 0xFFF00)
    if os.makedev(major, minor) == target:
        print(node)
EOF
}

# attached DEVICE: the loop device has a file.
attached() { [[ -e "/sys/block/${1##*/}/loop/backing_file" ]]; }

for device in "$@"; do
  if [[ ! -b "${device}" ]]; then
    echo "detach-loop: ${device} is not a block device" >&2
    continue
  fi
  # An assignment, so that a look that fails ends the script.
  uppers="$(loops_on "${device}")"
  for upper in ${uppers}; do
    echo "detach-loop: ${upper} is a loop device on ${device}, detaching it first" >&2
    losetup --detach "${upper}"
  done
  # A device that an earlier detach marked is gone as soon as nothing sits on
  # it, and a second detach then finds no device.
  attached "${device}" || continue
  losetup --detach "${device}" || ! attached "${device}"
done
