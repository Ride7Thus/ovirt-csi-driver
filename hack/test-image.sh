#!/bin/bash
# Checks that the driver starts in an image and that the programs it calls work there.
set -o errexit
set -o nounset
set -o pipefail

engine=$1
image=$2

"$engine" run --rm --entrypoint /bin/bash "$image" -euo pipefail -c '
  uname -m
  ./ovirt-csi-driver --help 2>&1 | grep -q -- --ovks-url
  udevadm --version
  for tool in mount umount findmnt lsblk blockdev resize2fs; do
    "$tool" --version >/dev/null 2>&1 || command -v "$tool" >/dev/null || { echo "$tool is missing"; exit 1; }
  done
  command -v xfs_growfs >/dev/null
  truncate -s 400M /tmp/xfs /tmp/ext4
  mkfs -t xfs -f /tmp/xfs >/dev/null
  mkfs -F -t ext4 /tmp/ext4 >/dev/null 2>&1
  [ "$(blkid -o value -s TYPE /tmp/xfs)" = xfs ]
  [ "$(blkid -o value -s TYPE /tmp/ext4)" = ext4 ]
'
echo "$image is complete"
