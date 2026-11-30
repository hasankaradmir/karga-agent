#!/bin/sh
# Installs a karga-agent build (Linux) into $KARGA_BIN_DIR (default /usr/local/bin) after
# checking it against the build's checksums.txt, and runs it as a systemd service.
#
#   KARGA_BIN_DIR       where to put the binary
#   KARGA_DOWNLOAD_URL  where the archives and checksums.txt are (required: file://<repo>/dist after
#                       `make dist`, or a URL serving that directory)
#   KARGA_SYSTEMD=0     install the binary only, without the service
#
# The karga CLI is installed separately: https://github.com/hasankaradmir/karga-cli
set -eu

bin_dir=${KARGA_BIN_DIR:-/usr/local/bin}

os=$(uname -s | tr '[:upper:]' '[:lower:]')
[ "$os" = linux ] || { echo "karga-agent runs on Linux only" >&2; exit 1; }
arch=$(uname -m)
case $arch in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported architecture: $arch" >&2; exit 1 ;; esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

url=${KARGA_DOWNLOAD_URL:?set KARGA_DOWNLOAD_URL to the directory make dist wrote (file://<repo>/dist)}
archive="karga-agent_${os}_${arch}.tar.gz"

for f in "$archive" checksums.txt; do
  curl -fsSL -o "$tmp/$f" "$url/$f"
done
want=$(grep " $archive\$" "$tmp/checksums.txt" | cut -d' ' -f1)
got=$(sha256sum "$tmp/$archive" | cut -d' ' -f1)
[ -n "$want" ] && [ "$want" = "$got" ] || { echo "checksum mismatch for $archive" >&2; exit 1; }

as_root() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi; }

tar -xzf "$tmp/$archive" -C "$tmp"
changed=1
if [ -f "$bin_dir/karga-agent" ] && [ "$(sha256sum "$bin_dir/karga-agent" | cut -d' ' -f1)" = "$(sha256sum "$tmp/karga-agent" | cut -d' ' -f1)" ]; then
  changed=0
fi
# The service runs the binary as karga in the docker group: it is root's (0755), or whoever can
# write it runs anything as root. It goes in under a temporary name next to it and is renamed, so
# nothing ever runs half a file.
if [ "${KARGA_SYSTEMD:-1}" = 1 ] || [ ! -w "$bin_dir" ]; then
  as_root install -o root -g root -m 0755 "$tmp/karga-agent" "$bin_dir/.karga-agent.new"
  as_root mv -f "$bin_dir/.karga-agent.new" "$bin_dir/karga-agent"
else
  install -m 0755 "$tmp/karga-agent" "$bin_dir/.karga-agent.new"
  mv -f "$bin_dir/.karga-agent.new" "$bin_dir/karga-agent"
fi
echo "karga-agent installed to $bin_dir/karga-agent"

# The service: a karga system user in the docker group owns /var/lib/karga; members of the karga
# group may use the CLI.
if [ "${KARGA_SYSTEMD:-1}" = 1 ]; then
  getent group docker >/dev/null || { echo "no docker group: install Docker first" >&2; exit 1; }
  getent group karga >/dev/null || as_root groupadd --system karga
  if id karga >/dev/null 2>&1; then
    as_root usermod -aG docker karga
  else
    as_root useradd --system --gid karga --groups docker --home-dir /var/lib/karga --shell /usr/sbin/nologin karga
  fi
  # karga-agent was called karga-server: its unit goes (same state and socket), and so does its binary.
  if [ -f /etc/systemd/system/karga-server.service ]; then
    as_root systemctl disable --now karga-server || true
    as_root rm -f /etc/systemd/system/karga-server.service "$bin_dir/karga-server"
    changed=1
  fi
  sed "s#/usr/local/bin/karga-agent#$bin_dir/karga-agent#" "$tmp/deploy/systemd/karga-agent.service" > "$tmp/karga-agent.service"
  cmp -s "$tmp/karga-agent.service" /etc/systemd/system/karga-agent.service || changed=1
  as_root install -m 0644 "$tmp/karga-agent.service" /etc/systemd/system/karga-agent.service
  as_root systemctl daemon-reload
  if systemctl is-active --quiet karga-agent; then
    # Restarting waits for running operations (up to 5 minutes); only do it for a new binary or unit.
    [ "$changed" = 0 ] || as_root systemctl restart karga-agent
    as_root systemctl enable karga-agent
  else
    as_root systemctl enable --now karga-agent
  fi
  echo "karga-agent is running; add users to the karga group to use karga: sudo usermod -aG karga \$USER"
fi
