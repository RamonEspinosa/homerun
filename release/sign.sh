#!/usr/bin/env bash
# Signs the list of releases, on a computer where no jobs and no agents run.
#
#   release/sign.sh create FOLDER      once: makes a signer in a new folder
#   FOLDER/sign.sh sign REPO BRANCH    for each release: checks the list that
#                                      release/publish.sh left on BRANCH, and signs it
#
# `create` puts a copy of this script into the folder. Use that copy: whoever can
# change the repo could change this one. --no-rebuild after BRANCH signs without
# building the program again to compare it. --without-image is needed for a list that
# leaves out the VM image which the last one had. See docs/signing.md.
#
# The private part is made, opened and used by ssh-keygen alone, which asks for its
# passphrase. This script never reads it.
#
# Whoever can push decides what is in the repo, so nothing in it is checked out, and
# no text from it becomes a command, an option or a path before it was compared with
# what is expected.
set -euo pipefail
umask 077
export LC_ALL=C

die() { printf 'sign: %s\n' "$*" >&2; exit 1; }

namespace=homerun-index-v1
signer=homerun-release
file=release-signer
module=github.com/RamonEspinosa/homerun
# Rebuilding uses the version of Go that the repo names, but never one older than
# this, whose known faults could be used here. Raise it with mise.toml.
minimum_go=1.27.5
# The first list of a new folder may have a number up to 1000 above this. The same
# as firstNumber in internal/update/update.go.
first_number=0
for tool in git python3 ssh-keygen; do command -v "$tool" >/dev/null || die "'$tool' is missing"; done

# outside_git FOLDER: neither it nor a folder above it is a git repo, where the
# private part could be committed.
outside_git() {
  local d=$1
  while :; do
    if [ -e "$d/.git" ] || { [ -f "$d/HEAD" ] && [ -d "$d/objects" ]; }; then
      die "$d is a git repo, where the private part could be committed. Choose a folder outside of it"
    fi
    [ "$d" != / ] || break
    d=$(dirname "$d")
  done
}

