#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Print the loop devices of the volume files of a kind host cluster: one line
# for each device, with the device and the file that it sits on.
#
# up.sh, down.sh and the pod VM lane ask it which loop devices are theirs. It
# answers by the file itself, the device number and the inode that the kernel
# keeps for each loop device, and not by the path of the file. A path does not
# say whose file it is. The loop devices belong to the kernel of the machine,
# and two containers on one machine can each have a file with the same path:
# two jobs of one CI run on one node have that. Each then sees the loop
# devices of the other under the path of its own files. A script that took a
# device by its path detached the volumes of the other job.
#
# One kind of device is taken by its path: a device whose file is deleted. A
# file that is gone has no inode to compare, and no cluster that runs has a
# volume file that is deleted, so such a device is one that a tear down left.
#
# A loop device with no node in /dev is not printed. up.sh makes the node of
# each device that it attaches, so a device with no node here is not of this
# machine's up.sh. Run it as root: it opens the devices.
#
# Usage: loop-devices.sh PATH...
#   PATH is a volume file, or a directory with volume files. For a directory
#   it also prints each device whose file was in the directory and is deleted.

set -euo pipefail

python3 - "$@" <<'EOF'
import fcntl
import glob
import os
import stat
import struct
import sys

LOOP_GET_STATUS64 = 0x4C05
LOOP_INFO64_SIZE = 232
DELETED = " (deleted)"

# The file itself: the device number and the inode, as stat gives them.
files = {}
directories = []
for path in sys.argv[1:]:
    if os.path.isdir(path):
        directories.append(os.path.realpath(path) + "/")
        candidates = sorted(os.path.join(path, name) for name in os.listdir(path))
    else:
        candidates = [path]
    for candidate in candidates:
        try:
            status = os.stat(candidate)
        except OSError:
            continue
        if stat.S_ISREG(status.st_mode):
            files[(os.major(status.st_dev), os.minor(status.st_dev), status.st_ino)] = candidate

for entry in sorted(glob.glob("/sys/block/loop*")):
    node = "/dev/" + os.path.basename(entry)
    try:
        with open(entry + "/loop/backing_file") as name:
            backing = name.read().rstrip("\n")
    except OSError:
        continue  # a loop device with no file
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
    # lo_device and lo_inode of the file. The kernel packs a device number as
    # the minor's low byte, twelve bits of the major, and the rest of the
    # minor above them.
    packed, inode = struct.unpack_from("=QQ", info, 0)
    major = (packed >> 8) & 0xFFF
    minor = (packed & 0xFF) | ((packed >> 12) & 0xFFF00)
    if (major, minor, inode) in files:
        print(node, files[(major, minor, inode)])
    elif backing.endswith(DELETED) and any(backing.startswith(directory) for directory in directories):
        print(node, backing)
EOF
