#!/usr/bin/env python3
"""Collect the licences of what is compiled into the programs of the image.

    mise exec -- python3 -I image/notices.py

Ubuntu's packages bring theirs along. These do not, or not all: Docker's packages,
`gh` and `yq`. The programs themselves say what is in them, so this downloads the ones
that versions.env pins, asks them, and gets each part's licence from the part itself.
GitHub's runner is not in the image that is published, so it is not in the list. It needs the internet, Go and dpkg-deb, and writes

    image/rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt   for the image
    image/go-sources.txt    parts whose licence asks for the source, with checksums

Run it after a change of versions.env. A test and the build compare the versions.
"""
import glob
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import zipfile

sys.dont_write_bytecode = True  # nothing may appear in the source folder
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from archive import HERE, Suite, dearmor, die, fetch, fetch_any, need, stanzas, versions

OUT = os.path.join(HERE, "rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt")
GO_SOURCES = os.path.join(HERE, "go-sources.txt")
# The kinds of machines that an image is published for. The programs for them can have
# different parts, so the lists are for all of them together.
ARCHES = ("amd64", "arm64")
# What the list depends on. The build of the image compares these, too.
VERSIONS = ("DOCKER_CE_VERSION", "CONTAINERD_VERSION", "BUILDX_VERSION", "COMPOSE_VERSION", "GH_VERSION", "YQ_VERSION")
LICENCE = re.compile(r"(^|[-_.])(licen[cs]es?|copying|copyright|notices?|patents)([-_.]|$)|^thirdpartynotices", re.I)
CODE = re.compile(r"\.(go|js|ts|py|json|ya?ml|sh|html|proto|tmpl|gotmpl|s|c|h)$", re.I)
# These ask whoever passes on the program to offer the source, too.
ASKS_FOR_SOURCE = re.compile(r"mozilla public licen[cs]e|gnu (lesser |library |affero )?general public|eclipse public licen[cs]e|"
                             r"common development and distribution", re.I)


class Notices:
    """Texts by content, so that one which many parts share is there once."""

    def __init__(self):
        self.texts = {}

    def add(self, part, raw):
        text = raw.decode("utf-8-sig", "replace").replace("\r\n", "\n").replace("\f", "\n").strip("\n") + "\n"
        text = "\n".join(line.rstrip() for line in text.split("\n"))
        if len(text) > 20:
            self.texts.setdefault(text, []).append(part)
        return text


def wanted(path):
    """A file that has a licence or a notice in it, and is no test or program."""
    folders, name = os.path.split(path)
    return bool(LICENCE.search(name)) and not CODE.search(name) and not re.search(r"(^|/)(testdata|vendor|node_modules|_?examples?)(/|$)", folders)


# --- Go --------------------------------------------------------------------------

def go(*args, **more):
    return subprocess.run(["go", *args], check=True, stdout=subprocess.PIPE, text=True, **more).stdout


def modules_of(program):
    """The modules a program says it was made of, as (path, version, checksum)."""
    found, last = [], None
    for line in go("version", "-m", program).split("\n"):
        f = line.split("\t")
        if len(f) > 3 and f[1] == "dep":
            found.append(tuple((f[2:] + [""])[:3]))
        elif len(f) > 3 and f[1] == "=>":
            found[-1] = tuple((f[2:] + [""])[:3])
    return found


def modules_in(text):
    """The modules that a go.mod requires. docker's own program does not say more."""
    return [(p, v, "") for p, v in re.findall(r"^\s+([\w.\-/~]+\.[\w.\-/~]+) (v\S+)", text, re.M)]


