#!/usr/bin/env python3
"""Collect the source that must be published with an image, and check it.

    python3 -I image/sources.py collect [arm64|x86_64]    download it, after image/build.sh
    python3 -I image/sources.py check [arm64|x86_64]      say whether all of it is there; no internet

Without a name, it is for the image of this machine's kind. One that was built on
another machine can be collected here, too: its folder belongs into out/, and this
source must be the one that it was built from.

It ends up in sources/ beside the built image, as one tar in pieces that a GitHub
release takes. In it are the kernel with its configuration, the source packages of
all Ubuntu packages and of what is compiled into them, the parts of other programs
whose licence asks for it (go-sources.txt), and the scripts that build the image.

Ubuntu's come from its archive as it was at one moment, and are checked against its
signed lists. `collect` writes the checksums from there into sources.sha256, outside of
the archive, and `check` compares with them. So it finds an archive that was damaged,
cut or changed, but not one whose sources.sha256 was changed to fit: nobody signs that
file. It guards against mistakes, not against whoever controls the computer that builds.
release/publish.sh runs `check` and publishes nothing if it fails.
"""
import argparse
import fcntl
import hashlib
import io
import json
import lzma
import os
import platform
import re
import shutil
import subprocess
import sys
import tarfile
from concurrent.futures import ThreadPoolExecutor

sys.dont_write_bytecode = True  # nothing may appear in the source folder
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from archive import HERE, Suite, die, fetch, need, stanzas, sums, versions

# The kinds of machines that an image is published for, and their names at Linux and at Ubuntu.
ARCHES = {"arm64": ("aarch64", "arm64"), "x86_64": ("x86_64", "amd64")}
PIECE = 1900 << 20  # a file of a GitHub release must be smaller than 2 GiB
# These come from Docker, under the Apache licence. What is in them is in THIRD-PARTY.txt.
NOT_UBUNTU = {"docker-ce": "DOCKER_CE_VERSION", "docker-ce-cli": "DOCKER_CE_VERSION", "containerd.io": "CONTAINERD_VERSION",
              "docker-buildx-plugin": "BUILDX_VERSION", "docker-compose-plugin": "COMPOSE_VERSION"}
# Static programs that the image takes from Ubuntu: their source package, and what Ubuntu
# must say is compiled into them, because its licence asks for the source.
STATIC = {"qemu-user": ("qemu", {"glibc", "glib2.0"}), "tini-static": ("tini", {"glibc"})}
# Folders of /usr/share/doc whose texts no package brings: the files that must be there.
NOTICES = ("ci-runners/copyright", "ci-runners/THIRD-PARTY.txt", "yq/copyright", "gh/copyright", "node/copyright",
           "qemu/copyright", "qemu/COPYING", "qemu/COPYING.LIB", "qemu/copyright.libglib2.0-0t64", "qemu/copyright.libsysprof-capture-4-dev",
           "docker-init/copyright")
# GitHub's runner, and the library in it that is not open source. Machines get it from
# GitHub: a published image must not pass it on.
RUNNER = re.compile(r"(opt/actions-runner|usr/share/doc/actions-runner)/|(.*/)?(Runner\.[A-Z]\w+(\.dll)?|System\.Net\.Http\.Formatting\.dll)$")
README = """The source of the homerun job image {version} for {arch}, in the same release.

kernel/   Linux as published, the configuration that the image's kernel was built with,
          and the one from Firecracker that it is based on, with Firecracker's licence.
          build/builder/kernel.sh is how it was built. There are no patches.
ubuntu/   One folder for each source package, as in Ubuntu's archive. `dpkg-source -x
          NAME.dsc` unpacks one with its patches, and `dpkg-buildpackage` builds it.
go/       Parts of Docker's programs, `gh` and `yq` under the Mozilla Public License.
build/    The scripts that build the image from all of it: homerun's folder image/.

SOURCES.md, beside this archive in the release, says which part has which licence.
"""


