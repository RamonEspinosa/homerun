# Licences and sources of the VM image

For the homerun job image 2026.12.26.1. It is built from Ubuntu packages and from others, and is not made or endorsed by Canonical or Docker. The versions are those of [versions.env](versions.env); a test compares the two. The exact version of every package is in `packages-ARCH.txt`, beside the image.

**This page is not legal advice, and nobody with that training has read it.** It says what is known; [what is open](#open) is at the end.

## Where the source is

**Each release of the image has the complete source of its GPL and LGPL parts**, as `sources-x86_64.tar.01` and so on: one archive, cut into pieces that GitHub takes. To unpack it, download all pieces into one folder:

```sh
cat sources-x86_64.tar.* | tar -x
```

`image/sources.py` collects it, and `release/publish.sh` publishes no image if anything of it is missing or not the right version.

| Part | Licence | In the archive | Where it came from |
|---|---|---|---|
| Linux 6.18.71 (`vmlinux`) | GPL-2.0, with the kernel's note on system calls | `kernel/`, with its configuration. No patches. How it is built: `build/builder/kernel.sh` with `build/kernel/job.config` | https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.18.71.tar.xz, SHA-256 `d11c81147c62c5e79497a5b21c53e157cc76ffca768b677f52d8433664896536` |
| Ubuntu packages | Many: `/usr/share/doc/PACKAGE/copyright` in the image says which, and `/usr/share/common-licenses` has the texts | `ubuntu/`, the source package of each one, with Ubuntu's patches | Ubuntu's archive as it was at one moment: https://snapshot.ubuntu.com/ubuntu/20261223T000000Z/ |
| QEMU 10.2.1+ds-1ubuntu3.4 (`/opt/qemu`) | GPL-2.0 as a whole | `ubuntu/qemu_...`, and the packages compiled into it: GLib (LGPL-2.1 or later), glibc (LGPL-2.1 or later), GCC's library, Sysprof's and zlib | The same. The package is `qemu-user`, of which the image has two programs |
| tini 0.19.0-6 (`docker-init`) | MIT; it contains glibc (LGPL-2.1 or later) | `ubuntu/tini_...` and `ubuntu/glibc_...` | The same, package `tini-static` |
| Parts of Docker's programs, `gh` and `yq` | MPL-2.0, for a few also another one | `go/`, listed in [go-sources.txt](go-sources.txt) | https://proxy.golang.org |
| The scripts that build the image | Apache-2.0 | `build/` | `image/` in this repo |

**What is compiled into Ubuntu's programs** is in the archive in exactly that version, also if the image itself has a newer one, where Ubuntu notes it (`Built-Using`, `Static-Built-Using`). For QEMU and tini it must be noted, or no image is published. Some packages have no such note, for example `rust-coreutils`. For those, the archive has their own source package only. The build writes that into `sources.txt`. What was replaced in Ubuntu's archive before that moment comes from the earlier ones that `versions.env` names. All of it is checked against Ubuntu's signature when it is collected.

**What the check before publishing does not stop.** `collect` keeps the checksums of Ubuntu's signed lists in `sources.sha256`, beside the archive, and `check` compares the two. That finds a file that is missing, damaged or changed. It does not find a change by somebody who also edits `sources.sha256`, or the scripts: whoever controls the computer that builds decides what is published, as with [the image itself](../docs/signing.md#what-this-does-not-protect-from).

**Why Ubuntu's QEMU and tini.** Up to image 2026.12.25.1, both came from Docker. Nothing says which versions of Alpine's packages went into that QEMU, nor which glibc into Docker's `docker-init`, so their complete source could not be collected.

## Other parts

Their licences ask for the licence text and notices, not for source. The texts are in the image, in `/usr/share/doc`; the build stops without them.

| Part | Licence | Source |
|---|---|---|
| Docker 29.10.2, containerd 2.4.3, Buildx 0.39.1, Compose 5.8.1 | Apache-2.0 | https://github.com/moby/moby, https://github.com/docker/cli, https://github.com/containerd/containerd, https://github.com/docker/buildx, https://github.com/docker/compose |
| `/usr/lib/ci-runners` and the other files of `image/rootfs`, except `usr/share/doc` | Apache-2.0 | This repo |
| GitHub's runner 2.339.1 | MIT, but see [Open](#open); it brings Node and .NET along | https://github.com/actions/runner |
| Node 24.24.0 | MIT, and others in its `LICENSE` | https://github.com/nodejs/node |
| `gh` 2.108.0 | MIT | https://github.com/cli/cli |
| `yq` 4.55.1 | MIT | https://github.com/mikefarah/yq |

**What is compiled into these programs** has licences of its own. They are in `/usr/share/doc/ci-runners/THIRD-PARTY.txt` in the image, and as `THIRD-PARTY.txt` beside it. `image/notices.py` makes that list from the programs themselves:

- Go programs name the modules they were made of. Go gets those and checks them against its public list of checksums. Docker's command line names none, so for that one it is everything that its source asks for.
- GitHub's runner names its NuGet packages. The script compares their files with the libraries in its folder `bin`, and stops if a library belongs to no package. The Node that the runner brings has its `LICENSE` beside it, in `/opt/actions-runner/externals`.

Firecracker and slirp4netns run on the machine and are not in the image. `homerun` downloads them from their own projects. The kernel's configuration is based on one of Firecracker's. Whether a list of settings needs a notice, we do not know, so Firecracker's licence (Apache-2.0) and notice are beside it in the archive.

## Open

For the owner's decision, or a lawyer:

- **One library in GitHub's runner is not open source as packaged:** `System.Net.Http.Formatting.dll`, from Microsoft's NuGet package `Microsoft.AspNet.WebApi.Client` 6.0.0. That package comes with the "Microsoft .NET Library" terms. They let you pass it on as a part of your own programs, not alone, and only if those who get it agree to terms that protect it as much. GitHub publishes it inside its runner, whose own licence is MIT. The text is in `THIRD-PARTY.txt`. Whether that is enough for an image that contains the unchanged runner is not decided.

Known, and left as it is:

- `/etc/os-release` in the image names Ubuntu, because the tools of many jobs read it to choose their downloads. Canonical has [rules](https://ubuntu.com/legal/intellectual-property-policy) for its name. The image's own name does not use it.
- The licences and sources are collected for x86_64. No image for ARM is published.
