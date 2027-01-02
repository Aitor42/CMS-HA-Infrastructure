#!/bin/bash
# drbd-watchdog.sh
#
# Automated DRBD Failover Watchdog Daemon.
# Continuously monitors DRBD replication and peer master node health.
# Automatically promotes the local node to Primary and reschedules MariaDB
# when the peer master goes down, with anti-split-brain quorum verification.
#
# Architecture & Split-Brain Prevention:
#   1. Quorum/Gateway check: Never promote if the default gateway is unreachable
#      (prevents failover when local node is isolated from the network).
#   2. Peer ping check: Never promote if the peer host is alive and responding
#      to ICMP (prevents false positives during transient DRBD link flaps).
#   3. Strike threshold: Requires N consecutive failures (default: 3 checks = 15s)
#      before triggering failover to absorb network jitter.
#   4. STONITH fence: the ping checks are only a precondition. Before promoting,
#      the failed peer is powered off at the hypervisor (fence-peer.sh) and the
#      power-off is *confirmed*. Without a confirmed fence the watchdog refuses
#      to promote (unless FENCE_REQUIRED=0), so both nodes can never write the
#      replicated volume.
#   5. Active Primary maintenance: Automatically mounts /mnt/data/mariadb,
#      ensures the Kubernetes drbd-status=primary label is active on the Primary,
#      and ensures MariaDB pod runs on the active storage node.
#   6. Passive Secondary maintenance: Ensures /mnt/data/mariadb is unmounted and
#      drbd-status label is cleared from Secondary nodes.

set -uo pipefail

RESOURCE="cms_data"
MOUNT_POINT="/mnt/data/mariadb"
DRBD_DEVICE="/dev/drbd0"
CHECK_INTERVAL="${CHECK_INTERVAL:-5}"
FAIL_THRESHOLD="${FAIL_THRESHOLD:-3}"
FAILOVER_SCRIPT="/usr/local/bin/drbd-failover.sh"
FENCE_SCRIPT="/usr/local/bin/fence-peer.sh"
FENCE_CONF="/etc/drbd-fence.conf"
# 1: never promote without a confirmed fence (split-brain safe, default).
FENCE_REQUIRED="${FENCE_REQUIRED:-1}"
# shellcheck disable=SC1090
[ -r "$FENCE_CONF" ] && . "$FENCE_CONF"
export KUBECONFIG="${KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"

get_gateway() {
  ip route show default 2>/dev/null | awk '$2 == "via" && !found { print $3; found=1 }'
}

GATEWAY="${GATEWAY:-$(get_gateway)}"
STRIKE_COUNT=0

log() {
  echo "[DRBD-WATCHDOG $(date '+%Y-%m-%d %H:%M:%S')] $*"
}

# Resolve this host's Kubernetes node object. Node names are usually the VM's
# short hostname but may be the FQDN; compare the first label so that
# "internal-master1" never matches "internal-master10". Prints nothing when the
# host is not (yet) registered, and the callers skip label/pod maintenance
# instead of operating on a guessed node name.
local_k8s_node() {
  local short="${HOSTNAME%%.*}"
  kubectl get nodes --request-timeout=3s -o jsonpath='{.items[*].metadata.name}' 2>/dev/null \
    | tr ' ' '\n' \
    | awk -v h="$short" 'NF && !found { n=$0; sub(/\..*/, "", n); if (n == h) { print $0; found=1 } }'
}

# Report whether DRBD_DEVICE is currently mounted at MOUNT_POINT (regardless of
# rw/ro options) so a Secondary can unmount even a read-only error remount.
drbd_is_mounted() {
  local source actual expected
  source=$(findmnt -rn -M "$MOUNT_POINT" -o SOURCE 2>/dev/null | awk 'NR == 1 { print }') || return 1
  [ -n "$source" ] || return 1
  actual=$(readlink -f "$source" 2>/dev/null || echo "$source")
  expected=$(readlink -f "$DRBD_DEVICE" 2>/dev/null || echo "$DRBD_DEVICE")
  [ -n "$expected" ] && [ "$actual" = "$expected" ]
}

