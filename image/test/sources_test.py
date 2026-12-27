#!/usr/bin/env python3
"""Test image/sources.py without the internet: python3 -I image/test/sources_test.py

The archive is a small one of this test, signed with a key that exists only for it."""
import hashlib
import importlib.util
import io
import json
import lzma
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import urllib.error

IMAGE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

PIECE = 200_000  # small, so that there are some


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


class SourcesTest(unittest.TestCase):
    ARCH, LINUX, DEB = "x86_64", "x86_64", "amd64"

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        # A copy, so that its versions can name the files of this test.
        self.image = os.path.join(self.dir, "image")
        shutil.copytree(IMAGE, self.image, ignore=shutil.ignore_patterns("__pycache__"))
        self.git("init", "-q")
        self.git("add", "-A", "-f")
        sys.path.insert(0, self.image)
        self.addCleanup(sys.path.remove, self.image)
        for name in ("archive", "sources"):
            sys.modules.pop(name, None)
            spec = importlib.util.spec_from_file_location(name, os.path.join(self.image, name + ".py"))
            sys.modules[name] = module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
            setattr(self, name, module)
        self.web = {}
        self.archive.fetch = self.sources.fetch = self.fetch
        self.gpg("--quick-generate-key", "test", "ed25519", "sign", "never")
        self.keyring = self.gpg("--export")

        self.pins, v = {}, self.archive.versions()
        for path, (url, _) in self.sources.kernel_files(v, self.ARCH).items():
            self.web[url] = path.encode()
        for name, path in (("KERNEL_SHA256", f"kernel/linux-{v['KERNEL_VERSION']}.tar.xz"), ("KERNEL_CONFIG_SHA256_" + self.LINUX, "kernel/base.config"),
                           ("KERNEL_CONFIG_LICENSE_SHA256", "kernel/firecracker-LICENSE"), ("KERNEL_CONFIG_NOTICE_SHA256", "kernel/firecracker-NOTICE")):
            self.pins[name] = sha(path.encode())
        base = io.BytesIO()
        with tarfile.open(fileobj=base, mode="w:gz") as t:
            m = tarfile.TarInfo("./usr/share/keyrings/ubuntu-archive-keyring.gpg")
            m.size = len(self.keyring)
            t.addfile(m, io.BytesIO(self.keyring))
        u = v["UBUNTU_VERSION"]
        self.web[f"https://cdimage.ubuntu.com/ubuntu-base/releases/{u}/release/ubuntu-base-{u}-base-amd64.tar.gz"] = base.getvalue()
        self.pins["UBUNTU_SHA256_amd64"] = sha(base.getvalue())
        with open(self.image + "/go-sources.txt", "w") as f:
            f.write(f"# a comment\ngithub.com/Some/part v1.0.0 {sha(b'part')}\n")
        self.web["https://proxy.golang.org/github.com/!some/part/@v/v1.0.0.zip"] = b"part"
        text = self.read("versions.env")
        for name, value in self.pins.items():
            text = re.sub(f"(?m)^{name}=.*$", f"{name}={value}", text)
        self.write("versions.env", text)

        self.now, self.before = v["UBUNTU_SNAPSHOT"], v["UBUNTU_SOURCE_SNAPSHOTS"].split(",")[0]
        self.publish(self.now, [("bash", "5.3-1"), ("qemu", "1:10-1"), ("glibc", "2.43-2"), ("glib2.0", "2.88-1"), ("tini", "0.19-6")])
        self.publish(self.before, [("glibc", "2.43-1")])
        for moment in v["UBUNTU_SOURCE_SNAPSHOTS"].split(",")[1:]:
            self.publish(moment, [])
        self.work = os.path.join(self.dir, "work")
        self.build(v)

    def fetch(self, url, sha256=None):
        if url not in self.web:
            raise urllib.error.HTTPError(url, 404, "not found", {}, None)
        if sha256 and sha(self.web[url]) != sha256:
            self.archive.die("checksum mismatch: " + url)
        return self.web[url]

    def gpg(self, *args, stdin=b""):
        home = os.path.join(self.dir, "gpg")
        os.makedirs(home, 0o700, exist_ok=True)
        r = subprocess.run(["gpg", "--homedir", home, "--batch", "--quiet", "--passphrase", "", "--pinentry-mode", "loopback", *args],
                           input=stdin, capture_output=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.addCleanup(subprocess.run, ["gpgconf", "--homedir", home, "--kill", "all"])
        return r.stdout

    def git(self, *args):
        env = {k: x for k, x in os.environ.items() if not k.startswith("GIT_")}
        subprocess.run(["git", "-C", self.image, *args], check=True, env=env)

    def rewrite(self, change):
        """Changes the archive: a function gets its files, {name: content}."""
        with io.BufferedReader(self.sources.Joined(self.pieces())) as whole, tarfile.open(fileobj=whole, mode="r|") as t:
            files = {m.name: t.extractfile(m).read() for m in t}
        change(files)
        end = self.pieces()[0][:-3]
        for p in self.pieces():
            os.remove(p)
        with self.sources.Pieces(end, PIECE) as pieces, tarfile.open(fileobj=pieces, mode="w|") as t:
            for name, raw in files.items():
                m = tarfile.TarInfo(name)
                m.size = len(raw)
                t.addfile(m, io.BytesIO(raw))

    def sources_txt(self, old, new):
        with open(os.path.join(self.work, "out", self.ARCH, "sources.txt")) as f:
            text = f.read()
        self.assertIn(old, text)
        self.leave("sources.txt", text.replace(old, new))

    def read(self, name):
        with open(os.path.join(self.image, name)) as f:
            return f.read()

    def write(self, name, text):
        with open(os.path.join(self.image, name), "w") as f:
            f.write(text)

    def publish(self, moment, packages):
        """An archive with these source packages, all of them in main."""
        base, entries = f"https://snapshot.ubuntu.com/ubuntu/{moment}", []
        for name, version in packages:
            short = version.split(":")[-1]
            files = {f"{name}_{short}.tar.xz": f"source of {name} {version}".encode() * 100, f"{name}.orig.tar.xz": b"the same in each version"}
            listed = lambda: "".join(f"\n {sha(raw)} {len(raw)} {n}" for n, raw in files.items())
            files[f"{name}_{short}.dsc"] = f"Format: 3.0\nSource: {name}\nVersion: {version}\nChecksums-Sha256:{listed()}\n".encode()
            entries.append(f"Package: {name}\nVersion: {version}\nDirectory: pool/{name}\nChecksums-Sha256:{listed()}\n")
            self.web |= {f"{base}/pool/{name}/{n}": raw for n, raw in files.items()}
        for suite in ("", "-updates", "-security"):
            at, sums = f"{base}/dists/resolute{suite}", "SHA256:"
            for component in ("main", "universe"):
                raw = lzma.compress("\n".join(entries if component == "main" and not suite else []).encode())
                self.web[f"{at}/{component}/source/Sources.xz"] = raw
                sums += f"\n {sha(raw)} {len(raw)} {component}/source/Sources.xz"
            self.web[at + "/InRelease"] = self.gpg("--clearsign", stdin=f"Suite: resolute{suite}\n{sums}\n".encode())

    def build(self, v):
        """What image/build.sh leaves."""
        out = os.path.join(self.work, "out", self.ARCH)
        os.makedirs(out)
        doc = os.path.join(self.image, "rootfs/usr/share/doc")
        notices = ""
        for n in self.sources.NOTICES:
            path = os.path.join(doc, n)
            notices += f"{self.sources.sha(path) if os.path.exists(path) else sha(b'x')}  {n}\n"
        files = {"vmlinux": "kernel", "rootfs.img": "disk", "kernel.config": "CONFIG_X=y", "packages.txt": "",
                 "manifest.json": self.manifest(v), "files.txt": "etc/hostname\nusr/lib/ci-runners/agent\n",
                 "kernel.inputs": self.inputs(), "rootfs.inputs": self.inputs(), "licences.txt": notices,
                 "sources.txt": f"bash\t5.3-1\tbash\t5.3-1\t\t\ndocker-ce\t{v['DOCKER_CE_VERSION']}\tdocker-ce\t{v['DOCKER_CE_VERSION']}\t\t\n"
                                "qemu-user\t1:10-1\tqemu\t1:10-1\tglibc (= 2.43-1), glib2.0 (= 2.88-1)\t\ntini-static\t0.19-6\ttini\t0.19-6\tglibc (= 2.43-1)\t\nlibc6\t2.43-2\tglibc\t2.43-2\t\t\n"}
        for name, text in files.items():
            self.leave(name, text)

    def manifest(self, v, **other):
        return json.dumps({"contract": 2, "arch": self.ARCH, "runner": {"version": v["RUNNER_VERSION"], "size": 7, "sha256": v["RUNNER_SHA256_" + self.DEB]}} | other)

    def inputs(self):
        return "".join(f"{s}  {n}\n" for n, s in self.sources.inputs().items())

    def leave(self, name, text):
        out = os.path.join(self.work, "out", self.ARCH)
        with open(os.path.join(out, name), "w") as f:
            f.write(text)
        with open(os.path.join(out, "build.sha256"), "w") as f:
            f.writelines(f"{self.sources.sha(os.path.join(out, n))}  {n}\n" for n in sorted(os.listdir(out)) if n != "build.sha256" and n != "sources")

    def refused(self, text, run=None):
        with self.assertRaises(SystemExit) as e:
            (run or (lambda: self.sources.check(self.work, self.ARCH)))()
        self.assertIn(text, str(e.exception))

    def collect(self, size=PIECE):
        self.sources.collect(self.work, self.ARCH, size)

    def pieces(self):
        d = os.path.join(self.work, "out", self.ARCH, "sources")
        return [os.path.join(d, n) for n in sorted(os.listdir(d))]

    def test_complete(self):
        self.collect()
        self.sources.check(self.work, self.ARCH)
        pieces = self.pieces()
        self.assertGreater(len(pieces), 2)
        self.assertTrue(all(os.path.getsize(p) == PIECE for p in pieces[:-1]))
        # As a person unpacks it, by the words in the release.
        there = os.path.join(self.dir, "there")
        os.mkdir(there)
        subprocess.run(["sh", "-c", 'cat "$1"/sources-"$3".tar.* | tar -x -C "$2"', "_", os.path.dirname(pieces[0]), there, self.ARCH], check=True)
        for path in ("README", "kernel/kernel.config", "ubuntu/qemu_10-1/qemu_10-1.dsc", "ubuntu/glibc_2.43-1/glibc_2.43-1.tar.xz",
                     "ubuntu/glibc_2.43-2/glibc_2.43-2.tar.xz", "go/github.com_Some_part@v1.0.0.zip", "build/builder/kernel.sh", "build/kernel/job.config"):
            self.assertTrue(os.path.getsize(os.path.join(there, path)), path)
        self.assertFalse(os.path.exists(os.path.join(there, "ubuntu/docker-ce")))

    def test_nothing_collected(self):
        self.refused("the sources are missing")

    def test_missing_piece(self):
        self.collect()
        os.remove(self.pieces()[1])
        self.refused("not complete")

    def test_cut_short(self):
        self.collect()
        os.remove(self.pieces()[-1])
        self.refused("is damaged")

    def test_damaged_piece(self):
        self.collect()
        with tarfile.open(fileobj=io.BufferedReader(self.sources.Joined(self.pieces())), mode="r|") as t:
            at = next(m.offset_data for m in t if m.name.endswith("bash_5.3-1.tar.xz"))
        with open(self.pieces()[at // PIECE], "r+b") as f:
            f.seek(at % PIECE)
            f.write(b"X")
        self.refused("bash_5.3-1.tar.xz in the sources is not the right one")

    def test_source_that_the_image_needs_since(self):
        self.collect()
        out = os.path.join(self.work, "out", self.ARCH, "sources.txt")
        with open(out) as f:
            text = f.read()
        self.leave("sources.txt", text + "less\t9-1\tless\t9-1\t\t\n")
        self.refused("the source of less 9-1 is missing")

    def test_dsc_changed_after_collect(self):
        at = "ubuntu/bash_5.3-1/bash_5.3-1"
        self.collect()
        self.rewrite(lambda files: None)
        self.sources.check(self.work, self.ARCH)  # writing it again alone changes nothing

        def comment(files):
            files[at + ".dsc"] = b"Comment: x\n" + files[at + ".dsc"]
        self.rewrite(comment)
        self.refused("bash_5.3-1.dsc in the sources is not the right one")

    def test_dsc_and_tarball_changed_after_collect(self):
        at = "ubuntu/bash_5.3-1/bash_5.3-1"
        self.collect()

        def both(files):
            old = files[at + ".tar.xz"]
            files[at + ".tar.xz"] = b"another source"
            files[at + ".dsc"] = files[at + ".dsc"].replace(sha(old).encode(), sha(b"another source").encode())
        self.rewrite(both)
        self.refused("bash_5.3-1.dsc in the sources is not the right one")
        self.refused("bash_5.3-1.tar.xz in the sources is not the right one")
        self.refused("names other files than Ubuntu's signed list")

    def test_tarball_dropped_from_dsc_and_archive(self):
        self.collect()

        def drop(files):
            del files["ubuntu/bash_5.3-1/bash_5.3-1.tar.xz"]
            dsc = "ubuntu/bash_5.3-1/bash_5.3-1.dsc"
            files[dsc] = b"\n".join(line for line in files[dsc].split(b"\n") if not line.endswith(b"5.3-1.tar.xz"))
        self.rewrite(drop)
        self.refused("bash_5.3-1.tar.xz is missing in the sources")

    def test_list_of_checksums(self):
        self.collect()
        path = os.path.join(self.work, "out", self.ARCH, "sources.sha256")
        with open(path) as f:
            text = f.read()
        with open(path, "w") as f:
            f.writelines(line for line in text.splitlines(True) if "/bash" not in line)
        self.refused("sources.sha256 does not list the source of bash 5.3-1")
        os.remove(path)
        self.refused("sources.sha256 is missing")

    def test_file_that_does_not_belong(self):
        self.collect()
        self.rewrite(lambda files: files.update({"build/notes": b"x"}))
        self.refused("build/notes does not belong in the sources")

    def test_static_programs_name_their_parts(self):
        qemu, tini = "glibc (= 2.43-1), glib2.0 (= 2.88-1)", "0.19-6\ttini\t0.19-6\tglibc (= 2.43-1)"
        with open(os.path.join(self.work, "out", self.ARCH, "sources.txt")) as f:
            good = f.read()
        for old, new, want in ((qemu, "glibc (= 2.43-1)", "which glib2.0 is compiled into qemu-user"),
                               (qemu, "glib2.0 (= 2.88-1)", "which glibc is compiled into qemu-user"),
                               (qemu, "", "which glib2.0 and glibc is compiled into qemu-user"),
                               (tini, "0.19-6\ttini\t0.19-6\t", "which glibc is compiled into tini-static"),
                               ("qemu-user\t", "qemu-other\t", "does not name qemu-user"),
                               ("tini-static\t", "tini\t", "does not name tini-static")):
            with self.subTest(want):
                self.leave("sources.txt", good)
                self.sources_txt(old, new)
                self.refused(want, self.collect)
                self.refused(want)

    def test_files_that_git_does_not_track(self):
        self.write(".gitignore", "*.swp\n")
        self.git("add", ".gitignore")
        self.write("ignored.swp", "private")
        self.write("untracked", "private")
        self.collect()
        self.sources.check(self.work, self.ARCH)

        def look(files):
            self.assertIn("build/vm.py", files)
            self.assertIn("build/.gitignore", files)
            self.assertFalse([n for n in files if "ignored" in n or "untracked" in n])
        self.rewrite(look)
        # One that the build takes along is in the image, so its source is needed.
        self.write("rootfs/usr/untracked", "x")
        self.leave("kernel.inputs", self.inputs())
        self.leave("rootfs.inputs", self.inputs())
        self.refused("rootfs/usr/untracked is part of the build, but git does not track it")

    def test_without_git(self):
        self.collect()
        path = os.environ["PATH"]
        self.addCleanup(os.environ.__setitem__, "PATH", path)
        os.environ["PATH"] = self.dir
        self.refused("git does not run")
        os.environ["PATH"] = path
        shutil.rmtree(os.path.join(self.image, ".git"))
        self.refused("git does not say which files belong to the source")
        self.refused("git does not say which files belong to the source", self.collect)

    def test_too_many_pieces(self):
        self.refused("99 pieces", lambda: self.collect(1000))

    def test_unknown_source(self):
        with open(os.path.join(self.work, "out", self.ARCH, "sources.txt"), "a") as f:
            f.write("less\t9-1\tless\t9-1\t\t\n")
        self.refused("less 9-1", self.collect)

    def test_other_build(self):
        self.collect()
        with open(os.path.join(self.work, "out", self.ARCH, "rootfs.img"), "w") as f:
            f.write("another disk")
        self.refused("rootfs.img is missing or from another build")

    def test_part_built_from_something_else(self):
        self.collect()
        self.leave("kernel.inputs", re.sub(r"\S+(  kernel/job.config\n)", sha(b"older") + r"\1", self.inputs()))
        self.refused("the kernel was built with another kernel/job.config")
        self.leave("kernel.inputs", self.inputs() + sha(b"gone") + "  builder/gone.sh\n")
        self.refused("the kernel was built with another builder/gone.sh")

    def test_build_scripts_changed_after_the_build(self):
        self.collect()
        for name in ("build.sh", "vm.py"):
            text = self.read(name)
            self.write(name, text + "# changed\n")
            self.refused(f"the kernel was built with another {name}")
            self.refused(f"the rootfs was built with another {name}")
            self.write(name, text)
        self.sources.check(self.work, self.ARCH)

    def test_same_inputs_as_the_build_notes(self):
        with open(os.path.join(self.image, "build.sh")) as f:
            function = re.search(r"(?ms)^inputs\(\) \{.*?^\}\n", f.read())[0]
        r = subprocess.run(["bash", "-euc", f"here=$1\n{function}inputs", "_", self.image], capture_output=True, text=True, check=True)
        self.assertEqual(dict(reversed(line.split()) for line in r.stdout.splitlines()), self.sources.inputs())

    def test_another_notice_in_the_image(self):
        self.collect()
        with open(os.path.join(self.work, "out", self.ARCH, "licences.txt")) as f:
            text = f.read()
        self.leave("licences.txt", re.sub(r"\S+(  qemu/COPYING\n)", sha(b"other") + r"\1", text))
        self.refused("qemu/COPYING in the image is another one than in this source")

    def test_page_for_another_image(self):
        self.collect()
        self.write("SOURCES.md", self.read("SOURCES.md").replace("image 2", "image 1"))
        self.refused("SOURCES.md is not for image")

    def test_missing_notice(self):
        self.collect()
        path = os.path.join(self.work, "out", self.ARCH, "licences.txt")
        with open(path) as f:
            text = f.read()
        self.leave("licences.txt", "".join(line for line in text.splitlines(True) if "THIRD-PARTY" not in line))
        self.refused("lacks the notice ci-runners/THIRD-PARTY.txt")
        self.leave("licences.txt", re.sub(r"\S+(  qemu/copyright\n)", sha(b"") + r"\1", text))
        self.refused("lacks the notice qemu/copyright")

    def test_githubs_runner_in_the_image(self):
        self.collect()
        agent = "usr/lib/ci-runners/agent\n"
        for name in ("opt/actions-runner/run.sh", "opt/actions-runner/bin/Runner.Listener", "root/Runner.Worker.dll", "System.Net.Http.Formatting.dll"):
            self.leave("files.txt", agent + name + "\n")
            self.refused("contains GitHub's runner")
        self.leave("files.txt", "")
        self.refused("files.txt does not say")
        self.leave("files.txt", agent + "usr/bin/Runner\nopt/actions-runner-notes\n")
        self.sources.check(self.work, self.ARCH)
        v = self.archive.versions()
        for wrong in ({"contract": 1}, {"runner": None}, {"runner_version": "2.1.0"}, {"runner": {"version": v["RUNNER_VERSION"], "size": 7, "sha256": "0" * 64}},
                      {"runner": {"version": v["RUNNER_VERSION"], "sha256": v["RUNNER_SHA256_" + self.DEB]}}):
            self.leave("manifest.json", self.manifest(v, **wrong))
            self.refused("does not name GitHub's runner")

    def test_image_for_another_machine(self):
        self.collect()
        self.leave("manifest.json", self.manifest(self.archive.versions(), arch="riscv64"))
        self.refused("has an image for riscv64, not " + self.ARCH)

    def test_notices_for_other_versions(self):
        self.collect()
        self.write("versions.env", re.sub(r"(?m)^YQ_VERSION=.*$", "YQ_VERSION=99", self.read("versions.env")))
        self.refused("THIRD-PARTY.txt is not for YQ_VERSION=99")

    def test_wrong_signature(self):
        url = f"https://snapshot.ubuntu.com/ubuntu/{self.now}/dists/resolute/InRelease"
        self.web[url] = self.web[url].replace(b"Suite: resolute", b"Suite: Resolute")
        self.refused("signature", self.collect)

    def test_wrong_checksum(self):
        self.web[f"https://snapshot.ubuntu.com/ubuntu/{self.now}/pool/bash/bash_5.3-1.tar.xz"] += b"X"
        self.refused("checksum mismatch", self.collect)


class ArmTest(SourcesTest):
    """All of it again: an image for ARM is checked as strictly."""
    ARCH, LINUX, DEB = "arm64", "aarch64", "arm64"

    def test_not_the_files_of_the_other_kind(self):
        # The base configuration and the runner are not the same ones, and nothing takes one for the other.
        v = self.archive.versions()
        arm, x86 = (self.sources.kernel_files(v, a)["kernel/base.config"] for a in ("arm64", "x86_64"))
        self.assertNotEqual(arm, x86)
        self.assertIn("-aarch64-", arm[0])
        self.collect()
        self.leave("manifest.json", self.manifest(v, runner={"version": v["RUNNER_VERSION"], "size": 7, "sha256": v["RUNNER_SHA256_amd64"]}))
        self.refused("does not name GitHub's runner")
        self.leave("manifest.json", self.manifest(v))
        os.rename(os.path.join(self.work, "out/arm64"), os.path.join(self.work, "out/x86_64"))
        self.refused("has an image for arm64, not x86_64", lambda: self.sources.check(self.work, "x86_64"))


if __name__ == "__main__":
    unittest.main()
