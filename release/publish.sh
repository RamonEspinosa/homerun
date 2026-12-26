#!/usr/bin/env bash
# Publishes a version of the program, of the VM image, or both, as releases in
# this project's own repo. Machines take only what release/index.json lists, and
# only if the owner has signed that list.
#
#   release/publish.sh [--program vX.Y.Z] [--image x86_64]            # dry run
#   release/publish.sh [--program vX.Y.Z] [--image x86_64] --publish
#   release/publish.sh --renew --publish    # the same versions, valid for longer
#
# --without-image, with --program or --renew, takes the image off the list. Then the
# signer has to choose that, too.
#
# A dry run builds and checks everything, asks GitHub nothing but whether the
# release exists, and changes nothing. --publish uploads. Nothing reaches a machine
# before release/index.json is signed, on another computer, and on the default
# branch: see docs/signing.md.
#
# Build and test the image first: image/build.sh --without-runner, image/test/run.sh.
# Then collect its source: image/sources.py collect. An image is refused if any of that
# is missing, or if GitHub's runner is in it.
set -euo pipefail

die() { printf 'publish: %s\n' "$*" >&2; exit 1; }

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_dir"
version= arches= publish= renew= without=
days=60 # for which a list is valid; publish something, or --renew, before that
while [ $# -gt 0 ]; do
  case $1 in
    --program) version=${2:-}; [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "write the version as v1.2.3"; shift 2 ;;
    --image) arches=${2:-}; [ "$arches" = x86_64 ] || die "only an image for x86_64 is published for now: the licences and sources are collected for that one"; shift 2 ;;
    --publish) publish=1; shift ;;
    --renew) renew=1; shift ;;
    --without-image) without=1; shift ;;
    -h|--help) sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p}' "$0"; exit ;;
    *) die "unknown argument $1; see --help" ;;
  esac
done
[ -z "$renew" ] || [ -z "$version$arches" ] || die "a new version renews the list anyway; leave out --renew"
[ -z "$renew" ] || [ -f release/index.json ] || die "there is no list to renew"
[ -z "$without" ] || [ -z "$arches" ] || die "--image and --without-image exclude each other"
[ -n "$version$arches$renew" ] || die "nothing to publish; see --help"
for tool in gh git python3 sha256sum; do command -v "$tool" >/dev/null || die "'$tool' is missing"; done

origin=$(git remote get-url origin)
repo=$(sed -E 's#^(https?://([^@/]*@)?github\.com/|git@github\.com:|ssh://git@github\.com/)##; s#\.git/?$##' <<<"$origin")
[[ $repo =~ ^[A-Za-z0-9_-]+/[A-Za-z0-9._-]+$ ]] || die "the remote 'origin' is not a GitHub repo"
name=$(sed -n 's/^const Name = "\(.*\)"$/\1/p' internal/app/app.go)
commit=$(git rev-parse HEAD)

# problem stops a real run and is only told in a dry one.
problem() { if [ -n "$publish" ]; then die "$1"; else printf 'WOULD STOP: %s\n' "$1"; fi; }

[ -z "$(git status --porcelain)" ] || problem "the source folder has changes that are not committed"
git merge-base --is-ancestor HEAD "refs/remotes/origin/HEAD" 2>/dev/null ||
  git merge-base --is-ancestor HEAD "refs/remotes/origin/main" 2>/dev/null ||
  problem "this commit is not on the default branch at GitHub, as last fetched"

work=$(mktemp -d "${TMPDIR:-/tmp}/publish.XXXXXX")
trap 'rm -rf "$work"' EXIT

free_tag() { # TAG: a published version never changes
  if gh release view "$1" -R "$repo" --json tagName >/dev/null 2>&1; then
    die "the release $1 exists already. Machines refuse a version that changed: use a new one"
  fi
}

if [ -n "$version" ]; then
  free_tag "$version"
  want=go$(sed -n 's/^go = "\(.*\)"$/\1/p' mise.toml)
  [ "$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null)" = "$want" ] || die "$want is needed on the PATH, for example with: mise exec -- $0 ..."
  mkdir "$work/program"
  package=$(sed -n 's/^module //p' go.mod)/internal/app
  flags="-X '$package.Version=$version' -X '$package.Built=release' -X '$package.CommitTime=$(git log -1 --format=%ct)' -X '$package.Repo=$repo'"
  for arch in arm64 amd64; do
    echo "building $name $version for linux-$arch"
    export CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=linux GOARCH=$arch
    go build -trimpath -buildvcs=false -ldflags "$flags" -o "$work/program/$name-linux-$arch" ./cmd/cli
    # As in ./install: without a version, so that it changes only with its code.
    go build -trimpath -buildvcs=false -o "$work/program/$name-root-linux-$arch" ./cmd/root
    unset GOOS GOARCH
  done
  cp LICENSE release/THIRD-PARTY.txt "$work/program/" # machines ignore what the list does not name
