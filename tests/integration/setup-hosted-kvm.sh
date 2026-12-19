#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# tests/integration/setup-hosted-kvm.sh — prepare a GitHub-hosted Ubuntu 24.04
# runner for nested KVM/libvirt integration tests.
#
# Disables third-party APT sources that frequently stall or fail on hosted
# runners, installs the QEMU/KVM/libvirt stack + cpu-checker in a single
# apt-get install call, configures device/storage/socket ACLs for the runner
# user, starts libvirt + default network + sshd, and logs verification output.
# ---------------------------------------------------------------------------
set -euo pipefail
set -x

# The runner image ships third-party APT sources (Microsoft, Azure CLI,
# Docker...) that periodically stop refreshing. A 403 or an unsigned InRelease
# there aborts `apt-get update`; a stalled host can hold it for many minutes.
# Nothing in this step comes from those sources, so disable them up front and
# keep only the Ubuntu archive.
for src in /etc/apt/sources.list /etc/apt/sources.list.d/*; do
  [ -f "$src" ] || continue
  if grep -qiE 'packages\.microsoft\.com|packages\.azure\.com|download\.docker\.com|packages\.cloud\.google\.com|apt\.releases\.hashicorp\.com' "$src"; then
    echo "::warning::disabling $src (third-party source not needed by this job)"
    sudo sed -i -E 's/^[^#[:space:]]/#&/' "$src"
  fi
done

# apt's own timeouts are generous. Bound every call so a slow mirror fails the
# step in minutes instead of holding the runner for hours.
APT_OPTS=(-o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 -o Acquire::Retries=1)
APT_ERR="$(mktemp)"
trap 'rm -f "$APT_ERR"' EXIT

updated=0
for attempt in 1 2 3; do
  if sudo timeout 180 apt-get "${APT_OPTS[@]}" update -qq 2>"$APT_ERR"; then
    updated=1
    break
  fi
  echo "::warning::apt-get update failed (attempt $attempt)"
  cat "$APT_ERR"
  hosts=$(grep -hoE 'https?://[^/ ]+' "$APT_ERR" \
    | sed -E 's|https?://||' | sort -u || true)
  if [ -z "$hosts" ]; then
    break
  fi
  for host in $hosts; do
    (sudo grep -rlsF "$host" /etc/apt/sources.list /etc/apt/sources.list.d 2>/dev/null || true) |
      while IFS= read -r src; do
        echo "::warning::disabling $src: $host cannot be reached"
        sudo sed -i -E 's/^[^#[:space:]]/#&/' "$src"
      done
  done
done
if [ "$updated" -ne 1 ]; then
  echo "::error::apt-get update failed and no unreachable third-party source could be disabled"
  exit 1
fi

# `qemu-system-x86` is the real package on both 24.04 and 26.04; `qemu-kvm` is
# only a transitional alias and is absent from 26.04. Ubuntu's libvirt modular
# daemons pull in the rest of the stack.
sudo DEBIAN_FRONTEND=noninteractive timeout 900 \
  apt-get "${APT_OPTS[@]}" install -y -qq \
  qemu-system-x86 qemu-utils libvirt-daemon-system libvirt-clients \
  virtinst xorriso dnsmasq-base bridge-utils openssh-server \
  python3-yaml acl cpu-checker >/dev/null

# /dev/kvm is present but owned root:kvm with mode 0660. Grant the runner an
# ACL instead of making the device world-writable.
echo 'KERNEL=="kvm", GROUP="kvm", MODE="0660", OPTIONS+="static_node=kvm"' \
  | sudo tee /etc/udev/rules.d/99-kvm4all.rules
sudo udevadm control --reload-rules
sudo udevadm trigger --name-match=kvm
if ! sudo setfacl -m u:"$USER":rw /dev/kvm; then
  echo "::warning::/dev/kvm does not support ACLs; restricting it to the runner user"
  sudo chown "$USER":root /dev/kvm
  sudo chmod 0600 /dev/kvm
fi

# libvirt must be able to traverse the home directory to reach
# ${HOME}/vm_storage, where the lab keeps its disk images. Grant the qemu
# account traverse/read only on that path instead of opening the whole home
# directory to every local user.
QEMU_USER=$(sudo awk -F= '/^[[:space:]]*user[[:space:]]*=/{gsub(/[" ]/,"",$2); print $2; exit}' \
  /etc/libvirt/qemu.conf 2>/dev/null || true)
QEMU_USER=${QEMU_USER:-libvirt-qemu}
mkdir -p "$HOME/vm_storage"
if id "$QEMU_USER" >/dev/null 2>&1; then
  if ! sudo setfacl -m u:"$QEMU_USER":x "$HOME" \
    || ! sudo setfacl -m u:"$QEMU_USER":rx "$HOME/vm_storage"; then
    echo "::warning::ACLs unsupported on $HOME; granting traverse only"
    chmod o+x "$HOME"
    chmod o+rx "$HOME/vm_storage"
  fi
else
  echo "::error::qemu user $QEMU_USER not found; cannot grant disk access safely"
  exit 1
fi

# Ubuntu ships AppArmor enabled; its libvirt profile is the classic source of
# "qemu: could not open disk image" for disks outside /var/lib/libvirt. This is
# a disposable CI sandbox, so drop it.
sudo systemctl stop apparmor 2>/dev/null || true

# Start libvirt and make its socket reachable by the runner user, who is not in
# the `libvirt` group for the current session.
for u in virtproxyd.socket virtqemud.socket virtnetworkd.socket \
         virtstoraged.socket virtnodedevd.socket virtinterfaced.socket \
         virtsecretd.socket virtlogd.socket; do
  sudo systemctl start "$u" 2>/dev/null || true
done
sudo systemctl start libvirtd 2>/dev/null || true
for _ in $(seq 30); do
  [ -S /var/run/libvirt/libvirt-sock ] && break
  sleep 1
done
if ! sudo setfacl -m u:"$USER":rw /var/run/libvirt/libvirt-sock; then
  echo "::warning::libvirt socket does not support ACLs; scoping it to the runner group"
  sudo chgrp "$USER" /var/run/libvirt/libvirt-sock
  sudo chmod 0660 /var/run/libvirt/libvirt-sock
fi
sudo setfacl -m u:"$USER":rw /var/run/libvirt/libvirt-sock-ro 2>/dev/null || true

# The router uses libvirt's NAT network as its WAN uplink; the lab's own
# virbr-int / virbr-main networks are created by `phase init-vms`.
sudo virsh net-start default 2>/dev/null || true
sudo virsh net-autostart default 2>/dev/null || true

# sshd must listen on the future bridge address (.254) because the DRBD fence
# command powers off the failed peer over SSH+virsh.
sudo systemctl start ssh 2>/dev/null || sudo systemctl start sshd 2>/dev/null || true

echo "==== libvirt ==="
virsh version
virsh net-list --all
echo "==== kvm ===="
sudo kvm-ok
echo "==== device/socket ACLs ===="
getfacl -p /dev/kvm 2>/dev/null | sed -n '1,8p' || true
getfacl -p /var/run/libvirt/libvirt-sock 2>/dev/null | sed -n '1,8p' || true
echo "==== listeners ===="
ss -ltn | grep -E ':(22|16509)\b' || true
