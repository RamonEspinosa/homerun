#!/usr/bin/env bash
# Why does a VM's network stand still while it writes? image/test/stall.sh <case>
#
#   held    disks in memory; one write is held for 12 s, as by a slow disk
#   memory  disks in memory, nothing held
#   card    disks in CARD_DIR, on the disk that is under suspicion
#   async   like card, but Firecracker writes with io_uring, beside its device thread
#   root    disks in memory; one read of the root disk is held for 12 s
#   both    like async, and the VM keeps reading its root disk, which is not in memory
#
# SYNC_ROOT=1  leaves the root disk to the device thread, as homerun did at first
# FILL    how much to write, in MB
# IMAGE  folder with an image. TOOLS  folder with firecracker and slirp4netns.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
case ${1:-} in
  held) dir=/dev/shm fill=300 more=(--hold-write 12) ;;
  memory) dir=/dev/shm fill=1200 more=() ;;
  card) dir=${CARD_DIR:?} fill=1200 more=() ;;
  async) dir=${CARD_DIR:?} fill=1200 more=(--io-engine Async) ;;
  root) dir=/dev/shm fill=300 more=(--hold-read 12 --io-engine Async --env READ_ROOT=1) ;;
  both) dir=${CARD_DIR:?} fill=600 more=(--io-engine Async --forget-root --env READ_ROOT=1) ;;
  *) sed -n '2,14s/^# \?//p' "$0"; exit 2 ;;
esac
[ -z "${SYNC_ROOT:-}" ] || more+=(--sync-root)
VM_RUN_DIR=$(mktemp -d "$dir/ci-stall.XXXXXX")
export VM_RUN_DIR
trap 'rm -rf "$VM_RUN_DIR"' EXIT
echo "##### $1"
python3 "$here/../vm.py" --tools "${TOOLS:?}" --cpus 2 --memory 1024 run --image "${IMAGE:?}" --scratch-gib 2 \
  --watch "${more[@]}" --env FILL_MB="${FILL:-$fill}" --console "$VM_RUN_DIR/console.log" --script "$here/writes.sh"
grep -aE "WATCHDOG|TX timeout" "$VM_RUN_DIR/console.log" || echo "no transmit timeout in the VM's log"
