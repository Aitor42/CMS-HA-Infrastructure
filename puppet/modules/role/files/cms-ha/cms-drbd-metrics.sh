#!/usr/bin/env bash
# cms-drbd-metrics.sh — publish DRBD health as node-exporter textfile metrics.
#
# Runs from a systemd timer on the DRBD nodes (internal-master1/2). It writes an atomic
# .prom file that node_exporter's textfile collector exposes, so DRBD can be
# alerted on without deploying a dedicated DRBD exporter.
#
# On a node where the resource is not configured (e.g. internal-master3, or
# before the DRBD phase has run) it emits nothing, so the DRBD alerts only fire
# where DRBD is actually expected.
set -uo pipefail

OUT_DIR="${CMS_TEXTFILE_DIR:-/var/lib/prometheus/node-exporter}"
RESOURCE="${CMS_DRBD_RESOURCE:-cms_data}"
OUT="${OUT_DIR}/cms_drbd.prom"
TMP=""

remove_stale() { rm -f "${OUT}" ${TMP:+"${TMP}"}; }
cleanup_tmp() { [ -n "${TMP}" ] && rm -f "${TMP}"; }
trap cleanup_tmp EXIT

mkdir -p "${OUT_DIR}" 2>/dev/null || exit 0

command -v drbdadm >/dev/null 2>&1 || { remove_stale; exit 0; }

status="$(drbdadm status "${RESOURCE}" 2>/dev/null)" || { remove_stale; exit 0; }
case "${status}" in
  ""|*"No currently configured DRBD"*) remove_stale; exit 0 ;;
esac

role_pair="$(drbdadm role "${RESOURCE}" 2>/dev/null || true)"
dstate_pair="$(drbdadm dstate "${RESOURCE}" 2>/dev/null || true)"
cstate="$(drbdadm cstate "${RESOURCE}" 2>/dev/null || true)"

local_role="${role_pair%%/*}"
peer_role=""
if [[ "${role_pair}" == */* ]]; then
  peer_role="${role_pair#*/}"
fi
local_disk="${dstate_pair%%/*}"

# Fallback to line-anchored parsing of `drbdadm status` if role/dstate returned
# empty, strictly ignoring indented peer lines (`peer role:` / `peer-disk:`).
if [ -z "${local_role}" ]; then
  local_role="$(awk '!/^[[:space:]]/ && /role:/ { sub(/^.*role:/, ""); sub(/[[:space:]].*$/, ""); print; exit }' <<< "${status}")"
fi
if [ -z "${peer_role}" ]; then
  peer_role="$(awk '/^[[:space:]]+[^[:space:]]+[[:space:]]+role:/ { sub(/^.*role:/, ""); sub(/[[:space:]].*$/, ""); print; exit }' <<< "${status}")"
fi
if [ -z "${local_disk}" ]; then
  local_disk="$(awk '/^[[:space:]]+disk:/ { sub(/^.*disk:/, ""); sub(/[[:space:]].*$/, ""); print; exit }' <<< "${status}")"
fi

connected=0
primary=0
up_to_date=0
split_brain=0

if [ "${local_role}" = "Primary" ]; then
  primary=1
fi
if [ "${local_disk}" = "UpToDate" ]; then
  up_to_date=1
fi

case "${cstate}" in
  Connected|Established|SyncSource|SyncTarget|VerifyS|VerifyT) connected=1 ;;
  StandAlone) split_brain=1 ;;
  "")
    case "${status}" in
      *"replication:Established"*|*"replication:SyncSource"*|*"replication:SyncTarget"*|*"replication:VerifyS"*|*"replication:VerifyT"*|*"connection:Connected"*) connected=1 ;;
    esac
    case "${status}" in
      *StandAlone*|*SplitBrain*|*"split-brain"*) split_brain=1 ;;
    esac
    ;;
esac

if [ "${local_role}" = "Primary" ] && [ "${peer_role}" = "Primary" ]; then
  split_brain=1
fi

TMP="$(mktemp "${OUT_DIR}/.cms_drbd.prom.XXXXXX")" || exit 0
{
  echo "# HELP cms_drbd_connected DRBD peer replication link is up (1) or not (0)."
  echo "# TYPE cms_drbd_connected gauge"
  echo "cms_drbd_connected ${connected}"
  echo "# HELP cms_drbd_primary Node holds the DRBD Primary role (1) or not (0)."
  echo "# TYPE cms_drbd_primary gauge"
  echo "cms_drbd_primary ${primary}"
  echo "# HELP cms_drbd_disk_up_to_date Local DRBD disk state is UpToDate (1) or not (0)."
  echo "# TYPE cms_drbd_disk_up_to_date gauge"
  echo "cms_drbd_disk_up_to_date ${up_to_date}"
  echo "# HELP cms_drbd_split_brain Resource is in split-brain / StandAlone (1) or not (0)."
  echo "# TYPE cms_drbd_split_brain gauge"
  echo "cms_drbd_split_brain ${split_brain}"
} > "${TMP}" && chmod 0644 "${TMP}" && mv -f "${TMP}" "${OUT}" && TMP=""
