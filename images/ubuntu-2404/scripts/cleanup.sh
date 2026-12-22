#!/bin/bash
# Leaves nothing host- or secret-specific in the image.
set -euo pipefail
apt-get -y autoremove --purge
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
# The runner gets its config (token) only from the seed.
rm -f /opt/lattice-runner/.env
# Each clone must get its own identity on first boot.
rm -f /etc/ssh/ssh_host_*
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
cloud-init clean --logs --seed
# The build user: no password, no sudo, removed on first boot by cloud-init
# (the seed creates the real admin user).
rm -f /etc/sudoers.d/packer
passwd -l packer
mkdir -p /var/lib/cloud/scripts/per-once
printf '#!/bin/sh\nuserdel -r packer || true\n' > /var/lib/cloud/scripts/per-once/00-remove-packer.sh
chmod 0755 /var/lib/cloud/scripts/per-once/00-remove-packer.sh
rm -f /root/.bash_history /home/*/.bash_history
journalctl --rotate && journalctl --vacuum-time=1s
# Zero free space so the VHDX compacts.
dd if=/dev/zero of=/zero bs=1M 2>/dev/null || true
rm -f /zero
sync
