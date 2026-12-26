#!/usr/bin/env python3
"""Collect the licences of what is compiled into the programs of the image.

    mise exec -- python3 -I image/notices.py

Ubuntu's packages bring theirs along. These do not, or not all: Docker's packages,
`gh`, `yq` and GitHub's runner. The programs themselves say what is in them, so this
downloads the ones that versions.env pins, asks them, and gets each part's licence
from the part itself. It needs the internet, Go and dpkg-deb, and writes

    image/rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt   for the image
    image/go-sources.txt    parts whose licence asks for the source, with checksums

Run it after a change of versions.env. A test and the build compare the versions.
"""
import base64
import glob
import hashlib
import json
import os
import re
import subprocess
import sys
import tarfile
import tempfile
import zipfile

sys.dont_write_bytecode = True  # nothing may appear in the source folder
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from archive import HERE, Suite, dearmor, die, fetch, fetch_any, need, stanzas, versions

OUT = os.path.join(HERE, "rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt")
GO_SOURCES = os.path.join(HERE, "go-sources.txt")
ARCH = "amd64"  # the only kind of machine that an image is published for
# What the list depends on. The build of the image compares these, too.
VERSIONS = ("RUNNER_VERSION", "DOCKER_CE_VERSION", "CONTAINERD_VERSION", "BUILDX_VERSION", "COMPOSE_VERSION", "GH_VERSION", "YQ_VERSION")
# Packages of the runner whose notices only mention such a licence, looked at one by one.
ONLY_MENTIONS = ("Microsoft.AspNetCore.WebUtilities", "Microsoft.Net.Http.Headers", "Microsoft.VisualStudio.Validation")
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


# --- GitHub's runner ---------------------------------------------------------------

# Packages that name neither a licence file nor the commit they were made from.
OLD_PACKAGES = {"Minimatch/2.0.0": "SLaks/Minimatch/master", "YamlDotNet.Signed/5.3.0": "aaubry/YamlDotNet/v5.3.0"}


def repo_licence(package, spec):
    """The licence in the repo that a package was made from, at that commit."""
    m = re.search(r'<repository [^>]*url="(?:https|git)://github\.com/([^"]+?)(?:\.git)?"[^>]* commit="([0-9a-f]{40})"', spec)
    at = OLD_PACKAGES.get(package) or m and f"{m[1]}/{m[2]}"
    if not at:
        die(f"{package} names no licence; look for it and add it to OLD_PACKAGES")
    names = "LICENSE.txt", "LICENSE", "LICENSE.TXT", "LICENSE.md", "License.txt"
    return fetch_any(f"https://raw.githubusercontent.com/{at}/{name}" for name in names) or die(f"no licence found in {at} for {package}")