def sha(path):
    with open(path, "rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def text(*path):
    with open(os.path.join(*path), encoding="utf-8") as f:
        return f.read()


def packages(listing, v):
    """The source packages, as (name, version), of a sources.txt."""
    found, static = set(), {}
    for line in listing.splitlines():
        f = line.split("\t")
        if len(f) != 6 or not all(f[:4]):
            die("sources.txt has a damaged line: " + line)
        if f[0] in NOT_UBUNTU:
            if f[1] != v[NOT_UBUNTU[f[0]]]:
                die(f"{f[0]} in the image is {f[1]}, not {v[NOT_UBUNTU[f[0]]]}")
            continue
        found.add((f[2], f[3]))
        contains = set()
        for part in filter(None, (p.strip() for p in (f[4] + "," + f[5]).split(","))):
            m = re.fullmatch(r"(\S+) \(= (\S+)\)", part)
            if not m:
                die(f"{f[0]} says that it contains {part!r}, which names no version")
            found.add(m.groups())
            contains.add(m[1])
        static[f[0]] = f[2], contains
    for name, (source, parts) in STATIC.items():
        if name not in static or static[name][0] != source:
            die(f"sources.txt does not name {name}, made from {source}; build the image again")
        if parts - static[name][1]:
            die(f"sources.txt does not say which {' and '.join(sorted(parts - static[name][1]))} is compiled into {name}")
    return found


def folder(name, version):
    return f"ubuntu/{name}_{version.split(':', 1)[-1]}/"


def own_files():
    """The files that build the image, by their place in the archive. Without this folder's
    pages, and only what git tracks: the archive is public, and other files are not."""
    env = {k: x for k, x in os.environ.items() if not k.startswith("GIT_")}  # which could name another repo
    try:
        r = subprocess.run(["git", "-C", HERE, "ls-files", "-z"], capture_output=True, text=True, env=env)
    except OSError as e:
        die(f"git does not run, so it is not known which files belong to the source: {e}")
    names = [n for n in r.stdout.split("\0") if n]
    if r.returncode or "sources.py" not in names:
        die(f"git does not say which files belong to the source: {r.stderr.strip() or 'this folder is not in a clone'}")
    out = {"build/" + n: os.path.join(HERE, n) for n in names if "/" in n or not n.endswith(".md")}
    for path in out.values():
        if not os.path.isfile(path):
            die(f"{path} is missing, but git tracks it")
    return out


def go_sources():
    return [line.split() for line in text(HERE, "go-sources.txt").splitlines() if line and line[0] != "#"]


def kernel_files(v, arch):
    """{place in the archive: (address, SHA-256)}"""
    line, linux = v["KERNEL_VERSION"].rpartition(".")[0], ARCHES[arch][0]
    raw = f"https://raw.githubusercontent.com/firecracker-microvm/firecracker/{v['KERNEL_CONFIG_TAG']}/"
    return {
        f"kernel/linux-{v['KERNEL_VERSION']}.tar.xz":
            (f"https://cdn.kernel.org/pub/linux/kernel/v{line.split('.')[0]}.x/linux-{v['KERNEL_VERSION']}.tar.xz", v["KERNEL_SHA256"]),
        "kernel/base.config":
            (f"{raw}resources/guest_configs/microvm-kernel-ci-{linux}-{line}.config", v["KERNEL_CONFIG_SHA256_" + linux]),
        "kernel/firecracker-LICENSE": (raw + "LICENSE", v["KERNEL_CONFIG_LICENSE_SHA256"]),
        "kernel/firecracker-NOTICE": (raw + "NOTICE", v["KERNEL_CONFIG_NOTICE_SHA256"]),
    }


def inputs():
    """What image/build.sh notes beside each part: the files that it was made from."""
    listed = ["build.sh", "vm.py"]
    for top in ("builder", "kernel", "rootfs"):
        for root, _, files in os.walk(os.path.join(HERE, top)):
            listed += [os.path.relpath(os.path.join(root, f), HERE) for f in files]
    kept = [line for line in text(HERE, "versions.env").splitlines(True) if line.strip() and not line.startswith(("#", "UBUNTU_SOURCE_SNAPSHOTS="))]
    return {f: sha(os.path.join(HERE, f)) for f in listed} | {"versions.env": hashlib.sha256("".join(kept).encode()).hexdigest()}


# --- Collect ----------------------------------------------------------------------

def find(wanted, v, keyring):
    """Looks the packages up in the signed lists: {(name, version): (folder, {file: SHA-256})}"""
    found = {}
    for moment in [v["UBUNTU_SNAPSHOT"], *v["UBUNTU_SOURCE_SNAPSHOTS"].split(",")]:
        base = "https://snapshot.ubuntu.com/ubuntu/" + moment
        for suite in ("", "-updates", "-security"):
            if not wanted - found.keys():
                return found
            s = Suite(base, v["UBUNTU_SUITE"] + suite, keyring)
            for component in ("main", "universe"):
                for p in stanzas(lzma.decompress(s.read(component + "/source/Sources.xz")).decode()):
                    key = p.get("Package"), p.get("Version")
                    if key in wanted and key not in found:
                        found[key] = f"{base}/{p['Directory']}", sums(p["Checksums-Sha256"])
    missing = wanted - found.keys()
    if missing:
        die("not in Ubuntu's archive at the moments that versions.env names: " + ", ".join(f"{n} {x}" for n, x in sorted(missing)) +
            ".\nhttps://launchpad.net/ubuntu/+source/NAME/+publishinghistory says when it was; add such a moment to UBUNTU_SOURCE_SNAPSHOTS")
    return found


class Pieces(io.RawIOBase):
    """A file that goes on in another one when a piece is full."""

    def __init__(self, path, size):
        self.path, self.size, self.names, self.file, self.left = path, size, [], None, 0

    def writable(self):
        return True

    def write(self, data):
        data = memoryview(data)
        n = len(data)
        while data:
            if not self.left:
                if self.file:
                    self.file.close()
                if len(self.names) == 99:
                    die("this would be more than 99 pieces, which no longer sort by name")
                self.names.append(f"{self.path}.{len(self.names) + 1:02d}")
                self.file, self.left = open(self.names[-1], "wb"), self.size
            part = data[:self.left]
            self.file.write(part)
            self.left -= len(part)
            data = data[len(part):]
        return n

    def close(self):
        if self.file:
            self.file.close()
        super().close()


def collect(work, arch, size):
    need("gpgv")
    v, out = versions(), os.path.join(work, "out", arch)
    for name in ("sources.txt", "kernel.config", "rootfs.img"):
        if not os.path.exists(os.path.join(out, name)):
            die(f"{name} is missing; run image/build.sh {arch}")
    wanted = packages(text(out, "sources.txt"), v)
    store = os.path.join(work, "downloads", "sources")
    os.makedirs(store, exist_ok=True)

    def get(url, want):
        path = os.path.join(store, want)
        if not os.path.exists(path) or sha(path) != want:
            with open(path + ".part", "wb") as f:
                f.write(fetch(url, want))
            os.replace(path + ".part", path)
        return path

    print(f"looking up {len(wanted)} source packages")
    base = f"ubuntu-base-{v['UBUNTU_VERSION']}-base-amd64.tar.gz"
    with tarfile.open(get(f"https://cdimage.ubuntu.com/ubuntu-base/releases/{v['UBUNTU_VERSION']}/release/{base}", v["UBUNTU_SHA256_amd64"])) as t:
        keyring = next(t.extractfile(m).read() for m in t if m.name.endswith("usr/share/keyrings/ubuntu-archive-keyring.gpg"))
    ubuntu = {}
    for (name, version), (at, files) in find(wanted, v, keyring).items():
        ubuntu |= {folder(name, version) + f: (f"{at}/{f}", s) for f, s in files.items()}
    jobs = kernel_files(v, arch) | ubuntu
    for module, version, s in go_sources():
        escaped = re.sub("[A-Z]", lambda m: "!" + m[0].lower(), module)
        jobs[f"go/{module.replace('/', '_')}@{version}.zip"] = f"https://proxy.golang.org/{escaped}/@v/{version}.zip", s
    print(f"downloading {len(jobs)} files, unless they are there")
    with ThreadPoolExecutor(6) as pool:
        # Two versions of a package can share a file.
        addresses = {s: url for url, s in jobs.values()}
        stored = dict(zip(addresses, pool.map(lambda s: get(addresses[s], s), addresses)))
        files = {name: stored[s] for name, (_, s) in jobs.items()}
    files |= own_files() | {"kernel/kernel.config": os.path.join(out, "kernel.config")}

    room, bytes_needed = shutil.disk_usage(out).free, sum(map(os.path.getsize, files.values()))
    if room < bytes_needed + (3 << 30):
        die(f"the archive needs {bytes_needed >> 20} MB, and 3 GB must stay free")
    end = os.path.join(out, "sources")
    shutil.rmtree(end + ".new", ignore_errors=True)
    os.mkdir(end + ".new")
    print("writing the archive")

    def plain(m):
        m.uid = m.gid = m.mtime = 0
        m.uname = m.gname = ""
        return m

    with Pieces(os.path.join(end + ".new", f"sources-{arch}.tar"), size) as pieces:
        with tarfile.open(fileobj=pieces, mode="w|", format=tarfile.PAX_FORMAT) as t:
            readme = README.format(version=v["IMAGE_VERSION"], arch=arch).encode()
            m = tarfile.TarInfo("README")
            m.size = len(readme)
            t.addfile(m, io.BytesIO(readme))
            for name in sorted(files):
                t.add(files[name], name, filter=plain)
    shutil.rmtree(end, ignore_errors=True)
    os.rename(end + ".new", end)
    # From the signed lists, not from the files. Until it is there, `check` fails.
    with open(end + ".sha256", "w") as f:
        f.writelines(f"{s}  {name}\n" for name, (_, s) in sorted(ubuntu.items()))


# --- Check ------------------------------------------------------------------------

class Joined(io.RawIOBase):
    """The pieces of a file, read as one."""

    def __init__(self, paths):
        self.paths, self.file = list(paths), None

    def readable(self):
        return True

    def readinto(self, b):
        while True:
            if not self.file:
                if not self.paths:
                    return 0
                self.file = open(self.paths.pop(0), "rb")
            n = self.file.readinto(b)
            if n:
                return n
            self.close_piece()

    def close_piece(self):
        if self.file:
            self.file.close()
            self.file = None

    def close(self):
        self.close_piece()
        super().close()


def pieces_of(end, arch):
    names = sorted(os.listdir(end)) if os.path.isdir(end) else []
    if not names:
        die(f"the sources are missing; run image/sources.py collect {arch}")
    if names != [f"sources-{arch}.tar.{i + 1:02d}" for i in range(len(names))]:
        die("the pieces of the sources are not complete: " + ", ".join(names))
    return [os.path.join(end, n) for n in names]


def check(work, arch):
    v, out = versions(), os.path.join(work, "out", arch)
    bad = []
    # The image and its lists come from one build, and its notices are the ones here.
    try:
        listed = dict(reversed(line.split()) for line in text(out, "build.sha256").splitlines())
    except (OSError, ValueError):
        die(f"build.sha256 is missing or damaged; run image/build.sh {arch}")
    for name in ("vmlinux", "rootfs.img", "kernel.config", "packages.txt", "sources.txt", "licences.txt", "files.txt", "kernel.inputs", "rootfs.inputs", "manifest.json"):
        path = os.path.join(out, name)
        if not os.path.exists(path) or sha(path) != listed.get(name):
            bad.append(f"{name} is missing or from another build")
    if bad:
        die("; ".join(bad))
    manifest = json.loads(text(out, "manifest.json"))
    if manifest.get("arch") != arch:
        die(f"{out} has an image for {manifest.get('arch')}, not {arch}")
    now = inputs()
    for part in ("kernel", "rootfs"):
        made_from = dict(reversed(line.split()) for line in text(out, part + ".inputs").splitlines())
        for name in sorted(now.keys() | made_from.keys()):
            if now.get(name) != made_from.get(name):
                bad.append(f"the {part} was built with another {name}; build all of it again")
    own = own_files()
    bad += [f"{name} is part of the build, but git does not track it" for name in sorted(now) if "build/" + name not in own]
    if f"image {v['IMAGE_VERSION']}." not in text(HERE, "SOURCES.md"):
        bad.append(f"SOURCES.md is not for image {v['IMAGE_VERSION']}")
    files = text(out, "files.txt").splitlines()
    if "usr/lib/ci-runners/agent" not in files:
        bad.append("files.txt does not say what is in the image")
    if any(map(RUNNER.match, files)):
        bad.append("the image contains GitHub's runner, which must not be passed on; build it with image/build.sh --without-runner")
    first = manifest.get("runner") or {}
    if manifest.get("contract") != 2 or "runner_version" in manifest or type(first.get("size")) is not int or \
            (first.get("version"), first.get("sha256")) != (v["RUNNER_VERSION"], v["RUNNER_SHA256_" + ARCHES[arch][1]]):
        bad.append(f"manifest.json does not name GitHub's runner {v['RUNNER_VERSION']} with its checksum, for machines to get; "
                   "build the image with image/build.sh --without-runner")
    notices = dict(reversed(line.split()) for line in text(out, "licences.txt").splitlines())
    empty = hashlib.sha256(b"").hexdigest()
    bad += [f"the image lacks the notice {n}" for n in NOTICES if notices.get(n, empty) == empty]
    doc = os.path.join(HERE, "rootfs/usr/share/doc")
    for n in NOTICES:
        here = os.path.join(doc, n)
        if os.path.exists(here) and n in notices and sha(here) != notices[n]:
            bad.append(f"the notice {n} in the image is another one than in this source")
    third = text(doc, "ci-runners/THIRD-PARTY.txt")
    for name in ("GH_VERSION", "YQ_VERSION", *sorted(set(NOT_UBUNTU.values()))):
        if f"\n{name}={v[name]}\n" not in third:
            bad.append(f"THIRD-PARTY.txt is not for {name}={v[name]}; run image/notices.py")

    # Everything that has to be in the archive, with its checksum if that is known here.
    want = {name: s for name, (_, s) in kernel_files(v, arch).items()}
    want |= {name: sha(path) for name, path in own.items()}
    want |= {f"go/{m.replace('/', '_')}@{version}.zip": s for m, version, s in go_sources()}
    want |= {"README": None, "kernel/kernel.config": listed["kernel.config"]}
    wanted = packages(text(out, "sources.txt"), v)
    pieces = pieces_of(os.path.join(out, "sources"), arch)
    try:
        signed = dict(reversed(line.split()) for line in text(out, "sources.sha256").splitlines())
    except (OSError, ValueError):
        die(f"sources.sha256 is missing or damaged; run image/sources.py collect {arch}")
    have, described = {}, {}
    with io.BufferedReader(Joined(pieces), 1 << 20) as whole:
        try:
            t = tarfile.open(fileobj=whole, mode="r|")
            for m in t:
                h, f, dsc = hashlib.sha256(), t.extractfile(m), b""
                while f and (block := f.read(1 << 20)):
                    h.update(block)
                    if m.name.endswith(".dsc"):
                        dsc += block
                if m.name in have:
                    bad.append(f"{m.name} is there twice in the sources")
                have[m.name] = h.hexdigest()
                if dsc:
                    # It can be signed: the fields are in the middle.
                    p = next(s for s in stanzas(dsc.decode("utf-8", "replace")) if "Checksums-Sha256" in s)
                    described[p["Source"], p["Version"], os.path.dirname(m.name) + "/"] = sums(p["Checksums-Sha256"])
        except (tarfile.TarError, EOFError, StopIteration, KeyError) as e:
            die(f"the archive of the sources is damaged: {e}")
    for name, version in sorted(wanted):
        at = folder(name, version)
        listed_here = {f: s for f, s in signed.items() if f.startswith(at)}
        if not any(f.endswith(".dsc") for f in listed_here) or len(listed_here) < 2:
            bad.append(f"sources.sha256 does not list the source of {name} {version}; run image/sources.py collect {arch}")
        want |= listed_here
        files = described.get((name, version, at))
        if not files:
            bad.append(f"the source of {name} {version} is missing")
        elif files.items() - {(f.removeprefix(at), s) for f, s in listed_here.items()}:
            bad.append(f"the .dsc of {name} {version} names other files than Ubuntu's signed list")
    for name, s in want.items():
        if name not in have:
            bad.append(f"{name} is missing in the sources")
        elif s and have[name] != s:
            bad.append(f"{name} in the sources is not the right one")
    bad += [f"{name} does not belong in the sources" for name in sorted(have.keys() - want.keys())]
    if bad:
        die("\n  ".join(["this image must not be published:", *bad]))
    print(f"the sources are complete: {len(wanted)} source packages, the kernel and {len(go_sources())} other parts, for {arch}")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("what", choices=("collect", "check"))
    parser.add_argument("arch", nargs="?", default=platform.machine(), metavar="arm64|x86_64")
    parser.add_argument("--piece", type=int, default=PIECE, metavar="BYTES", help="size of a piece, at most %(default)s")
    args = parser.parse_args()
    arch = {"aarch64": "arm64", "amd64": "x86_64"}.get(args.arch, args.arch)
    if arch not in ARCHES:
        parser.error(f"an image is published for {' and '.join(ARCHES)}, not for {arch}")
    if not 0 < args.piece <= PIECE:
        parser.error("a GitHub release does not take such pieces")
    work = os.environ.get("HOMERUN_BUILD_DIR") or os.path.expanduser("~/.cache/homerun-build")
    if args.what == "collect":
        os.makedirs(work, exist_ok=True)
        with open(os.path.join(work, "lock"), "w") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError:
                die("a build is running")
            collect(work, arch, args.piece)
    check(work, arch)


if __name__ == "__main__":
    main()
