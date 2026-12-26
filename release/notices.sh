#!/usr/bin/env bash
# Prints the licences of everything that is compiled into the program: Go itself and
# each module that a package of it comes from, on every system it is built for.
#
#   mise exec -- release/notices.sh > release/THIRD-PARTY.txt
#
# A test compares that file with what this prints, so it cannot be forgotten when a
# module is added or updated. release/publish.sh puts it beside the program.
set -euo pipefail
export LC_ALL=C CGO_ENABLED=0

die() { printf 'notices: %s\n' "$*" >&2; exit 1; }

cd "$(dirname "${BASH_SOURCE[0]}")/.."
modules=$(for system in linux/amd64 linux/arm64 darwin/arm64; do
  GOOS=${system%/*} GOARCH=${system#*/} go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/...
done | sort -u)
[ -n "$modules" ] || die "go names no modules"

part() { # NAME FOLDER
  local f found=
  printf '\n%s\n%s\n' "================================================================================" "$1"
  for f in "$2"/LICEN[SC]E* "$2"/COPYING* "$2"/NOTICE*; do
    [ -f "$f" ] || continue
    found=1
    printf '%s\n\n' "--------------------------------------------------------------------------------"
    tr -d '\r' <"$f"
    [ -z "$(tail -c 1 "$f")" ] || echo
  done
  [ -n "$found" ] || die "$1 has no licence file in $2; look for its licence and handle it here"
}

echo "This program contains parts of the projects below, each under its own licence."
part "Go, https://go.dev" "$(go env GOROOT)"
while read -r path version folder; do
  part "$path $version" "$folder"
done <<<"$modules"
