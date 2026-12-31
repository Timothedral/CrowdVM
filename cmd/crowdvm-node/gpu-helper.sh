#!/bin/sh
# Installed by `sudo crowdvm-node gpu setup`; crowdvm-node runs it through sudo.
# Moves an NVIDIA GPU, with everything else in its slot, between this machine's
# driver, where sandboxes share it, and vfio-pci, where one has it to itself.
#   crowdvm-gpu status | share ADDR | whole ADDR
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
CARDS="@CARDS@"
OWNER="@USER@"
DEV=/sys/bus/pci/devices

drv() { d=$(readlink "$DEV/$1/driver") && basename "$d" || echo none; }
fail() { echo "$*" >&2; exit 1; }

# who FILE...: "name (pid)" of the programs that have one of them open
who() {
  set -- $(for f; do echo "-o -lname $f"; done)
  shift
  find /proc/[0-9]*/fd "$@" 2>/dev/null | cut -d/ -f3 | sort -u | while read -r p; do
    printf '%s (%s) ' "$(cat "/proc/$p/comm" 2>/dev/null)" "$p"
  done
}

# free FILE...: wait until nothing has them open. The kernel would wait for that
# for ever, with the GPU half gone.
free() {
  i=0
  while w=$(who "$@") && [ -n "$w" ]; do
    i=$((i + 1))
    [ $i -lt 20 ] || fail "in use on this machine by $w"
    sleep 0.5
  done
}

release() { # FUNCTION OVERRIDE
  echo "$2" >"$DEV/$1/driver_override"
  [ ! -e "$DEV/$1/driver" ] || echo "$1" >"$DEV/$1/driver/unbind"
}
probe() { echo "$1" >/sys/bus/pci/drivers_probe; }

node_files() { # the device files of the GPU in the NVIDIA driver
  minor=$(sed -n 's/^Device Minor:[[:space:]]*//p' "/proc/driver/nvidia/gpus/$card/information" 2>/dev/null)
  echo "/dev/nvidia${minor:-none}"
  for n in "$DEV/$card"/drm/card* "$DEV/$card"/drm/renderD*; do
    [ ! -e "$n" ] || echo "/dev/dri/$(basename "$n")"
  done
}

cmd=${1:-}
if [ "$cmd" = status ]; then
  for c in $CARDS; do echo "$c $(drv "$c")"; done
  exit 0
fi
card=${2:-none}
case "$card" in *[!0-9a-f:.]*) card=none ;; esac
case " $CARDS " in *" $card "*) ;; *) fail "not a GPU of crowdvm-node gpu setup: $card" ;; esac
exec 9>/run/crowdvm-gpu.lock
flock -w 20 9 || fail "another GPU is still being moved"
slot=${card%.*}
fns=$(cd "$DEV" && echo "$slot".*)
group=/dev/vfio/$(basename "$(readlink "$DEV/$card/iommu_group")")

case $cmd in
  whole)
    if [ "$(drv "$card")" != vfio-pci ]; then
      systemctl stop nvidia-persistenced 2>/dev/null || true # it holds every GPU
      free $(node_files)
    fi
    modprobe vfio-pci
    for f in $fns; do
      [ "$(drv "$f")" = vfio-pci ] || { release "$f" vfio-pci; probe "$f"; }
      [ "$(drv "$f")" = vfio-pci ] || fail "$f did not go to vfio-pci"
    done
    udevadm settle -t 5 || true
    chown "$OWNER" "$group" ;;
  share)
    # OpenGL needs modeset=1; fbdev=0 keeps the console off this GPU's screens.
    if [ "$(cat /sys/module/nvidia_drm/parameters/modeset 2>/dev/null)" != Y ]; then
      modprobe -r nvidia-drm 2>/dev/null || fail "nvidia-drm runs without modeset=1 and is in use"
      modprobe nvidia-drm modeset=1 fbdev=0
    fi
    if [ "$(drv "$card")" != nvidia ]; then
      [ ! -e "$group" ] || free "$group"
      for f in $fns; do release "$f" ""; done
      # The GPU last: the NVIDIA driver crashed the kernel when its HDMI audio had no driver yet.
      for f in $fns; do [ "$f" = "$card" ] || probe "$f"; done
      probe "$card"
      [ "$(drv "$card")" = nvidia ] || fail "$card did not go to the nvidia driver but to $(drv "$card")"
      udevadm settle -t 5 || true
    fi
    # One file per GPU, also for those with VFIO now: sandboxes that share this one must not see them later.
    i=0
    for v in "$DEV"/*/vendor; do
      d=${v%/vendor}
      case "$(cat "$v") $(cat "$d/class")" in "0x10de 0x03"*)
        [ -e /dev/nvidia$i ] || mknod -m 666 /dev/nvidia$i c 195 $i
        i=$((i + 1)) ;;
      esac
    done
    for n in "$DEV/$card"/drm/renderD*; do chown "$OWNER" "/dev/dri/$(basename "$n")"; done ;;
  *) fail "usage: crowdvm-gpu status | share ADDR | whole ADDR" ;;
esac
