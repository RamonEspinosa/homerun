# Where the source of the VM image is

For image 2026.12.25.1. The versions are those of [versions.env](versions.env); a test compares the two. The exact version of every Ubuntu and Docker package is in `packages-ARCH.txt`, beside the image.

**This page is not legal advice, and nobody with that training has read it.** It says what is known; [what is open](#open) is at the end.

## Parts under the GPL or LGPL

| Part | Licence | Source |
|---|---|---|
| Linux 6.18.71 (`vmlinux`) | GPL-2.0, with the kernel's note on system calls | https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.18.71.tar.xz, SHA-256 `d11c81147c62c5e79497a5b21c53e157cc76ffca768b677f52d8433664896536`. No patches. Its configuration is `kernel-ARCH.config`, beside the image. The build is `image/builder/kernel.sh` with `image/kernel/job.config` |
| Ubuntu packages | Many: `/usr/share/doc/PACKAGE/copyright` in the image says which, and `/usr/share/common-licenses` has the texts | Ubuntu's archive as it was at one moment: https://snapshot.ubuntu.com/ubuntu/20261223T000000Z/, suites `resolute`, `resolute-updates` and `resolute-security`, components `main` and `universe`. [Below](#one-ubuntu-package) is how to get one |
| QEMU v10.2.3 (`/opt/qemu`) | GPL-2.0 as a whole | https://download.qemu.org/qemu-10.2.3.tar.xz, or the tag `v10.2.3` of https://github.com/qemu/qemu, **and the patches** below |

**QEMU's patches.** The programs come from https://github.com/tonistiigi/binfmt, release `deploy/v10.2.3-68`. That tag is commit `e29e7d72c9672c8c8bf846655ab149b50e1a62bd` and has the build script (`Dockerfile`, `scripts/`) and the patches. How the two archives were built is in `qemu_v10.2.3_linux-amd64.provenance.json` and `..-arm64.provenance.json` of the same release, which name our checksums: that commit, with `QEMU_VERSION=v10.2.3`, `QEMU_PATCHES=cpu-max-arm` and `QEMU_PRESERVE_ARGV0=1`. With these, the `Dockerfile` applies:

- `patches/cpu-max-arm`, `patches/meson` and `patches/preserve-argv0` of that tag;
- the patches in `community/qemu` of https://github.com/alpinelinux/aports at commit `2927f3c84521dc2f498fea088e005af345316bd2`, without the one named `linux-user-fix-name_to_handle_at-when-AT_HANDLE_MNT_`.

The programs are linked statically, so they also contain parts of Alpine Linux 3.23: GLib (LGPL-2.1 or later), PCRE2 (BSD), zlib and musl (MIT). Their source is in the packages of that Alpine version.

**Checked** on 2026-12-25 for the x86_64 image: of its 291 packages, 274 have a source package that lists them with the same version in that snapshot. 12 more have one that counts its versions in another way, such as `gcc` and `coreutils`. The other 5 are Docker's.

## One Ubuntu package

On any Ubuntu, here for `bash`. The version is in `packages-ARCH.txt`.

```sh
sudo tee /etc/apt/sources.list.d/image-sources.sources <<'S'
Types: deb-src
URIs: https://snapshot.ubuntu.com/ubuntu/20261223T000000Z/
Suites: resolute resolute-updates resolute-security
Components: main universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
S
sudo apt update && apt source bash
```

## Other parts

Their licences ask for the licence text and notices, not for source. The texts are in the image, in `/usr/share/doc`; the build stops without them. (Image 2026.12.24.1 lacked those of QEMU, `yq`, GitHub's runner and this project's own files.)

| Part | Licence | Source |
|---|---|---|
| Docker 29.10.2, containerd 2.4.3, Buildx 0.39.1, Compose 5.8.1 | Apache-2.0 | https://github.com/moby/moby, https://github.com/docker/cli, https://github.com/containerd/containerd, https://github.com/docker/buildx, https://github.com/docker/compose |
| `/usr/lib/ci-runners` and the other files of `image/rootfs`, except `usr/share/doc` | Apache-2.0 | This repo |
| GitHub's runner 2.339.1 | MIT; it brings Node and .NET along | https://github.com/actions/runner |
| Node 24.24.0 | MIT, and others in its `LICENSE` | https://github.com/nodejs/node |
| `gh` 2.108.0 | MIT | https://github.com/cli/cli |
| `yq` 4.55.1 | MIT | https://github.com/mikefarah/yq |

Firecracker and slirp4netns run on the machine and are not in the image. `homerun` downloads them from their own projects.

## Open

What the texts say, as far as we can read them:

- GPL-2.0, section 3, asks for one of these: the complete source together with the program, a written offer valid for three years, or, if the program is offered for download from a place, the source from the same place. **Links to somebody else's servers are none of these to the letter.** Today this page is only links.
- GPL-3.0, section 6d, also takes another server, with clear directions beside the program, as long as the source stays there.

**The safest way:** put the source itself beside the image in the same release: the kernel, QEMU with its patches, and Ubuntu's source packages for `packages-ARCH.txt`. That is not built yet, and large.

For a lawyer, or the owner's own decision:

- Whether links are enough for the parts under GPL-2.0.
- Ubuntu's name and trademarks: Canonical has [rules](https://ubuntu.com/legal/intellectual-property-policy) for passing on a changed Ubuntu. Docker has rules for its name, too.
- The LGPL parts inside QEMU's static programs.

Not checked:

- The signature on QEMU's provenance (`.provenance.sigstore.json`), and which versions of Alpine's packages went in: the provenance names the Alpine image, not the packages.
- Firecracker's guest kernel config is the base of `kernel-ARCH.config`. It is downloaded for the build and not in this repo. Firecracker is under Apache-2.0; whether a list of settings needs its notice, we do not know, so this names it.
- Notices of what is compiled into `yq`, and of .NET and other libraries in GitHub's runner. Their archives do not contain any.
- Licence texts of the Docker packages: they should be in `/usr/share/doc`, as for every package.
