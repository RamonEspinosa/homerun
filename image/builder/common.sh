# Shared by the build scripts. Runs as root inside the build VM.
write_apt_sources() { # <root> <arch>
  rm -f "$1"/etc/apt/sources.list "$1"/etc/apt/sources.list.d/*
  cat > "$1/etc/apt/sources.list.d/ubuntu.sources" <<S
Types: deb
URIs: https://snapshot.ubuntu.com/ubuntu/$UBUNTU_SNAPSHOT/
Suites: $UBUNTU_SUITE $UBUNTU_SUITE-updates $UBUNTU_SUITE-security
Components: main universe
Architectures: $2
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
S
  # Bootstrap certificates from the host. Packages are still checked against
  # Ubuntu's signing key, and ca-certificates replaces this file.
  mkdir -p "$1/etc/ssl/certs"
  [ -s "$1/etc/ssl/certs/ca-certificates.crt" ] || cp /input/ca-certificates.crt "$1/etc/ssl/certs/"
  cat > "$1/etc/apt/apt.conf.d/90build" <<S
Acquire::Retries "5";
Acquire::https::CAInfo "/etc/ssl/certs/ca-certificates.crt";
APT::Install-Recommends "false";
APT::Sandbox::User "root";
Dpkg::Use-Pty "false";
S
}