def go_modules(modules, notices):
    """Go checks each download against its public list of checksums."""
    sources = []
    with tempfile.TemporaryDirectory() as work:
        with open(os.path.join(work, "go.mod"), "w") as f:
            f.write("module notices\n")
        env = dict(os.environ, GOPROXY="https://proxy.golang.org", GOSUMDB="sum.golang.org", GOFLAGS="-mod=mod", GONOSUMDB="", GOPRIVATE="",
                   GOTOOLCHAIN="local")
        names = sorted({f"{p}@{v}" for p, v, _ in modules})
        out = go("mod", "download", "-json", *names, cwd=work, env=env)
        decoder, at, got = json.JSONDecoder(), 0, {}
        while out[at:].strip():
            at += len(out[at:]) - len(out[at:].lstrip())
            item, at = decoder.raw_decode(out, at)
            got[f"{item['Path']}@{item['Version']}"] = item
    for path, version, checksum in modules:
        if checksum and got[f"{path}@{version}"]["Sum"] != checksum:
            die(f"{path} {version} is not what the program was made of")
    without = []
    for name in names:
        item = got[name]
        part = f"{item['Path']} {item['Version']}"
        with zipfile.ZipFile(item["Zip"]) as z:
            files = [n for n in z.namelist() if wanted(n[len(name) + 1:])]
            texts = [notices.add(part, z.read(n)) for n in files]
        if not texts:
            without.append(name)
        if any(ASKS_FOR_SOURCE.search(t) for t in texts):
            with open(item["Zip"], "rb") as f:
                sources.append(f"{item['Path']} {item['Version']} {hashlib.sha256(f.read()).hexdigest()}")
    return without, sources


# --- All of it --------------------------------------------------------------------

def docker_packages(v, arch, work):
    """Unpacks Docker's packages in the versions of the image, for one kind of machine."""
    key = fetch("https://download.docker.com/linux/ubuntu/gpg", v["DOCKER_KEY_SHA256"])
    suite = Suite("https://download.docker.com/linux/ubuntu", v["UBUNTU_SUITE"], dearmor(key.decode()))
    want = {"docker-ce": v["DOCKER_CE_VERSION"], "docker-ce-cli": v["DOCKER_CE_VERSION"], "containerd.io": v["CONTAINERD_VERSION"],
            "docker-buildx-plugin": v["BUILDX_VERSION"], "docker-compose-plugin": v["COMPOSE_VERSION"]}
    for p in stanzas(suite.read(f"stable/binary-{arch}/Packages").decode()):
        if want.get(p["Package"]) == p["Version"]:
            deb = os.path.join(work, "package.deb")
            with open(deb, "wb") as f:
                f.write(fetch(f"{suite.base}/{p['Filename']}", p["SHA256"]))
            subprocess.run(["dpkg-deb", "-x", deb, os.path.join(work, "docker")], check=True)
            del want[p["Package"]]
    if want:
        die(f"Docker's archive for {arch} lacks: " + ", ".join(want))


def is_go(path):
    with open(path, "rb") as f:
        if f.read(4) != b"\x7fELF" or os.path.basename(path) == "docker-init":  # the build takes Ubuntu's in its place
            return False
    if not subprocess.run(["go", "version", path], capture_output=True).stdout:
        die(path + " is not made with Go: find out what it contains")
    return True


def programs_of(v, arch, work):
    """Gets the programs for one kind of machine: the paths of those that are made with Go."""
    os.mkdir(work)
    docker_packages(v, arch, work)
    github = "https://github.com"
    archive = os.path.join(work, "gh.tar.gz")
    with open(archive, "wb") as f:
        f.write(fetch(f"{github}/cli/cli/releases/download/v{v['GH_VERSION']}/gh_{v['GH_VERSION']}_linux_{arch}.tar.gz", v["GH_SHA256_" + arch]))
    os.mkdir(os.path.join(work, "gh"))
    subprocess.run(["tar", "-xzf", archive, "-C", os.path.join(work, "gh"), "--no-same-owner"], check=True)
    with open(os.path.join(work, "yq"), "wb") as f:
        f.write(fetch(f"{github}/mikefarah/yq/releases/download/v{v['YQ_VERSION']}/yq_linux_{arch}", v["YQ_SHA256_" + arch]))
    return [p for p in glob.glob(work + "/docker/**", recursive=True) + glob.glob(work + "/gh/*/bin/gh") + [work + "/yq"]
            if os.path.isfile(p) and not os.path.islink(p) and is_go(p)]


