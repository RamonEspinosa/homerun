# VM kernel and job image

Builds the guest kernel and the Ubuntu 26.04 job image that every job VM boots.
How to start such a VM is described in [docs/vm-contract.md](../docs/vm-contract.md).

```
image/build.sh [arm64|x86_64] [kernel|rootfs|all]   # default: this machine, all
image/build.sh --without-runner ...                 # as it is published
image/test/run.sh                                   # prove the result in a VM
image/test/android.sh                               # try Android tests on a device, x86_64 only
image/test/stall.sh                                 # find out why a VM loses its network while it writes
python3 image/test/agent_test.py                    # test the guest agent alone, without a VM
python3 -I image/sources.py collect [arm64|x86_64]  # get the source that goes with a published image
mise exec -- python3 -I image/notices.py            # list the licences again, after new versions
```

The result is in `~/.cache/homerun-build/out/<arch>/`: `vmlinux`, `rootfs.img`, `manifest.json`,
plus `kernel.config` and `packages.txt` for reference, and `sources.txt`, `licences.txt`, `files.txt` and `build.sha256`, which `sources.py` checks before an image is published.

## Requirements

Linux with access to `/dev/kvm` (on most systems, membership in the group `kvm`), unprivileged user namespaces (Ubuntu restricts them; the script says how to allow them), `/dev/net/tun`, and `curl`, `nft`, `ip`, `mke2fs`, `unshare` and `python3` 3.11 or later.
Neither root nor Docker is needed: each build runs as root inside a throwaway Firecracker VM.
`sources.py` and `notices.py` also need `gpgv`, `sources.py` needs `git` and a clone of this repo, and `notices.py` needs Go and `dpkg-deb`.
A build needs up to 4 GiB of disk per part, refuses to go below 3 GiB free, and removes its temporary files.

## How it works

- `versions.env` pins every version and SHA-256. Ubuntu packages come from one dated snapshot of the archive, signature-checked by apt. Docker packages are pinned by version.
- `kernel/job.config` lists what jobs need on top of Firecracker's own guest config. The build fails if any line was not applied.
- `rootfs/` is copied into the image. `usr/lib/ci-runners/init` prepares the disks, `usr/lib/ci-runners/agent` implements the contract.
- `vm.py` starts the VMs for building and testing. It is not for production: it uses no jailer.
  `vm.py run --overlay image/rootfs` tries changed guest files without a rebuild.

With the name of the other architecture, that one is cross-built: the kernel with a cross compiler, the image through QEMU.
**A cross-built x86_64 image is untested.** One built on an x86 machine itself (2026.12.25.1) passed `image/test/run.sh` there. Build each image on a machine of its own kind, which is simpler and faster, as [docs/install.md](../docs/install.md) says, and run the test before relying on it.
Inputs are pinned, but two builds are not guaranteed to be identical byte for byte.

## Updating

Change `versions.env`, including `IMAGE_VERSION`, run `image/notices.py`, then build and test. The build stops if the notices are for other versions.
GitHub stops sending jobs to runners that are too old (63 days), but machines [replace the runner by themselves](../docs/runner-updates.md). Raise `RUNNER_VERSION` with each new image: it is what a new machine starts with.

**With or without GitHub's runner.** An image that you build for your own machine has the runner inside. So it also works with every released version of `homerun`, and setup downloads nothing more. A published one must not have it, because [a part of it is not open source](SOURCES.md#githubs-runner): `--without-runner` leaves it out, and puts its version, size and checksum into `manifest.json`. Machines then [get it from GitHub](../docs/runner-updates.md#the-first-runner). `image/test/run.sh` tests both kinds. It makes a disk of the runner as machines do, and runs its jobs with that if the image has none.

## Publishing

**Images can be published for `x86_64` and `arm64`.** Which ones are is in `release/index.json`; machines of another kind build their own. After building and testing, `mise exec -- release/publish.sh --image arm64,x86_64` shows what a release would hold, and `--publish` uploads it. Machines take it once the owner has [signed](../docs/signing.md) the changed `release/index.json` and it is on the default branch. [docs/updates.md](../docs/updates.md) explains the rest.

