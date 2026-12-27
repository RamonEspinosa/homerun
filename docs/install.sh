#!/bin/sh
# Installs homerun, as published and signed, for one user, then offers to run its setup.
# Installing needs no sudo, no source and no Go:
#
#   curl -fsSL https://ramonespinosa.github.io/homerun/install.sh | sh
#
# It downloads the list of releases and its signature, checks that the owner has signed
# the list and that it has not expired, then takes the program that the list names, if
# its SHA-256 is right. `homerun update` checks the same later. What nothing checks is
# this script: whoever can change this site or its repo can change it.
#
# HOMERUN_BIN_DIR sets the folder (default ~/.local/bin).
set -eu

name=homerun
repo=RamonEspinosa/homerun
# The same as in internal/release/signers.txt; a test compares them.
signers='homerun-release ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINyz2cni0GOzaJ2gXk8sVufRzea0sCmdtJr1/DyBERiR'

die() { printf 'install: %s\n' "$*" >&2; exit 1; }

get() { # URL FILE
  curl -fsSL --proto '=https' --retry 3 --connect-timeout 20 -o "$2" "$1" ||
    die "could not download $1. Nothing was installed; check the internet connection and try again"
}

# All of it is in functions that the last line calls, so that a download of this script
# that was cut short does nothing.
main() {
  [ "$(id -u)" != 0 ] || die "run this as your normal user, without sudo. If there is only root, make one:
  adduser NAME && usermod -aG sudo NAME
Then log in as NAME"

  case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) platform=linux-amd64 arch=x86_64 ;;
    Linux-aarch64 | Linux-arm64) platform=linux-arm64 arch=arm64 ;;
    *) die "nothing is published for $(uname -s) on $(uname -m), only for 64-bit Linux on Intel, AMD and ARM. To build it: https://github.com/$repo" ;;
  esac
  # A 64-bit kernel can have a 32-bit system on it, as on some Raspberry Pis. The
  # program is static, so it runs there, too.

  bin_dir=${HOMERUN_BIN_DIR:-$HOME/.local/bin}
  case $bin_dir in /*) ;; *) die "write HOMERUN_BIN_DIR as a full path, not $bin_dir" ;; esac
  if [ -e "$bin_dir/$name" ]; then
    die "$bin_dir/$name is there already, so nothing was changed. To get the newest version, run:
  $bin_dir/$name update"
  fi

  # What this script and `homerun setup` need, asked for once.
  packages=
  for need in curl:curl ssh-keygen:openssh-client nft:nftables ip:iproute2 sysctl:procps; do
    PATH=$PATH:/usr/sbin:/sbin command -v "${need%%:*}" >/dev/null 2>&1 || packages="$packages ${need#*:}"
  done
  [ -z "$packages" ] || die "some programs are missing. On Ubuntu and Debian, install them with this, then try again:
  sudo apt update && sudo apt install -y$packages"

  mkdir -p "$bin_dir"
  # In the same folder, so that the last step only renames.
  tmp=$(mktemp -d "$bin_dir/.$name-install.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' HUP INT TERM

  echo "Checking the signed list of releases"
  raw=https://raw.githubusercontent.com/$repo/HEAD/release
  get "$raw/index.json" "$tmp/index.json"
  get "$raw/index.json.sig" "$tmp/index.json.sig"
  printf '%s\n' "$signers" >"$tmp/signers"
  if ! why=$(ssh-keygen -Y verify -f "$tmp/signers" -I homerun-release -n homerun-index-v1 \
    -s "$tmp/index.json.sig" <"$tmp/index.json" 2>&1); then
    die "the list of releases does not have the owner's signature, so nothing was installed. If a release came out just now, try again in 10 minutes. ssh-keygen says:
$why"
  fi

  # Nothing in the list is read before this line. release/publish.sh writes it, always in
  # this order; a test runs this script on what it writes.
  list=$(tr -d ' \n' <"$tmp/index.json")
  case $list in '{"format":1,'*) ;; *) die "this script is too old for the list of releases. Get it again" ;; esac
  expires=$(printf %s "$list" | sed -n 's/^{"format":1,"number":[0-9]*,"expires":\([0-9]*\)[,}].*/\1/p')
  [ -n "$expires" ] || die "the list of releases cannot be read, so nothing was installed"
  [ "$(date +%s)" -lt "$expires" ] ||
    die "the list of releases has expired, so nothing was installed. Look at this computer's clock: $(date). If it is right, the maintainer has to sign a new list: https://github.com/$repo/issues"
  tag=$(printf %s "$list" | sed -n 's/.*"program":{"version":"[^"]*","tag":"\([A-Za-z0-9._-]*\)".*/\1/p')
  [ -n "$tag" ] || die "the list of releases names no program, so nothing was installed"
  files=$(printf %s "$list" | sed -n 's/.*"'"$platform"'":\({"'"$name"'":{[^}]*},"'"$name"'-root":{[^}]*}}\).*/\1/p')

  echo "Downloading $name $tag"
  for f in "$name" "$name-root"; do
    entry=$(printf %s "$files" | sed -n 's/.*"'"$f"'":{"asset":"\([A-Za-z0-9._-]*\)","size":[0-9]*,"sha256":"\([0-9a-f]\{64\}\)"}.*/\1 \2/p')
    [ -n "$entry" ] || die "the list of releases has no $f for $platform, so nothing was installed"
    get "https://github.com/$repo/releases/download/$tag/${entry% *}" "$tmp/$f"
    sum=$(sha256sum <"$tmp/$f")
    [ "${sum%% *}" = "${entry#* }" ] || die "the download of $f is not what the owner signed, so nothing was installed"
    chmod 755 "$tmp/$f"
  done
  "$tmp/$name" --version >/dev/null || die "the program does not run on this machine, so nothing was installed"

  # The program last: if it is there, all of it is.
  mv -f "$tmp/$name-root" "$bin_dir/$name-root"
  mv -f "$tmp/$name" "$bin_dir/$name"
  echo "Installed $bin_dir/$name"

  run="$name setup"
  case ":$PATH:" in
    *":$bin_dir:"*) ;;
    *)
      case "${SHELL:-}" in
        */zsh) profile=$HOME/.zshrc ;;
        */bash) profile=$HOME/.bashrc ;;
        *) profile=$HOME/.profile ;;
      esac
      line="export PATH=\"$bin_dir:\$PATH\""
      if ! grep -qsF "$line" "$profile"; then
        printf '\n# Added by %s\n%s\n' "$name" "$line" >>"$profile"
        echo "Added $bin_dir to your PATH in $profile; new terminals will find '$name'"
      fi
      # This script cannot change the PATH of the terminal that it runs in.
      run="$name setup

in a new terminal, or here:

  $bin_dir/$name setup"
      ;;
  esac

  case $list in
    *'"manifests":{'*'"arch":"'"$arch"'"'*) ;;
    *)
      printf '\nNo VM image is published for this kind of machine, so it has to build one first:\n\n  https://github.com/%s/blob/main/docs/guide.md#build-the-vm-image\n\nThen run:\n\n  %s\n' "$repo" "$run"
      return
      ;;
  esac

  # The script itself may come through the standard input, so ask the terminal.
  if [ -t 1 ] && (: </dev/tty) 2>/dev/null; then
    printf '\nSet up this machine now? [Y/n] '
    answer=n
    read -r answer </dev/tty || answer=n
    case $answer in
      '' | [Yy]*)
        rm -rf "$tmp"
        echo
        "$bin_dir/$name" setup </dev/tty
        return
        ;;
    esac
  fi
  printf '\nTo set up this machine, run:\n\n  %s\n' "$run"
}

main "$@"
