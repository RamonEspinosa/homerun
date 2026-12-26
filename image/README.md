# VM kernel and job image

Builds the guest kernel and the Ubuntu 26.04 job image that every job VM boots.
How to start such a VM is described in [docs/vm-contract.md](../docs/vm-contract.md).

```
image/build.sh [arm64|x86_64] [kernel|rootfs|all]   # default: this machine, all
image/test/run.sh                                   # prove the result in a VM
image/test/android.sh                               # try Android tests on a device, x86_64 only
image/test/stall.sh                                 # find out why a VM loses its network while it writes
python3 image/test/agent_test.py                    # test the guest agent alone, without a VM
```

The result is in `~/.cache/homerun-build/out/<arch>/`: `vmlinux`, `rootfs.img`, `manifest.json`,
plus `kernel.config` and `packages.txt` for reference.

## Requirements

Linux with access to `/dev/kvm` (on most systems, membership in the group `kvm`), unprivileged user namespaces (Ubuntu restricts them; the script says how to allow them), `/dev/net/tun`, and `curl`, `nft`, `ip`, `mke2fs`, `unshare` and `python3` 3.11 or later.
Neither root nor Docker is needed: each build runs as root inside a throwaway Firecracker VM.
It needs up to 4 GiB of disk per part, refuses to go below 3 GiB free, and removes its temporary files.

## How it works

- `versions.env` pins every version and SHA-256. Ubuntu packages come from one dated snapshot of the archive, signature-checked by apt. Docker packages are pinned by version.
- `kernel/job.config` lists what jobs need on top of Firecracker's own guest config. The build fails if any line was not applied.
- `rootfs/` is copied into the image. `usr/lib/ci-runners/init` prepares the disks, `usr/lib/ci-runners/agent` implements the contract.
- `vm.py` starts the VMs for building and testing. It is not for production: it uses no jailer.
  `vm.py run --overlay image/rootfs` tries changed guest files without a rebuild.

The other architecture is cross-built: the kernel with a cross compiler, the image through QEMU.
**A cross-built x86_64 image is untested.** One built on an x86 machine itself (2026.12.25.1) passed `image/test/run.sh` there. Build it that way, which is simpler and faster, as [docs/install.md](../docs/install.md) says, and run the test before relying on it.
Inputs are pinned, but two builds are not guaranteed to be identical byte for byte.

## Updating

Change `versions.env`, including `IMAGE_VERSION`, then build and test.
GitHub stops sending jobs to runners that are too old (63 days), but machines [replace the runner by themselves](../docs/runner-updates.md). Raise `RUNNER_VERSION` with each new image: it is what a new machine starts with.

## Publishing

**No image is published now**, so every machine builds its own. If that changes: after building and testing, `mise exec -- release/publish.sh --image x86_64` shows what a release would hold, and `--publish` uploads it. Machines take it once the owner has [signed](../docs/signing.md) the changed `release/index.json` and it is on the default branch. [docs/updates.md](../docs/updates.md) explains the rest.

- Raise `IMAGE_VERSION` for every release: a published version never changes.
- Do not publish an image that has not passed `image/test/run.sh` on a machine of its own kind.

**Licences.** Handing the image to anyone else is distribution. Much of it is GPL software (kernel, Ubuntu packages, QEMU), so version numbers are not enough: offer the complete source beside the image, including the kernel config, Ubuntu's source packages and QEMU's source.
[SOURCES.md](SOURCES.md) says where the source of each part is, and what is still open. The licence texts are in the image, in `/usr/share/doc`: packages, Node and `gh` bring theirs along, and those of `yq`, QEMU and the GitHub runner are in `rootfs/`. Image 2026.12.24.1 did not have the last three, nor the one of this project's own files.
