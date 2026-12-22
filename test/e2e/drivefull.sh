#!/usr/bin/env bash
# drivefull.sh WORKDIR IMAGE.qcow2
# Runs the tests that need a small, really full file system, on a tmpfs in a
# namespace of its own (no root). WORKDIR: on a normal drive, for the image.
# Needs KVM, 5 GB of memory and about 3 minutes.
set -euo pipefail
cd "$(dirname "$0")/../.."
w=$(realpath "$1") img=$(realpath "$2")
mkdir -p "$w"/{bin,images,small,tmp}
go test -c -o "$w/bin/qemu.test" ./internal/node/vm/qemu
go test -c -o "$w/bin/store.test" ./internal/server/store
rm -f "$w"/images/{import.qcow2,test-img.json} # of a run before
cp --reflink=auto "$img" "$w/images/import.qcow2"
export w TMPDIR="$w/tmp" CROWDVM_SMALL_DIR="$w/small" CROWDVM_E2E=1
unshare -rUm bash -euc '
  mount -t tmpfs -o size=2g none "$w/small"
  (cd internal/server/store && "$w/bin/store.test" -test.v -test.run FullDrive)
  umount "$w/small"
  mount -t tmpfs -o size=3g none "$w/small"
  mkdir "$w/small/images" && mount --bind "$w/images" "$w/small/images"
  cd internal/node/vm/qemu && exec "$w/bin/qemu.test" -test.v -test.run E2EDriveFull -test.timeout 8m'
