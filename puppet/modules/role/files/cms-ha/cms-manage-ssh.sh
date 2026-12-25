#!/bin/sh
# Manage the systemd SSH listener on Ubuntu 24.04, where ssh.socket is the
# default listener and ssh.service may be inactive between connections.
# Usage: cms-manage-ssh.sh ready|check|reload
set -eu

action="${1:-}"
case "$action" in
  check)
    if /bin/systemctl is-active --quiet ssh.socket &&
       /bin/systemctl is-enabled --quiet ssh.socket; then
      exit 0
    fi
    if /bin/systemctl is-active --quiet ssh.service &&
       /bin/systemctl is-enabled --quiet ssh.service; then
      exit 0
    fi
    exit 1
    ;;
  ready)
    if /bin/systemctl is-active --quiet ssh.service &&
       ! /bin/systemctl is-active --quiet ssh.socket; then
      /bin/systemctl enable ssh.service
    elif /bin/systemctl cat ssh.socket >/dev/null 2>&1; then
      /bin/systemctl enable --now ssh.socket
    else
      /bin/systemctl enable --now ssh.service
    fi
    ;;
  reload)
    /usr/bin/install -d -m 0755 /run/sshd
    /usr/sbin/sshd -t
    if /bin/systemctl is-active --quiet ssh.service; then
      /bin/systemctl reload ssh.service
    fi
    ;;
  *)
    echo "usage: $0 ready|check|reload" >&2
    exit 64
    ;;
esac