# An arbitrary mountpoint (or a bind of a subdirectory) is not our data volume.
# Explicit source/type/options also avoid accepting a read-only error remount.
storage_is_ready() {
  local source fstype options root record actual expected
  [ -b "$DRBD_DEVICE" ] || return 1
  record=$(findmnt -rn -M "$MOUNT_POINT" -o SOURCE,FSTYPE,OPTIONS,FSROOT) || return 1
  [[ "$record" != *$'\n'* ]] || return 1
  read -r source fstype options root <<< "$record"
  actual=$(readlink -f "$source") || return 1
  expected=$(readlink -f "$DRBD_DEVICE") || return 1
  [ -n "$expected" ] && [ "$actual" = "$expected" ] &&
    [ "$fstype" = "ext4" ] && [ "$root" = "/" ] && [[ ",$options," = *,rw,* ]]
}

withdraw_storage() {
  local node label="" pod_node=""
  log "ERROR: withdrawing local storage availability; MariaDB must not use an unverified volume."
  if ! command -v kubectl &>/dev/null || [ ! -f "$KUBECONFIG" ]; then
    log "ERROR: Kubernetes unavailable; cannot withdraw labels or stop MariaDB."
    return
  fi
  node=$(local_k8s_node)
  if [ -z "$node" ]; then
    log "ERROR: cannot resolve local Kubernetes node to withdraw availability."
  else
    label=$(kubectl get node "$node" --request-timeout=3s -o jsonpath='{.metadata.labels.drbd-status}' 2>/dev/null || true)
    pod_node=$(kubectl get pod mariadb-0 -n cms --request-timeout=3s -o jsonpath='{.spec.nodeName}' 2>/dev/null || true)
    kubectl label node "$node" drbd-status- --request-timeout=3s || log "ERROR: failed to remove primary label."
  fi
  # A passive/unknown node must not stop a healthy database on its peer.
  if [ "${1:-}" = "primary" ] || [ "$label" = "primary" ] || { [ -n "$pod_node" ] && [ "$pod_node" = "$node" ]; }; then
    kubectl scale statefulset mariadb -n cms --replicas=0 --request-timeout=3s || log "ERROR: failed to stop MariaDB."
  fi
}

get_peer_ip() {
  local peer="" matched_local=0 local_ips
  local_ips=$(ip -o -4 addr show 2>/dev/null | awk '{split($4, a, "/"); print a[1]}')
  [ -n "$local_ips" ] || { echo ""; return; }
  for ip in $(grep -oP "address \K[0-9.]+" /etc/drbd.d/cms_data.res 2>/dev/null); do
    if grep -Fxq "$ip" <<< "$local_ips"; then
      matched_local=1
    elif [ -z "$peer" ]; then
      peer="$ip"
    fi
  done
  # Only trust the discovered peer once one of the configured DRBD addresses
  # actually belongs to this host; otherwise networking is not up yet and we
  # must not accidentally cache our own IP as PEER_IP.
  if [ "$matched_local" != "1" ]; then
    echo ""
    return
  fi
  # No fallback address: a hardcoded peer would point at the default lab after
  # a topology change, and a wrong peer is worse than no peer. The caller
  # suppresses failover when this returns empty.
  echo "$peer"
}

