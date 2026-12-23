#!/bin/bash
# Bakes a Lattice worker on Ubuntu's cloud image (run as root by build.sh,
# from build/user-data.tmpl; nothing here assumes a build user or SSH): Docker, lattice-runner (installed, NOT enrolled),
# Hyper-V guest services (KVP reports the guest IP to the host), cloud-init
# with the NoCloud datasource only, serial console on ttyS0, growpart.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
# cloud-init's runcmd gives no HOME, and Go derives GOPATH, GOMODCACHE and
# GOCACHE from it ("module cache not found" on the first cloud-image build).
# These are the paths the build step removes afterwards.
export HOME=/root GOPATH=/root/go GOMODCACHE=/root/go/pkg/mod GOCACHE=/root/.cache/go-build
RUNNER_REPO="aidenappl/lattice-runner"

apt-get update
apt-get -y full-upgrade
apt-get install -y --no-install-recommends \
  linux-tools-virtual linux-cloud-tools-virtual \
  cloud-init cloud-guest-utils cloud-initramfs-growroot \
  ca-certificates curl git
# linux-cloud-tools-* provides hv-kvp-daemon on Ubuntu (hyperv-daemons is the
# Debian name and does not exist on 24.04): the host reads the guest IP from KVP.
systemctl enable hv-kvp-daemon.service || true

# Docker from Docker's own repo (the runner talks to /var/run/docker.sock).
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
  > /etc/apt/sources.list.d/docker.list
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
systemctl enable docker containerd

# Resolve the runner tag the way lattice-api install/runner.sh does: git
# ls-remote, never the GitHub REST API (60 requests/h unauthenticated).
ref="${RUNNER_REF:-latest}"
if [ "$ref" = latest ]; then
  ref=$(git ls-remote --tags --refs "https://github.com/${RUNNER_REPO}.git" 'v*' \
    | awk -F/ '{print $3}' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1)
  [ -n "$ref" ] || { echo "could not resolve the latest lattice-runner tag" >&2; exit 1; }
fi
build=$(mktemp -d)
git clone --depth=1 --branch "$ref" "https://github.com/${RUNNER_REPO}.git" "$build/src"

# Install exactly the Go the runner's go.mod asks for, so the build never
# depends on GOTOOLCHAIN auto-download. Go stays installed: the runner's
# update.sh rebuilds from source.
GO_VERSION=$(awk '$1 == "toolchain" {sub(/^go/, "", $2); print $2; exit}' "$build/src/go.mod")
[ -n "$GO_VERSION" ] || GO_VERSION=$(awk '$1 == "go" {print $2; exit}' "$build/src/go.mod")
echo "$GO_VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || { echo "go.mod has no full Go version: $GO_VERSION" >&2; exit 1; }
curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tgz
rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz
echo 'export PATH=/usr/local/go/bin:$PATH' > /etc/profile.d/go.sh
export PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local

mkdir -p /opt/lattice-runner
(cd "$build/src" && CGO_ENABLED=0 go build -ldflags="-w -s -X main.Version=${ref}" -o /opt/lattice-runner/lattice-runner .)
rm -rf "$build" /root/go/pkg/mod /root/.cache/go-build
chmod 0755 /opt/lattice-runner/lattice-runner

# Same unit as lattice-runner cmd/setup.go serviceTemplate. Installed but not
# enabled: the seed writes /opt/lattice-runner/.env and enables it.
cat > /etc/systemd/system/lattice-runner.service <<'UNIT'
[Unit]
Description=Lattice Runner
After=network.target docker.service
Wants=docker.service
PartOf=docker.service

[Service]
Type=simple
WorkingDirectory=/opt/lattice-runner
EnvironmentFile=/opt/lattice-runner/.env
ExecStart=/opt/lattice-runner/lattice-runner
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload

# cloud-init: NoCloud only (the CIDATA ISO), no network metadata probes,
# which is what keeps first boot fast. 99- so it wins over the cloud image's
# own 90_dpkg.cfg datasource list.
cat > /etc/cloud/cloud.cfg.d/99-lattice.cfg <<'CFG'
datasource_list: [ NoCloud, None ]
datasource:
  NoCloud:
    fs_label: cidata
growpart:
  mode: auto
  devices: ["/"]
resize_rootfs: true
CFG
rm -f /etc/cloud/cloud.cfg.d/99-installer.cfg /etc/cloud/cloud.cfg.d/subiquity-disable-cloudinit-networking.cfg \
      /etc/cloud/ds-identify.cfg /etc/netplan/00-installer-config.yaml /etc/netplan/50-cloud-init.yaml

# Serial console on ttyS0 (COM1 → the host's named pipe → vm_console).
sed -i 's/^GRUB_CMDLINE_LINUX_DEFAULT=.*/GRUB_CMDLINE_LINUX_DEFAULT="console=tty0 console=ttyS0,115200n8"/' /etc/default/grub
sed -i 's/^#\?GRUB_TIMEOUT=.*/GRUB_TIMEOUT=1/' /etc/default/grub
grep -q '^GRUB_TERMINAL=' /etc/default/grub || echo 'GRUB_TERMINAL="console serial"' >> /etc/default/grub
grep -q '^GRUB_SERIAL_COMMAND=' /etc/default/grub || echo 'GRUB_SERIAL_COMMAND="serial --speed=115200"' >> /etc/default/grub
update-grub
systemctl enable serial-getty@ttyS0.service

# Boot-time trimming for the ~60 s first-boot budget.
systemctl disable --now snapd.service snapd.socket snapd.seeded.service 2>/dev/null || true
systemctl mask systemd-networkd-wait-online.service
systemctl disable apt-daily.timer apt-daily-upgrade.timer motd-news.timer 2>/dev/null || true

cat > /etc/lattice-image <<META
name=ubuntu-2404
version=${IMAGE_VERSION:-unknown}
runner=${ref}
built_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
META
