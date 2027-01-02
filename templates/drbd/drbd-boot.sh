#!/bin/bash
# drbd-boot.sh
#
# Boot-time role resolution for the replicated cms_data volume.
#
# A node that boots may still carry "Primary" in its DRBD metadata: a power
# cut, a hypervisor crash or the fence action never gave it the chance to
# demote itself. Even when DRBD comes up as Secondary (the default on boot),
# promoting while the peer link is still handshaking (WFConnection/Connecting)
# would create an active-active split brain if the peer took over while this
# node was down.
#
# Wait for the peer handshake to settle before deciding:
#   - A stale local Primary stands down on StandAlone and reconnects so the
#     peer streams its state over this disk (after-sb-1pri discard-secondary).
#   - PROMOTE=1 (internal-master1) promotes only when connected to the peer and
#     the peer reports Secondary. If the peer is unreachable or StandAlone,
#     promotion is left to drbd-watchdog.sh, which fences the peer first.
#   - PROMOTE=0 (internal-master2) only resolves a stale local Primary.

set -uo pipefail

RESOURCE="${DRBD_RESOURCE:-cms_data}"
PROMOTE="${PROMOTE:-0}"
# A reachable peer answers the DRBD handshake within a couple of seconds; wait
# up to ROLE_TIMEOUT so a rebooted master1 observes an active master2 Primary
# instead of racing the handshake.
DEADLINE=$((SECONDS + ${ROLE_TIMEOUT:-30}))

log() { echo "[drbd-boot] $*"; }

is_connected_cstate() {
  case "${1:-}" in
    Established|Connected|SyncSource|SyncTarget|VerifyS|VerifyT) return 0 ;;
    *) return 1 ;;
  esac
}

read_roles() {
  local pair status
  pair=$(drbdadm role "$RESOURCE" 2>/dev/null || true)
  role="${pair%%/*}"
  if [[ "$pair" == */* ]]; then
    peer_role="${pair#*/}"
  else
    status=$(drbdadm status "$RESOURCE" 2>/dev/null || true)
    peer_role=$(awk '/^[[:space:]]+[^[:space:]]+[[:space:]]+role:/ { sub(/^.*role:/, ""); sub(/[[:space:]].*$/, ""); print; exit }' <<< "$status")
    [ -n "$peer_role" ] || peer_role="Unknown"
  fi
}

drbdadm up all 2>/dev/null || true

STAND_DOWN=0
role=""
peer_role="Unknown"
cstate=""

while [ "$SECONDS" -lt "$DEADLINE" ]; do
  read_roles
  cstate=$(drbdadm cstate "$RESOURCE" 2>/dev/null || true)

  if [ "$role" = "Primary" ]; then
    if is_connected_cstate "$cstate"; then
      # Connected single writer; nothing to stand down.
      break
    fi
    if [ "$cstate" = "StandAlone" ]; then
      log "both nodes report Primary (cstate=$cstate); standing down so the peer can resync this disk"
      drbdadm secondary "$RESOURCE" 2>/dev/null \
        || drbdadm secondary --force "$RESOURCE" 2>/dev/null \
        || log "could not demote $RESOURCE"
      drbdadm connect "$RESOURCE" 2>/dev/null || true
      STAND_DOWN=1
      break
    fi
  else
    # Passive masters do not promote on boot; once Secondary there is nothing
    # else to resolve here.
    if [ "$PROMOTE" != "1" ]; then
      break
    fi
    # Active-boot master: wait for the handshake to settle so we see whether
    # the peer already took over Primary while we were down.
    if is_connected_cstate "$cstate" || [ "$cstate" = "StandAlone" ]; then
      break
    fi
  fi
  sleep 2
done

if [ "$STAND_DOWN" = "1" ]; then
  # Let the reconnect finish before evaluating promotion below: a promote that
  # races the handshake could win again and recreate the double writer.
  RECONNECT_DEADLINE=$((SECONDS + 30))
  while [ "$SECONDS" -lt "$RECONNECT_DEADLINE" ]; do
    cstate=$(drbdadm cstate "$RESOURCE" 2>/dev/null || true)
    if is_connected_cstate "$cstate"; then
      break
    fi
    sleep 2
  done
fi

if [ "$PROMOTE" = "1" ]; then
  read_roles
  cstate=$(drbdadm cstate "$RESOURCE" 2>/dev/null || true)
  if [ "$role" = "Primary" ]; then
    log "already Primary (cstate=$cstate)"
  elif is_connected_cstate "$cstate" && [ "$peer_role" = "Secondary" ]; then
    log "peer is connected and Secondary (cstate=$cstate); promoting $RESOURCE to Primary"
    drbdadm primary "$RESOURCE" 2>/dev/null || true
  elif [ "$peer_role" = "Primary" ]; then
    log "peer is already Primary (cstate=$cstate); staying Secondary"
  else
    log "refusing to promote while disconnected or unsettled (cstate=$cstate, peer_role=$peer_role); leaving failover to watchdog"
  fi
fi

drbdadm status "$RESOURCE" 2>/dev/null || true
exit 0