create() {
  [ $# -ge 1 ] && [ -n "$1" ] || die "name a new folder: release/sign.sh create FOLDER"
  if [ "${2:-}" != --here ]; then
    [ -z "${2:-}" ] || die "unknown argument $2"
    if [ -d /usr/local/lib/homerun ] || [ -d "${HOMERUN_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/homerun}" ]; then
      die "this computer runs jobs. Make the signer on another one, where no agents work either. If you have no other, add --here"
    fi
  fi
  [ ! -e "$1" ] && [ ! -L "$1" ] || die "$1 exists already; name a new folder"
  local parent
  parent=$(cd -P "$(dirname "$1")" 2>/dev/null && pwd) || die "the folder above $1 does not exist"
  outside_git "$parent"
  folder=${parent%/}/$(basename "$1")
  mkdir "$folder"
  trap 'rm -rf "$folder"' EXIT
  chmod 700 "$folder"
  echo "Choose a passphrase of several words. It is needed for each release, and cannot be recovered."
  ssh-keygen -q -t ed25519 -a 200 -C "$signer" -f "$folder/$file" || die "nothing was made"
  if ssh-keygen -y -P '' -f "$folder/$file" >/dev/null 2>&1 </dev/null; then
    die "a passphrase is needed; nothing was made"
  fi
  [ -s "$folder/$file" ] && [ -s "$folder/$file.pub" ] || die "nothing was made"
  awk -v s="$signer" '{ print s, $1, $2 }' "$folder/$file.pub" >"$folder/signer-line.txt"
  cp "$0" "$folder/sign.sh"
  chmod 700 "$folder/sign.sh"
  trap - EXIT
  echo
  echo "Made $folder. Never copy it to a computer that runs jobs or agents, or to GitHub."
  echo "Only this line is public. It belongs in internal/release/signers.txt:"
  echo
  cat "$folder/signer-line.txt"
}

sum() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

# rebuild COMMIT VERSION TIME REPO: builds the program again and compares it. Of the
# repo's text, only the version of Go gets out of its files, as a plain number.
# `go build` runs nothing from the source, and finds no other program to run: its
# environment is new and its PATH empty.
rebuild() {
  local commit=$1 want go root arch part flags
  go=$(command -v go) || die "Go is missing, which is needed to build the program again and compare it. Install it from https://go.dev/dl, or add --no-rebuild to trust the computer that built it"
  [[ $go == /* ]] || die "'go' is not a program in your PATH"

  want=$(at "$commit" mise.toml | sed -n 's/^go = "\(.*\)"$/\1/p') || die "not signed: $commit has no mise.toml"
  local part_re='(0|[1-9][0-9]{0,2})' a b c x y z
  [[ $want =~ ^$part_re\.$part_re(\.$part_re)?$ ]] || die "not signed: the version of Go in mise.toml of $commit is not a plain one"
  IFS=. read -r a b c <<<"$want"
  IFS=. read -r x y z <<<"$minimum_go"
  [ $((a * 1000000 + b * 1000 + ${c:-0})) -ge $((x * 1000000 + y * 1000 + z)) ] ||
    die "not signed: mise.toml of $commit asks for Go $want, which is older than $minimum_go. An old one can have known faults"

  mkdir "$work/source" "$work/empty"
  python3 -I - "$repo" "$commit" "$work/source" "$module" <<'PY' || exit 1
import os, re, subprocess, sys

repo, commit, to, module = sys.argv[1:]

def stop(text):
    sys.exit("sign: not signed: " + text)

def git(*args):
    return subprocess.run(["git", "-C", repo, "--no-replace-objects", *args], check=True, stdout=subprocess.PIPE).stdout

seen = {}
for entry in git("ls-tree", "-r", "-z", "--full-tree", commit).split(b"\0")[:-1]:
    about, path = entry.split(b"\t", 1)
    mode, kind, blob = about.decode().split()
    # No links and no other repos. A Mac takes a.go and A.go for one file.
    if mode not in ("100644", "100755") or kind != "blob":
        stop("the source has something that is not a plain file: " + ascii(path))
    if not re.fullmatch(rb"[A-Za-z0-9._][A-Za-z0-9._-]*(/[A-Za-z0-9._][A-Za-z0-9._-]*)*", path):
        stop("the source has a file with a strange name: " + ascii(path))
    path = path.decode()
    parts = path.lower().split("/")
    if {".", "..", ".git"} & set(parts) or parts[0] == "vendor" or path.lower().endswith(".syso"):
        stop("the source has a file that does not belong there: " + path)
    for n in range(1, len(parts) + 1):
        exact = path.split("/")[:n]
        if seen.setdefault("/".join(parts[:n]), exact) != exact:
            stop("two names in the source differ only in capitals: " + path)
    raw = git("cat-file", "blob", blob)
    if path == "go.mod":
        lines = raw.decode("ascii", "replace").split("\n")
        if lines[0] != "module " + module or any(l.split()[:1] == ["module"] for l in lines[1:]):
            stop("the line 'module' in go.mod is not the expected one")
        if any(re.match(r"\s*replace\b", l) for l in lines):
            stop("go.mod replaces a module by another one")
    full = os.path.join(to, path)
    os.makedirs(os.path.dirname(full), exist_ok=True)
    with open(full, "xb") as f:
        f.write(raw)
if "go.mod" not in seen:
    stop("the source has no go.mod")
PY

  # Modules and Go itself come only from Go's own servers, whose checksums Go checks.
  local clean=(env -i HOME="$HOME" TMPDIR="$work" LC_ALL=C CGO_ENABLED=0 GOENV=off GOWORK=off GOFLAGS=-mod=readonly
    GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org 'GOVCS=*:off')
  root=$("${clean[@]}" PATH=/usr/bin:/bin GOTOOLCHAIN="go$want" "$go" env GOROOT) && [ -x "$root/bin/go" ] &&
    [ "$("${clean[@]}" PATH=/usr/bin:/bin GOTOOLCHAIN=local "$root/bin/go" env GOVERSION)" = "go$want" ] ||
    die "not signed: Go $want could not be used. The Go that is installed here must be 1.21 or newer, from https://go.dev/dl"

  # The same as in release/publish.sh.
  flags="-X '$module/internal/app.Version=$2' -X '$module/internal/app.Built=release' -X '$module/internal/app.CommitTime=$3' -X '$module/internal/app.Repo=$4'"
  for arch in arm64 amd64; do
    for part in homerun homerun-root; do
      echo "building $part $2 for linux-$arch again"
      local options=(-trimpath -buildvcs=false -o "$work/$part-linux-$arch") from=./cmd/root
      if [ "$part" = homerun ]; then options+=(-ldflags "$flags") from=./cmd/cli; fi
      (cd "$work/source" && "${clean[@]}" PATH="$work/empty" GOTOOLCHAIN=local GOOS=linux GOARCH=$arch \
        "$root/bin/go" build "${options[@]}" "$from" 2>&1 | cat -v) || die "not signed: the program could not be built"
      python3 -I -c 'import json, sys; sys.exit(json.load(open(sys.argv[1]))["program"]["files"][sys.argv[2]][sys.argv[3]]["sha256"] != sys.argv[4])' \
        "$work/index.json" "linux-$arch" "$part" "$(sum "$work/$part-linux-$arch")" ||
        die "not signed: $part for linux-$arch is not what commit $commit gives here. The computer that built it may not be clean"
    done
  done
}

# g is git without anything that runs other programs or replaces what is read.
g() {
  git -C "$repo" --no-pager --no-replace-objects -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -c log.showSignature=false -c protocol.ext.allow=never "$@"
}

# at COMMIT PATH: a file exactly as it is in a commit. No filter or attribute applies.
at() { g cat-file blob "$1:$2"; }

# may_sign COMMIT: prints the lines of the signers that a program of this commit
# trusts, or stops. The rules are exactly those of signers() in
# internal/release/signing.go, and a test compares the two: what is shown here must
# not be less than what the program takes.
may_sign() {
  { at "$1" internal/release/signers.txt || true; } 2>/dev/null | python3 -I -c '
import re, sys

raw = sys.stdin.buffer.read(16385)
if len(raw) > 16384:
    sys.exit("sign: not signed: internal/release/signers.txt is too large")
for n, line in enumerate(raw.split(b"\n"), 1):
    if not re.fullmatch(rb"[ -~]*", line):
        sys.exit(f"sign: not signed: line {n} of internal/release/signers.txt has a character that does not belong there")
    if line and line[:1] != b"#":
        if not re.fullmatch(sys.argv[1].encode() + rb" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI[A-P][A-Za-z0-9+/]{42}", line):
            sys.exit(f"sign: not signed: line {n} of internal/release/signers.txt is not a signer as sign.sh create writes it")
        print(line.decode())
' "$signer"
}

sign() {
  local home branch rebuild=1 without= mode url origin main list
  case ":$PATH:" in *:[!/]*) die "your PATH has a folder that does not start with /, so files of a repo could be run as commands. Take it out first" ;; esac
  home=$(cd -P "$(dirname "$0")" && pwd)
  [ -f "$home/$file" ] || die "there is no signer beside this script. Run the copy in your signing folder"
  outside_git "$home"
  mode=$(ls -ldL "$home/$file")
  case $mode in -???------*) ;; *) die "others can read $home/$file. Run: chmod 600 $home/$file" ;; esac
  [ $# -ge 2 ] || die "name the clone and the branch: $0 sign REPO BRANCH"
  branch=$2
  for mode in ${3+"${@:3}"}; do
    case $mode in --no-rebuild) rebuild= ;; --without-image) without=1 ;; *) die "unknown argument $mode" ;; esac
  done
  [[ $branch =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]] || die "that is not the name of a branch with a list, such as list-1"
  unset $(git rev-parse --local-env-vars) GIT_EXTERNAL_DIFF
  repo=$(cd -P "$1" 2>/dev/null && pwd) || die "there is no folder $1"
  g rev-parse --git-dir >/dev/null 2>&1 || die "$1 is not a clone of the repo"
  url=$(g remote get-url origin) || die "$1 has no remote 'origin'"
  [[ $url =~ ^(https://([^@/]*@)?github\.com/|git@github\.com:|ssh://git@github\.com/)([A-Za-z0-9_-]+/[A-Za-z0-9._-]+)/?$ ]] ||
    die "the remote 'origin' of $1 is not a repo at GitHub"
  origin=${BASH_REMATCH[3]%.git}
  # Into names of our own, because a tag, or a branch in other capitals, could be
  # taken for main. From here on, only the numbers of the commits count.
  g fetch -q --no-tags --no-recurse-submodules origin "+refs/heads/main:refs/homerun-sign/main" "+refs/heads/$branch:refs/homerun-sign/list" 2>&1 | cat -v ||
    die "could not get main and $branch from GitHub"
  main=$(g rev-parse --verify 'refs/homerun-sign/main^{commit}')
  list=$(g rev-parse --verify 'refs/homerun-sign/list^{commit}')

  work=$(mktemp -d "$home/work.XXXXXX")
  trap 'rm -rf "$work"' EXIT
  cd "$work" # some tools look for settings in the folder where they are started
  at "$list" release/index.json >"$work/index.json" 2>/dev/null || die "the branch $branch at GitHub has no release/index.json"

  # Prints: number, then for a program that is new: version, commit, time.
  python3 -I - "$work/index.json" "$home/last.json" "$first_number" "$without" >"$work/plan" <<'PY' || exit 1
import json, os, re, sys, time

def stop(text):
    sys.exit("sign: not signed: " + text)

def need(ok, text):
    if not ok:
        stop(text)

def read(path):
    with open(path, "rb") as f:
        raw = f.read((1 << 20) + 1)
    need(len(raw) < 1 << 20, "the list is too large")
    x = json.loads(raw.decode("ascii"))
    # Rules out that two programs read the same bytes in different ways.
    need((json.dumps(x, indent=2) + "\n").encode() == raw, "the list is not written the way release/publish.sh writes it")
    return x

def small(x):
    if isinstance(x, dict):
        for k, v in x.items():
            # Go also takes other letters for these, such as a long s for an s.
            need(re.fullmatch("[a-z0-9_.-]+", k), "a name in the list has capital letters or strange ones: " + ascii(k))
            small(v)

def keys(x, all, some=()):
    need(set(all) <= set(x) <= set(all) | set(some), "the list has other entries than expected: " + ascii(sorted(x)))

def file(x):
    need(type(x["size"]) is int and 0 < x["size"] < 2 << 30 and re.fullmatch("[0-9a-f]{64}", x["sha256"]), "a size or checksum is wrong")

def day(version):
    return [int(n) for n in version.split(".")]

def same(a, b):
    # Not ==, for which 1, 1.0 and True are the same, and so is another order.
    return json.dumps(a) == json.dumps(b)

def check(new, last):
    without = sys.argv[4] == "1"
    need(not without or new.get("image") is None, "--without-image was given, but the list has an image")
    if same(new, last): # signed before, but perhaps never pushed
        print(new["number"])
        return
    small(new)
    keys(new, ("format", "number", "expires"), ("program", "image"))
    need(new["format"] == 1, "its format is not known here")
    before = last["number"] if last else int(sys.argv[3])
    need(type(new["number"]) is int and before < new["number"] <= before + 1000,
         f"its number is {ascii(new['number'])}, and the last one signed here is {before}")
    left = (new["expires"] - time.time()) / 86400
    need(type(new["expires"]) is int and 1 < left < 100, f"it is valid for {left:.0f} days")
    p, i = new.get("program"), new.get("image")
    for what in ("program", "image"):
        need(not (last and last.get(what) and new.get(what) is None) or what == "image" and without,
             f"the {what} is missing, which the last list had" + (". If you chose that, add --without-image" if what == "image" else ""))
    if p is not None:
        keys(p, ("version", "tag", "commit", "time", "files"))
        need(re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", p["version"]) and p["tag"] == p["version"], "the program's version is wrong")
        need(re.fullmatch("[0-9a-f]{40}", p["commit"]) and type(p["time"]) is int, "the program's commit is wrong")
        # Machines would take nothing that is made after it, until that day.
        need(p["time"] < time.time() + 86400, "the program's commit has a date in the future")
        keys(p["files"], ("linux-arm64", "linux-amd64"))
        for platform, both in p["files"].items():
            keys(both, ("homerun", "homerun-root"))
            for name, f in both.items():
                keys(f, ("asset", "size", "sha256"))
                need(f["asset"] == f"{name}-{platform}", "a file has the wrong name: " + ascii(f["asset"]))
                file(f)
    if i is not None:
        keys(i, ("version", "tag", "manifests"))
        need(re.fullmatch(r"[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]{1,3})?", i["version"]) and i["tag"] == "image-" + i["version"], "the image's version is wrong")
        need(day(i["version"])[:3] <= list(time.gmtime(time.time() + 86400)[:3]), "the image's version is a date in the future")
        need(i["manifests"] and set(i["manifests"]) <= {"arm64", "x86_64"}, "the image is for unknown machines")
        for arch, m in i["manifests"].items():
            need(m["arch"] == arch and m["image_version"] == i["version"], "an image's manifest belongs to another image")
            keys(m["files"], ("vmlinux", "rootfs.img"))
            for f in m["files"].values():
                keys(f, ("size", "sha256"))
                file(f)
    if last:
        q, j = last.get("program"), last.get("image")
        need(not q or same(p, q) or p["version"] != q["version"] and p["time"] > q["time"], "the program is not newer than the last one signed here, or was changed")
        need(not j or i is None or same(i, j) or day(i["version"]) > day(j["version"]), "the image is not newer than the last one signed here, or was changed")
    print(new["number"])
    if p and not (last and same(last.get("program"), p)):
        print(p["version"], p["commit"], p["time"])

try:
    last = read(sys.argv[2]) if os.path.exists(sys.argv[2]) else None
    check(read(sys.argv[1]), last)
except (ValueError, KeyError, TypeError, AttributeError, RecursionError) as e:
    stop("the list is damaged: " + ascii(e))
PY

  local number version= commit= time= was= trusted=
  at "$main" release/sign.sh 2>/dev/null | cmp -s - "$home/sign.sh" ||
    printf 'NOTE: release/sign.sh in the repo is not the same as this copy. See "When sign.sh changes" in docs/signing.md.\n\n'
  { read -r number; read -r version commit time || true; } <"$work/plan"
  if [ -f "$home/last.json" ]; then
    echo "Changes since the last list that was signed here:"
    diff -u "$home/last.json" "$work/index.json" | cat -v || true
    was=$(sed -n 's/^    "commit": "\([0-9a-f]\{40\}\)",$/\1/p' "$home/last.json")
  else
    echo "This is the first list for this signing folder:"
    cat -v "$work/index.json"
  fi
  echo

  if [ -n "$version" ]; then
    g merge-base --is-ancestor "$commit" "$main" 2>/dev/null || die "not signed: the program was built from $commit, which is not on main at GitHub"
    [ "$(g log -1 --format=%ct "$commit")" = "$time" ] || die "not signed: the time of $commit is wrong"
    trusted=$(may_sign "$commit") || exit 1
    trusted=${trusted:-NOBODY: there is no signer in internal/release/signers.txt}
    if [ -n "$was" ] && ! g cat-file -e "$was^{commit}" 2>/dev/null; then
      echo "NOTE: THE COMMIT SIGNED LAST, $was, IS NOT IN THIS REPO, so nothing can be compared with it."
      echo "NOT SHOWN: what went into the program since then, and WHETHER WHO MAY SIGN HAS CHANGED."
      echo "This is right once, after a move to a new repo. At any other time, stop."
      echo "Look at the commits up to $commit yourself, and at who may sign now:"
      echo "$trusted"
      echo
    elif [ -n "$was" ]; then
      g merge-base --is-ancestor "$was" "$commit" 2>/dev/null ||
        echo "NOTE: the commit signed last, $was, is NOT part of this version. Something was taken out that is not shown here."
      echo "What went into the program since then. Look for commits that you do not know:"
      g log --format='  %h %an: %s' "$was..$commit" 2>&1 | cat -v || true
      if [ "$(g rev-parse "$was:internal/release/signers.txt" 2>/dev/null)" != "$(g rev-parse "$commit:internal/release/signers.txt" 2>/dev/null)" ]; then
        echo "NOTE: this version changes WHO MAY SIGN (internal/release/signers.txt). Now it is:"
        echo "$trusted"
      fi
      echo
    else
      echo "NOT SHOWN: what went into the program, because this folder has signed none before."
      echo "Look at the commits up to $commit yourself, and at who may sign:"
      echo "$trusted"
      echo
    fi
    if [ -n "$rebuild" ]; then
      rebuild "$commit" "$version" "$time" "$origin"
      echo "The program is exactly what commit $commit gives."
    else
      echo "NOT CHECKED: whether the program was built from commit $commit. Signing trusts the computer that built it."
    fi
  fi
  if grep -q '^  "image": {$' "$work/index.json"; then
    echo "The VM image cannot be compared this way: signing trusts the computer that built it."
  else
    echo "NOTE: THIS LIST HAS NO VM IMAGE. Machines keep the one they have, but get no newer one, and"
    echo "new machines have to build theirs. Without a newer one, GitHub stops giving them jobs after some time."
  fi
  echo
  printf 'Type the number of the list, %s, to sign it: ' "$number"
  read -r answer || true
  [ "$answer" = "$number" ] || die "not signed"

  ssh-keygen -q -Y sign -f "$home/$file" -n "$namespace" "$work/index.json" || die "not signed"
  may_sign "$main" >"$work/signers.txt" || exit 1
  ssh-keygen -q -Y verify -f "$work/signers.txt" -I "$signer" -n "$namespace" -s "$work/index.json.sig" <"$work/index.json" >/dev/null 2>&1 ||
    die "this signer is not in internal/release/signers.txt on main, so no machine would take the list"

  # A commit on top of main, made without checking anything out.
  local name blob tree signed
  export GIT_INDEX_FILE=$work/index
  g read-tree "$main"
  for name in index.json index.json.sig; do
    blob=$(g hash-object -w --no-filters "$work/$name")
    g update-index --add --replace --cacheinfo "100644,$blob,release/$name"
  done
  tree=$(g write-tree)
  signed=$(g commit-tree "$tree" -p "$main" -m "Release list $number") || die "git could not make the commit"
  unset GIT_INDEX_FILE
  cat "$work/index.json" >"$home/last.json"
  echo
  echo "Signed. Machines take it once it is on main. This puts it there, and changes no file in your clone:"
  echo
  printf '  git -C %q push origin %s:refs/heads/main\n' "$repo" "$signed"
}

case ${1:-} in
  create|sign) what=$1; shift; "$what" "$@" ;;
  *) sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p;}' "$0"; [ "${1:-}" = --help ] || [ "${1:-}" = -h ] || exit 1 ;;
esac