def runner(root, v, notices):
    """Compares its files with those of the NuGet packages that its lists name."""
    have, packages = {}, set()
    for path in glob.glob(root + "/bin/*"):
        if os.path.isfile(path):
            with open(path, "rb") as f:
                have[hashlib.sha256(f.read()).hexdigest()] = os.path.basename(path)
    for path in glob.glob(root + "/bin/*.deps.json"):
        with open(path) as f:
            packages |= {k for k, p in json.load(f)["libraries"].items() if p["type"] != "project"}
    # The runner's own files, and scripts, are GitHub's; the image has that licence.
    missing = {n for n in have.values() if n.endswith((".dll", ".so")) and not re.match(r"(Runner\..*|Sdk)\.dll$", n)} | {"createdump"}
    for package in sorted(packages):
        name, version = package.lower().replace("runtimepack.", "").split("/")
        with tempfile.TemporaryFile() as f:
            f.write(fetch(f"https://api.nuget.org/v3-flatcontainer/{name}/{version}/{name}.{version}.nupkg"))
            z = zipfile.ZipFile(f)
            mine = {have.get(hashlib.sha256(z.read(n)).hexdigest()) for n in z.namelist()} - {None}
            if not mine & missing:
                continue  # only named: .NET itself brings a newer one
            missing -= mine
            spec = next(z.read(n).decode("utf-8-sig") for n in z.namelist() if n.endswith(".nuspec") and "/" not in n)
            licence = re.search(r'<license type="file">([^<]+)', spec)
            files = [n for n in z.namelist() if "/" not in n and wanted(n)]
            if licence and licence[1] not in files:
                files.append(licence[1])
            for n in files:
                notices.add(package, z.read(n))
            if not any(re.search("licen|eula", n, re.I) for n in files):
                notices.add(package, repo_licence(package, spec))
    for node in glob.glob(root + "/externals/*"):
        if not os.path.exists(node + "/LICENSE"):
            die(f"{os.path.basename(node)} in the runner has no licence")
    if missing:
        die("no known package has these files of the runner: " + ", ".join(sorted(missing)))
    # hashFiles is one file that was made of npm packages.
    lock = json.loads(fetch(f"https://raw.githubusercontent.com/actions/runner/v{v['RUNNER_VERSION']}/src/Misc/expressionFunc/hashFiles/package-lock.json"))
    for path, p in sorted(lock["packages"].items()):
        if not path or p.get("dev"):
            continue
        part = f"{path.split('node_modules/')[-1]} {p['version']} (npm)"
        with tempfile.TemporaryFile() as f:
            raw = fetch(p["resolved"])
            if hashlib.sha512(raw).digest() != base64.b64decode(p["integrity"].removeprefix("sha512-")):
                die("checksum mismatch: " + p["resolved"])
            f.write(raw)
            f.seek(0)
            with tarfile.open(fileobj=f) as t:
                files = [m for m in t if m.isfile() and wanted(m.name.split("/", 1)[1])]
                for m in files:
                    notices.add(part, t.extractfile(m).read())
        if not files:
            die(f"{part} has no licence file")


# --- All of it --------------------------------------------------------------------

def docker_packages(v, work):
    """Unpacks Docker's packages in the versions of the image."""
    key = fetch("https://download.docker.com/linux/ubuntu/gpg", v["DOCKER_KEY_SHA256"])
    suite = Suite("https://download.docker.com/linux/ubuntu", v["UBUNTU_SUITE"], dearmor(key.decode()))
    want = {"docker-ce": v["DOCKER_CE_VERSION"], "docker-ce-cli": v["DOCKER_CE_VERSION"], "containerd.io": v["CONTAINERD_VERSION"],
            "docker-buildx-plugin": v["BUILDX_VERSION"], "docker-compose-plugin": v["COMPOSE_VERSION"]}
    for p in stanzas(suite.read(f"stable/binary-{ARCH}/Packages").decode()):
        if want.get(p["Package"]) == p["Version"]:
            deb = os.path.join(work, "package.deb")
            with open(deb, "wb") as f:
                f.write(fetch(f"{suite.base}/{p['Filename']}", p["SHA256"]))
            subprocess.run(["dpkg-deb", "-x", deb, os.path.join(work, "docker")], check=True)
            del want[p["Package"]]
    if want:
        die("Docker's archive lacks: " + ", ".join(want))


def is_go(path):
    with open(path, "rb") as f:
        if f.read(4) != b"\x7fELF" or os.path.basename(path) == "docker-init":  # the build takes Ubuntu's in its place
            return False
    if not subprocess.run(["go", "version", path], capture_output=True).stdout:
        die(path + " is not made with Go: find out what it contains")
    return True