def together(programs):
    """What each program was made of, on all kinds of machines: {name: modules}"""
    found = {}
    for arch, paths in programs.items():
        for path in paths:
            name, modules = os.path.basename(path), modules_of(path)
            if not modules and name != "docker":
                die(f"{name} for {arch} does not say what it was made of")
            found.setdefault(name, set()).update(modules)
    names = {arch: sorted(map(os.path.basename, paths)) for arch, paths in programs.items()}
    if len({tuple(n) for n in names.values()}) != 1:
        die(f"not the same programs for all machines: {names}")
    return found


def runc_version(programs):
    """The packages do not say it. One licence text stands for all machines, so it must be the same."""
    found = {re.search(r"\tmod\tgithub.com/opencontainers/runc\tv([\d.]+)", go("version", "-m", p))[1]
             for paths in programs.values() for p in paths if p.endswith("/runc")}
    if len(found) != 1:
        die(f"not one version of runc for all machines: {sorted(found)}")
    return found.pop()


def main():
    need("go", "gpgv", "dpkg-deb", "tar")
    v, notices = versions(), Notices()
    number = lambda name: re.sub(r"^\d+:|-\d+~.*$", "", v[name])
    with tempfile.TemporaryDirectory() as work:
        print("getting the programs", file=sys.stderr)
        programs = {arch: programs_of(v, arch, os.path.join(work, arch)) for arch in ARCHES}
        found, runc = together(programs), runc_version(programs)
        mains = {  # the projects themselves
            "Docker Engine": f"moby/moby/docker-v{number('DOCKER_CE_VERSION')}", "Docker CLI": f"docker/cli/v{number('DOCKER_CE_VERSION')}",
            "containerd": f"containerd/containerd/v{number('CONTAINERD_VERSION')}", "runc": f"opencontainers/runc/v{runc}",
            "Docker Buildx": f"docker/buildx/v{number('BUILDX_VERSION')}", "Docker Compose": f"docker/compose/v{number('COMPOSE_VERSION')}",
            "gh": f"cli/cli/v{v['GH_VERSION']}", "yq": f"mikefarah/yq/v{v['YQ_VERSION']}"}
        for name, at in mains.items():
            repo, tag = at.rsplit("/", 1)
            for file in ("LICENSE", "NOTICE"):
                raw = fetch_any([f"https://raw.githubusercontent.com/{at}/{file}"])
                if raw:
                    notices.add(f"{name}, https://github.com/{repo} {tag}", raw)
                elif file == "LICENSE":
                    die("no licence found in " + at)
        found["docker"] = modules_in(fetch(f"https://raw.githubusercontent.com/{mains['Docker CLI']}/vendor.mod").decode())
        print("getting the parts of " + ", ".join(sorted(found)), file=sys.stderr)
        root = go("env", "GOROOT").strip()
        for name in ("LICENSE", "PATENTS"):
            with open(os.path.join(root, name), "rb") as f:
                notices.add("Go, https://go.dev", f.read())
        without, sources = go_modules(sorted({m for all in found.values() for m in all}), notices)
        if without:
            die("no licence found in " + ", ".join(without))

    known = {" ".join(s.split()[:2]) for s in sources}
    for text, parts in notices.texts.items():
        for part in parts:
            if ASKS_FOR_SOURCE.search(text) and part not in known:
                die(f"the licence of {part} may ask for its source: read it, then handle it here")

    line, thin = "=" * 80 + "\n", "-" * 80 + "\n"
    with open(OUT, "w") as f:
        f.write("Programs in this image contain parts of the projects below, each under its own\nlicence. image/notices.py made this list from the programs for x86_64 and\narm64.\n"
                "GitHub's runner is not in the published image, so its parts are not in this list.\n\n")
        for name in VERSIONS:
            f.write(f"{name}={v[name]}\n")
        for text, parts in notices.texts.items():
            f.write("\n" + line + "".join(p + "\n" for p in sorted(set(parts))) + thin + "\n" + text)
    with open(GO_SOURCES, "w") as f:
        f.write("# Made by image/notices.py: parts of Go programs in the image whose licence asks\n# for their source, with the SHA-256 of the archive at proxy.golang.org.\n")
        f.writelines(s + "\n" for s in sources)


if __name__ == "__main__":
    main()
