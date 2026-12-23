#!/bin/bash
# Last step of the build (build/user-data.tmpl runs it from cloud-init on
# Ubuntu's cloud image): leave nothing host- or secret-specific, and leave a
# pristine first boot for the worker seed (cloud-init/user-data.tmpl).
set -euo pipefail
apt-get -y autoremove --purge
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
# The runner gets its config (token) only from the seed.
rm -f /opt/lattice-runner/.env
# Each clone must get its own identity on first boot (cloud-init regenerates
# the SSH host keys; --machine-id leaves machine-id "uninitialized").
rm -f /etc/ssh/ssh_host_*
rm -f /var/lib/dbus/machine-id
# The build seed's network config and any user a cloud image might create:
# the worker seed brings its own.
rm -f /etc/netplan/50-cloud-init.yaml /etc/netplan/00-installer-config.yaml
userdel -r ubuntu 2>/dev/null || true
# NoCloud only, as provision.sh set it; fail if something removed it.
grep -q 'datasource_list: \[ NoCloud, None \]' /etc/cloud/cloud.cfg.d/99-lattice.cfg
cloud-init clean --logs --seed --machine-id
rm -f /root/.bash_history /home/*/.bash_history
journalctl --rotate && journalctl --vacuum-time=1s
# Zero free space so the VHDX compacts (build.ps1 runs Optimize-VHD).
dd if=/dev/zero of=/zero bs=1M 2>/dev/null || true
rm -f /zero
sync