fi

if [ -n "$arches" ]; then
  image_version=$(sed -n 's/^IMAGE_VERSION=//p' image/versions.env)
  image_tag=image-$image_version
  free_tag "$image_tag"
  mkdir "$work/image"
  arch=$arches from=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}/out/$arches
  for f in vmlinux rootfs.img manifest.json kernel.config packages.txt; do
    [ -f "$from/$f" ] || die "$from/$f is missing; run image/build.sh --without-runner $arch"
  done
  # No build and no sources.py may change these files until they are uploaded.
  exec 9>"$from/../../lock"
  flock -n 9 || die "a build is running"
  ln -s "$from/vmlinux" "$work/image/vmlinux-$arch" # links, because the files are large
  ln -s "$from/rootfs.img" "$work/image/rootfs-$arch.img"
  ln -s "$from/kernel.config" "$work/image/kernel-$arch.config"
  ln -s "$from/packages.txt" "$work/image/packages-$arch.txt"
  cp "$from/manifest.json" "$work/image/manifest-$arch.json"
  # It reads all of it, compares it with what the image was made of, and says what is missing.
  python3 -I image/sources.py check || die "without its complete source and notices, the image is not published"
  ln -s "$from/sources/"* "$work/image/"
  cp LICENSE image/SOURCES.md "$work/image/"
  cp image/rootfs/usr/share/doc/qemu/COPYING "$work/image/GPL-2.0.txt"
  cp image/rootfs/usr/share/doc/qemu/COPYING.LIB "$work/image/LGPL-2.1.txt"
  cp image/rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt "$work/image/"
  for f in "$work/image"/*; do
    [ "$(stat -Lc %s "$f")" -lt $((2 << 30)) ] || die "${f##*/} is larger than the 2 GiB that a release takes"
  done
fi

echo "checking the files"
NAME=$name VERSION=$version COMMIT=$commit TIME=$(git log -1 --format=%ct) IMAGE_VERSION=${image_version:-} ARCHES=$arches WITHOUT=$without DAYS=$days \
python3 -I - "$work" release/index.json <<'PY'
import hashlib, json, os, sys, time

work, old = sys.argv[1:]
env = os.environ
index = {"format": 1, "number": 0, "expires": 0}
if os.path.exists(old):
    with open(old) as f:
        index = json.load(f)
    if index.get("format") != 1:
        sys.exit("publish: release/index.json has a format that this script does not know")

index["number"] += 1
index["expires"] = int(time.time()) + int(env["DAYS"]) * 86400

def entry(path):
    with open(path, "rb") as f:
        return {"size": os.path.getsize(path), "sha256": hashlib.file_digest(f, "sha256").hexdigest()}

def day(version):
    return [int(x) for x in version.split(".")]

if env["VERSION"]:
    if index.get("program", {}).get("time", 0) >= int(env["TIME"]):
        sys.exit("publish: this commit is not newer than the published version, so no machine would take it")
    files = {}
    for arch in ("arm64", "amd64"):
        files["linux-" + arch] = {
            name: {"asset": f"{name}-linux-{arch}", **entry(f"{work}/program/{name}-linux-{arch}")}
            for name in (env["NAME"], env["NAME"] + "-root")}
    index["program"] = {"version": env["VERSION"], "tag": env["VERSION"], "commit": env["COMMIT"],
                        "time": int(env["TIME"]), "files": files}

if env["WITHOUT"] and not index.pop("image", None):
    sys.exit("publish: the list has no image, so leave out --without-image")