def main():
    need("go", "gpgv", "dpkg-deb", "tar")
    v, notices = versions(), Notices()
    number = lambda name: re.sub(r"^\d+:|-\d+~.*$", "", v[name])
    with tempfile.TemporaryDirectory() as work:
        print("getting the programs", file=sys.stderr)
        docker_packages(v, work)
        github = "https://github.com"
        for name, url in (
                ("runner", f"{github}/actions/runner/releases/download/v{v['RUNNER_VERSION']}/actions-runner-linux-x64-{v['RUNNER_VERSION']}.tar.gz"),
                ("gh", f"{github}/cli/cli/releases/download/v{v['GH_VERSION']}/gh_{v['GH_VERSION']}_linux_{ARCH}.tar.gz")):
            archive = os.path.join(work, name + ".tar.gz")
            with open(archive, "wb") as f:
                f.write(fetch(url, v[f"{name.upper()}_SHA256_{ARCH}"]))
            os.mkdir(os.path.join(work, name))
            subprocess.run(["tar", "-xzf", archive, "-C", os.path.join(work, name), "--no-same-owner"], check=True)
        with open(os.path.join(work, "yq"), "wb") as f:
            f.write(fetch(f"{github}/mikefarah/yq/releases/download/v{v['YQ_VERSION']}/yq_linux_{ARCH}", v["YQ_SHA256_" + ARCH]))

        programs = [p for p in glob.glob(work + "/docker/**", recursive=True) + glob.glob(work + "/gh/*/bin/gh") + [work + "/yq"]
                    if os.path.isfile(p) and not os.path.islink(p) and is_go(p)]
        found = {os.path.basename(p): modules_of(p) for p in programs}
        runc = re.search(r"\tmod\tgithub.com/opencontainers/runc\tv([\d.]+)", go("version", "-m", next(p for p in programs if p.endswith("/runc"))))[1]
        mains = {  # the projects themselves
            "Docker Engine": f"moby/moby/docker-v{number('DOCKER_CE_VERSION')}", "Docker CLI": f"docker/cli/v{number('DOCKER_CE_VERSION')}",
            "containerd": f"containerd/containerd/v{number('CONTAINERD_VERSION')}", "runc": f"opencontainers/runc/v{runc}",
            "Docker Buildx": f"docker/buildx/v{number('BUILDX_VERSION')}", "Docker Compose": f"docker/compose/v{number('COMPOSE_VERSION')}",
            "gh": f"cli/cli/v{v['GH_VERSION']}", "yq": f"mikefarah/yq/v{v['YQ_VERSION']}", "GitHub Actions Runner": f"actions/runner/v{v['RUNNER_VERSION']}"}
        for name, at in mains.items():
            repo, tag = at.rsplit("/", 1)
            for file in ("LICENSE", "NOTICE"):
                raw = fetch_any([f"https://raw.githubusercontent.com/{at}/{file}"])
                if raw:
                    notices.add(f"{name}, https://github.com/{repo} {tag}", raw)
                elif file == "LICENSE":
                    die("no licence found in " + at)
        for name, modules in found.items():
            if not modules and name != "docker":
                die(f"{name} does not say what it was made of")
        found["docker"] = modules_in(fetch(f"https://raw.githubusercontent.com/{mains['Docker CLI']}/vendor.mod").decode())
        print("getting the parts of " + ", ".join(sorted(found)), file=sys.stderr)
        root = go("env", "GOROOT").strip()
        for name in ("LICENSE", "PATENTS"):
            with open(os.path.join(root, name), "rb") as f:
                notices.add("Go, https://go.dev", f.read())
        without, sources = go_modules(sorted({m for all in found.values() for m in all}), notices)
        if without:
            die("no licence found in " + ", ".join(without))
        print("getting the parts of GitHub's runner", file=sys.stderr)
        runner(work + "/runner", v, notices)

    known = {" ".join(s.split()[:2]) for s in sources}
    for text, parts in notices.texts.items():
        for part in parts:
            if ASKS_FOR_SOURCE.search(text) and part not in known and part.split("/")[0] not in ONLY_MENTIONS:
                die(f"the licence of {part} may ask for its source: read it, then handle it here")

    line, thin = "=" * 80 + "\n", "-" * 80 + "\n"
    with open(OUT, "w") as f:
        f.write("Programs in this image contain parts of the projects below, each under its own\nlicence. image/notices.py made this list from the programs for x86_64:\n\n")
        for name in VERSIONS:
            f.write(f"{name}={v[name]}\n")
        for text, parts in notices.texts.items():
            f.write("\n" + line + "".join(p + "\n" for p in sorted(set(parts))) + thin + "\n" + text)
    with open(GO_SOURCES, "w") as f:
        f.write("# Made by image/notices.py: parts of Go programs in the image whose licence asks\n# for their source, with the SHA-256 of the archive at proxy.golang.org.\n")
        f.writelines(s + "\n" for s in sources)


if __name__ == "__main__":
    main()
