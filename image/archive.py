"""Downloads that are checked before use, for notices.py and sources.py."""
import base64
import hashlib
import http.client
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))


def die(text):
    sys.exit(os.path.basename(sys.argv[0]).removesuffix(".py") + ": " + text)


def need(*tools):
    for tool in tools:
        if not shutil.which(tool):
            die(f"'{tool}' is missing")


def fetch_any(urls):
    """The first address that exists, or None. Any other error is one."""
    for url in urls:
        try:
            return fetch(url)
        except urllib.error.HTTPError as e:
            if e.code != 404:
                raise
    return None


def versions(folder=HERE):
    with open(os.path.join(folder, "versions.env")) as f:
        return dict(re.findall(r"^(\w+)=(\S+)$", f.read(), re.M))


def fetch(url, sha256=None):
    """Returns the content of an address. A wrong checksum ends the program."""
    if not url.startswith("https://"):
        die("not an https address: " + url)
    for last in (False, False, True):
        try:
            with urllib.request.urlopen(url, timeout=120) as r:
                raw = r.read()
            break
        except urllib.error.HTTPError as e:
            if last or e.code < 500:
                raise
        except (OSError, http.client.HTTPException):  # also one that was cut short
            if last:
                raise
        time.sleep(3)
    if sha256 and hashlib.sha256(raw).hexdigest() != sha256:
        die("checksum mismatch: " + url)
    return raw


def dearmor(text):
    """A public key as gpgv wants it."""
    body = re.search(r"-----BEGIN PGP PUBLIC KEY BLOCK-----\n(?:.*: .*\n)*\n(.*?)\n(?:=.{4}\n)?-----END", text.replace("\r", ""), re.S)
    return base64.b64decode(body[1])


def stanzas(text):
    """The entries of a Packages, Sources or .dsc file, as dicts."""
    for block in re.split(r"\n{2,}", text.strip("\n")):
        fields, name = {}, None
        for line in block.split("\n"):
            if line[:1] in (" ", "\t"):
                fields[name] += "\n" + line.strip()
            elif ":" in line:
                name, _, value = line.partition(":")
                fields[name] = value.strip()
        yield fields


def sums(field):
    """{file name: SHA-256} from a field that lists checksums."""
    return {f[2]: f[0] for f in (line.split() for line in field.split("\n")) if len(f) == 3}


class Suite:
    """One suite of an apt archive. Its list of checksums must be signed."""

    def __init__(self, base, suite, keyring):
        self.base, self.at = base, f"{base}/dists/{suite}"
        with tempfile.TemporaryDirectory() as d:
            for name, raw in (("keys.gpg", keyring), ("InRelease", fetch(self.at + "/InRelease"))):
                with open(os.path.join(d, name), "wb") as f:
                    f.write(raw)
            r = subprocess.run(["gpgv", "--keyring", d + "/keys.gpg", "--output", d + "/signed", d + "/InRelease"],
                               capture_output=True, text=True)
            if r.returncode:
                die(f"the signature of {self.at}/InRelease is wrong:\n{r.stderr}")
            with open(d + "/signed") as f:  # only what was signed
                self.sums = sums(next(stanzas(f.read()))["SHA256"])

    def read(self, path):
        if path not in self.sums:
            die(f"{self.at} has no {path}")
        return fetch(f"{self.at}/{path}", self.sums[path])