- The published image is the **homerun job image**. Its name has neither Ubuntu's nor Docker's in it, and every release says that it is built from Ubuntu packages and is not made or endorsed by Canonical or Docker.
- Raise `IMAGE_VERSION` for every release: a published version never changes.
- Build it with `--without-runner`. `release/publish.sh` refuses one with GitHub's runner in it.
- Do not publish an image that has not passed `image/test/run.sh` on a machine of its own kind. No script can check that for an image from another machine.
- **Publish both kinds together.** A list has one version of the image. If it had one kind less than before, new machines of that kind would have to build theirs, and nobody would notice. So `publish.sh` refuses that, unless you add `--only`, for example for an urgent fix while the other machine is away. Machines of the other kind then keep the image they have.

**Licences.** Handing the image to anyone else is distribution, and much of it is GPL software. So each release has the complete source of those parts beside the image, and `release/publish.sh` refuses an image if a source or a notice is missing. [SOURCES.md](SOURCES.md) says what is in there.

### Checklist for a new image

There is no schedule: publish one when there is a reason, such as a hole in a tool that jobs use.

1. Raise the versions in `versions.env`: `IMAGE_VERSION`, and `UBUNTU_SNAPSHOT` for newer packages. `QEMU_VERSION` and `TINI_VERSION` must be in that snapshot.
2. Run `mise exec -- python3 -I image/notices.py`. If it stops, a part has no known licence: look for it, and do not guess.
3. Look through the difference in `THIRD-PARTY.txt` and `go-sources.txt`. Is there a licence of a new kind? Then find out what it asks for.
4. Update the versions in [SOURCES.md](SOURCES.md). Run `go test ./release`, and merge all of it.
5. On a machine of each kind, on that commit: `image/build.sh --without-runner && image/test/run.sh`. Wait for `THE IMAGE PASSED`. Then [bring both to one computer](#an-image-for-both-kinds-of-machines).
6. Run `python3 -I image/sources.py collect x86_64 && python3 -I image/sources.py collect arm64`. It downloads about 1.3 GB the first time, which both share, and each ends with `the sources are complete`. Each archive takes as much disk again. If a package is `not in Ubuntu's archive at the moments`, it says what to add.
7. Go on with [Make a release](../docs/signing.md#make-a-release), from step 2.
8. On a machine of each kind without an image, run `homerun setup`. You see `downloaded and checked`, and then that GitHub's runner is here and starts in a VM.

### An image for both kinds of machines

An image can be built for the other kind, but its VMs start only on a machine of its own kind, so it can be tested only there. The computer that publishes, the *builder*, is an Intel or AMD machine here, and the other one a Raspberry Pi.

1. **On the Raspberry Pi**, in the folder you cloned. Up to an hour, and 7 GB of free disk:

   ```sh
   git switch main && git pull --ff-only && git log -1 --format=%H && image/build.sh --without-runner arm64 && image/test/run.sh
   ```

   You see a commit first, and `THE IMAGE PASSED` at the very end.

2. **On the builder**, on the same commit, build its own image in the same way:

   ```sh
   git switch main && git pull --ff-only && git log -1 --format=%H && image/build.sh --without-runner x86_64 && image/test/run.sh
   ```

3. **On the builder**, get the folder from the Raspberry Pi, over SSH. Put its user and name in place of `USER@PI`:

   ```sh
   out=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}/out && rm -rf "$out/arm64" && scp -r USER@PI:.cache/homerun-build/out/arm64 "$out/"
   ```

   Without SSH, copy that folder with a USB stick: it has about 500 MB.

4. **On the builder**, `python3 -I image/sources.py collect arm64`. It also finds a file that was damaged on the way, and an image that was built from another commit's files.

The Raspberry Pi needs no GitHub sign-in for this, and never your signing folder. Whoever controls it decides what is in the ARM image: see [what signing does not protect from](../docs/signing.md#what-this-does-not-protect-from).