if env["ARCHES"]:
    version = env["IMAGE_VERSION"]
    before = index.get("image", {}).get("version")
    if before and day(before) >= day(version):
        sys.exit(f"publish: raise IMAGE_VERSION: {version} is not newer than the published {before}")
    manifests = {}
    for arch in env["ARCHES"].split(","):
        with open(f"{work}/image/manifest-{arch}.json") as f:
            m = json.load(f)
        if m["image_version"] != version or m["arch"] != arch:
            sys.exit(f"publish: the image built for {arch} is version {m['image_version']} for {m['arch']}, not {version}; build it again")
        for name, asset in (("vmlinux", "vmlinux-" + arch), ("rootfs.img", f"rootfs-{arch}.img")):
            if m["files"][name] != entry(f"{work}/image/{asset}"):
                sys.exit(f"publish: {name} for {arch} is not what its manifest says; build it again")
        manifests[arch] = m
    index["image"] = {"version": version, "tag": "image-" + version, "manifests": manifests}

with open(f"{work}/index.json", "w") as f:
    json.dump(index, f, indent=2)
    f.write("\n")
PY

list() { (cd "$1" && for f in *; do printf '  %-32s %12s  %s\n' "$f" "$(stat -Lc %s "$f")" "$(sha256sum <"$f" | cut -c1-64)"; done); }

upload() { # TAG TITLE FOLDER NOTES
  printf '\nrelease %s of %s, "%s", from commit %s\n' "$1" "$repo" "$2" "$commit"
  list "$3"
  [ -n "$publish" ] || return 0
  # A draft first: nobody sees it until it is complete.
  gh release create "$1" -R "$repo" --draft --target "$commit" --title "$2" --notes "$4" "$3"/*
  gh release view "$1" -R "$repo" --json assets >"$work/uploaded.json"
  python3 -I - "$work/uploaded.json" "$3" <<'PY' || die "the upload of $1 is incomplete; delete the draft at GitHub and try again"
import hashlib, json, os, sys
with open(sys.argv[1]) as f:
    there = {a["name"]: a for a in json.load(f)["assets"]}
for name in os.listdir(sys.argv[2]):
    path = os.path.join(sys.argv[2], name)
    a = there.get(name)
    with open(path, "rb") as f:
        digest = "sha256:" + hashlib.file_digest(f, "sha256").hexdigest()
    if not a or a["size"] != os.path.getsize(path) or a.get("digest") not in (None, "", digest):
        sys.exit(f"{name} differs")
PY
  gh release edit "$1" -R "$repo" --draft=false >/dev/null
}

[ -z "$version" ] || upload "$version" "$name $version" "$work/program" "Installed by \`$name update\`, which checks it against the signed release/index.json."
[ -z "$arches" ] || upload "$image_tag" "homerun job image $image_version" "$work/image" \
"The virtual machine that jobs run in, for x86_64. \`homerun setup\` downloads it and checks it against the signed release/index.json.

It is built from Ubuntu packages and from others. It is not made or endorsed by Canonical or Docker. GitHub's runner is not in it: each machine gets that from GitHub, and checks it.

Each part has its own licence: SOURCES.md says which, and THIRD-PARTY.txt has those of the parts of single programs. The complete source of the parts under the GPL and LGPL is in this release. To unpack it: \`cat sources-x86_64.tar.* | tar -x\`."

echo
if [ -n "$without" ]; then
  echo "THE VM IMAGE IS TAKEN OFF THE LIST. Machines keep the one they have, but get no newer one."
  echo
fi
if [ -z "$publish" ]; then
  echo "release/index.json would change like this:"
  diff -u --label now --label then <(cat release/index.json 2>/dev/null || true) "$work/index.json" || true
  echo
  echo "DRY RUN: nothing was published or changed."
  exit
fi
cp "$work/index.json" release/index.json
rm -f release/index.json.sig # it was for the list before
number=$(sed -n 's/^  "number": \([0-9]*\),$/\1/p' release/index.json)
echo "Published. No machine takes it before the list is signed. Put it on a branch of its own:"
echo
echo "  git switch -c list-$number && git add release && git commit -m 'List $number, not signed yet' && git push origin list-$number && git switch -"
echo
echo "Then, on the computer where your signing folder is:"
echo
echo "  FOLDER/sign.sh sign REPO list-$number${without:+ --without-image}"
case $(git config user.email || true) in
  *@users.noreply.github.com) ;;
  *) echo; echo "NOTE: git puts your real email address into commits here. See \"Your email address\" in docs/signing.md." ;;
esac
if grep -qs '^var Open = ""$' internal/release/release.go || ! grep -qs '^homerun-release ' internal/release/signers.txt; then
  echo
  echo "Releases are still turned off in this source, so machines take none: see docs/signing.md."
fi