# Map a peer IP to its libvirt domain name (DRBD "on <fqdn> <name>" blocks).
# Prefers the PEER_DOMAIN written by the deploy phase; falls back to parsing.
get_peer_domain() {
  local peer_ip="$1" dom=""
  if [ -n "${PEER_DOMAIN:-}" ]; then
    echo "$PEER_DOMAIN"
    return
  fi
  dom=$(awk -v ip="$peer_ip" '
    $1 == "on" {
      # `on <fqdn> <short> {` (the deploy template) or `on <name> {`: the
      # libvirt domain is the last token before the opening brace.
      dom = $NF == "{" ? $(NF - 1) : $NF
    }
    $1 == "address" && index($0, ip ":") { print dom; exit }
  ' /etc/drbd.d/cms_data.res 2>/dev/null)
  echo "$dom"
}

log "Starting DRBD Failover Watchdog (Resource: $RESOURCE, Interval: ${CHECK_INTERVAL}s, Threshold: $FAIL_THRESHOLD strikes)"
PEER_IP=$(get_peer_ip)
log "Discovered Peer Master IP: $PEER_IP, Default Gateway: $GATEWAY"

while true; do
  # 1. Ensure DRBD module and resource are loaded
  drbdadm up "$RESOURCE" 2>/dev/null || true

  # 2. Query local/peer role and connection state
  ROLE_PAIR=$(drbdadm role "$RESOURCE" 2>/dev/null || echo "Unknown/Unknown")
  LOCAL_ROLE="${ROLE_PAIR%%/*}"
  PEER_ROLE="Unknown"
  if [[ "$ROLE_PAIR" == */* ]]; then
    PEER_ROLE="${ROLE_PAIR#*/}"
  fi
  CSTATE=$(drbdadm cstate "$RESOURCE" 2>/dev/null || echo "Unknown")

  # ──────────────────────────────────────────────────────────────────────────
  # CASE 1: Local node is PRIMARY
  # ──────────────────────────────────────────────────────────────────────────
  if [ "$LOCAL_ROLE" = "Primary" ]; then
    STRIKE_COUNT=0

    # Split-brain guard: if DRBD disconnected due to dual-primary (StandAlone)
    # or both peers report Primary, refuse automatic mounting, labeling, or pod
    # force-deletion so two watchdogs cannot ping-pong MariaDB across divergent
    # filesystems.
    if [ "$CSTATE" = "StandAlone" ] || [ "$PEER_ROLE" = "Primary" ]; then
      log "CRITICAL: DRBD split-brain detected (role=$ROLE_PAIR, cstate=$CSTATE); halting automatic reconciliation until resolved."
      sleep "$CHECK_INTERVAL"
      continue
    fi

    if ! storage_is_ready; then
      # Withdraw first, including stale labels left by an earlier successful
      # iteration. Never stack DRBD over an unexpected existing mount.
      withdraw_storage primary
      if ! mountpoint -q "$MOUNT_POINT" && [ -b "$DRBD_DEVICE" ]; then
        log "Primary storage not mounted. Mounting $DRBD_DEVICE at $MOUNT_POINT..."
        if ! { mkdir -p "$MOUNT_POINT" && mount -t ext4 -o rw "$DRBD_DEVICE" "$MOUNT_POINT"; }; then
          log "ERROR: DRBD mount failed."
        fi
      fi
      if ! storage_is_ready; then
        log "ERROR: expected writable DRBD filesystem is not mounted; refusing primary label and DB scale-up."
        sleep "$CHECK_INTERVAL"
        continue
      fi
    fi

    # Ensure Kubernetes label and pod placement are consistent
    if command -v kubectl &>/dev/null && [ -f "$KUBECONFIG" ] && kubectl get nodes --request-timeout=3s &>/dev/null; then
      LOCAL_NODE=$(local_k8s_node)
      if [ -z "$LOCAL_NODE" ]; then
        log "WARNING: $(hostname) is not registered as a Kubernetes node yet; skipping label and pod maintenance."
      else
        CURRENT_LABEL=$(kubectl get node "$LOCAL_NODE" --request-timeout=3s -o jsonpath='{.metadata.labels.drbd-status}' 2>/dev/null || true)
        if [ "$CURRENT_LABEL" != "primary" ]; then
          log "Applying missing drbd-status=primary label to $LOCAL_NODE in Kubernetes..."
          kubectl label node "$LOCAL_NODE" drbd-status=primary --overwrite --request-timeout=3s 2>/dev/null || true
        fi

        # A demote scales the StatefulSet to zero; make sure a node that is
        # Primary again (boot, manual promotion, or a previous failed failover)
        # brings the database back instead of leaving it scaled down.
        kubectl scale statefulset mariadb -n cms --replicas=1 --request-timeout=3s 2>/dev/null || true

        # Verify MariaDB pod is scheduled on this node
        CURRENT_POD_NODE=$(kubectl get pod mariadb-0 -n cms --request-timeout=3s -o jsonpath='{.spec.nodeName}' 2>/dev/null || true)
        if [ -n "$CURRENT_POD_NODE" ] && [ "$CURRENT_POD_NODE" != "$LOCAL_NODE" ]; then
          # A graceful delete is not enough: the pod object stays in Terminating
          # while its old node is unreachable, and the StatefulSet cannot create
          # the replacement until the object is gone. The peer was fenced off
          # before this node was promoted, so a forced delete cannot split the
          # volume and is what actually moves the database here.
          log "MariaDB pod scheduled on non-primary node ($CURRENT_POD_NODE). Force-deleting it so it can reschedule to $LOCAL_NODE..."
          kubectl delete pod mariadb-0 -n cms --force --grace-period=0 --request-timeout=3s 2>/dev/null || true
        fi
      fi
    fi

    sleep "$CHECK_INTERVAL"
    continue
  fi

  # ──────────────────────────────────────────────────────────────────────────
  # CASE 2: Local node is SECONDARY
  # ──────────────────────────────────────────────────────────────────────────
  if [ "$LOCAL_ROLE" = "Secondary" ]; then
    # Secondary cleanup: Ensure storage is NOT mounted locally (including ro)
    if storage_is_ready || drbd_is_mounted; then
      log "Secondary node has volume mounted. Unmounting $MOUNT_POINT..."
      umount "$MOUNT_POINT" 2>/dev/null || true
    fi

    # Secondary cleanup: Ensure primary label is removed in Kubernetes
    if command -v kubectl &>/dev/null && [ -f "$KUBECONFIG" ] && kubectl get nodes --request-timeout=3s &>/dev/null; then
      LOCAL_NODE=$(local_k8s_node)
      if [ -n "$LOCAL_NODE" ]; then
        CURRENT_LABEL=$(kubectl get node "$LOCAL_NODE" --request-timeout=3s -o jsonpath='{.metadata.labels.drbd-status}' 2>/dev/null || true)
        if [ "$CURRENT_LABEL" = "primary" ]; then
          log "Local node is Secondary but has primary label in Kubernetes. Removing label..."
          kubectl label node "$LOCAL_NODE" drbd-status- --request-timeout=3s 2>/dev/null || true
        fi
      fi
    fi

    # If connection state is healthy, reset counter and continue
    case "$CSTATE" in
      Connected|SyncSource|SyncTarget|Established|VerifyS|VerifyT)
        if [ $STRIKE_COUNT -gt 0 ]; then
          log "DRBD connection recovered to healthy state ($CSTATE). Resetting strike counter."
        fi
        STRIKE_COUNT=0
        sleep "$CHECK_INTERVAL"
        continue
        ;;
    esac

    # Never auto-promote a StandAlone Secondary: StandAlone means a prior
    # split-brain or manual disconnect left this disk diverged from the peer.
    if [ "$CSTATE" = "StandAlone" ]; then
      log "CRITICAL: DRBD Secondary is StandAlone (diverged/split-brain state); refusing automatic failover until manually reconciled."
      STRIKE_COUNT=0
      sleep "$CHECK_INTERVAL"
      continue
    fi

    # CSTATE is disconnected (Connecting, WFConnection, Unconnected, etc.)
    # Perform Anti-Split-Brain Quorum Verification:

    # Quorum Check 1: Can we reach the default gateway?
    if [ -z "$GATEWAY" ]; then
      GATEWAY=$(get_gateway)
    fi
    if [ -z "$GATEWAY" ] || ! ping -c 1 -W 2 "$GATEWAY" &>/dev/null; then
      log "WARNING: DRBD disconnected ($CSTATE), but gateway ${GATEWAY:-<unset>} is unreachable. Local node is network-isolated; suppressing failover to prevent split-brain."
      STRIKE_COUNT=0
      sleep "$CHECK_INTERVAL"
      continue
    fi

    # Quorum Check 2: Can we reach the peer master?
    if [ -z "$PEER_IP" ]; then
      PEER_IP=$(get_peer_ip)
    fi

    # Without a peer address we can neither distinguish a dead peer from a
    # network problem nor name the domain to fence. Suppress failover rather
    # than promote blindly.
    if [ -z "$PEER_IP" ]; then
      log "ERROR: cannot determine the peer IP from /etc/drbd.d/cms_data.res; suppressing failover."
      STRIKE_COUNT=0
      sleep "$CHECK_INTERVAL"
      continue
    fi

    if ping -c 1 -W 2 "$PEER_IP" &>/dev/null; then
      # Peer host is responsive to ICMP.
      # The peer machine is not dead; DRBD might be restarting or syncing.
      if [ $STRIKE_COUNT -gt 0 ]; then
        log "Peer $PEER_IP is reachable via ICMP. DRBD cstate is $CSTATE. Resetting strike counter."
      fi
      STRIKE_COUNT=0
      sleep "$CHECK_INTERVAL"
      continue
    fi

    # Peer is UNREACHABLE and Gateway is REACHABLE -> Primary is down!
    STRIKE_COUNT=$((STRIKE_COUNT + 1))
    log "ALERT: Peer $PEER_IP unreachable! DRBD cstate: $CSTATE. Strike $STRIKE_COUNT of $FAIL_THRESHOLD"

    if [ $STRIKE_COUNT -ge $FAIL_THRESHOLD ]; then
      log "CRITICAL: Peer $PEER_IP unreachable after $STRIKE_COUNT consecutive checks. Fencing before any promotion."

      FENCE_TARGET_DOMAIN=$(get_peer_domain "$PEER_IP")
      FENCED=0
      if [ -x "$FENCE_SCRIPT" ] && [ -n "$FENCE_TARGET_DOMAIN" ]; then
        if "$FENCE_SCRIPT" "$FENCE_TARGET_DOMAIN"; then
          FENCED=1
        else
          log "ERROR: Fencing '$FENCE_TARGET_DOMAIN' failed (exit $?)."
        fi
      else
        log "ERROR: fence script '$FENCE_SCRIPT' missing or peer domain unknown."
      fi

      if [ "$FENCED" = "1" ]; then
        log "Fence confirmed for $FENCE_TARGET_DOMAIN. Executing automatic failover promotion."
        if [ -x "$FAILOVER_SCRIPT" ]; then
          "$FAILOVER_SCRIPT" promote || log "ERROR: Failover promotion script exited with error $?"
        else
          log "ERROR: Failover script $FAILOVER_SCRIPT not found or not executable!"
        fi
        NEW_ROLE=$(drbdadm role "$RESOURCE" 2>/dev/null | cut -d'/' -f1 || echo "Unknown")
        log "Failover promotion execution finished. New local role: $NEW_ROLE"
      elif [ "$FENCE_REQUIRED" != "0" ]; then
        log "CRITICAL: refusing to promote without a confirmed fence (FENCE_REQUIRED=$FENCE_REQUIRED; split-brain risk). Peer $PEER_IP stays unreachable."
      else
        log "WARNING: FENCE_REQUIRED=0. Promoting WITHOUT fencing (best-effort; split-brain is possible)."
        if [ -x "$FAILOVER_SCRIPT" ]; then
          "$FAILOVER_SCRIPT" promote || log "ERROR: Failover promotion script exited with error $?"
        fi
      fi
      STRIKE_COUNT=0
    fi

    sleep "$CHECK_INTERVAL"
    continue
  fi

  # ──────────────────────────────────────────────────────────────────────────
  # CASE 3: Role is unknown or uninitialized
  # ──────────────────────────────────────────────────────────────────────────
  withdraw_storage
  log "DRBD resource in unexpected state: role=$LOCAL_ROLE, cstate=$CSTATE. Attempting drbdadm up..."
  drbdadm up "$RESOURCE" 2>/dev/null || true
  sleep "$CHECK_INTERVAL"
done
