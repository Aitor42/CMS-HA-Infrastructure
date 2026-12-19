#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# tests/integration/collect-diagnostics.sh — best-effort diagnostic capture
# for the hosted KVM integration lab.
#
# Environment:
#   ARTIFACTS_DIR  destination directory for logs/screenshots (default: integration-artifacts)
#   STATE_FILE     deploy checkpoint file                     (default: deploy.state)
# ---------------------------------------------------------------------------
set -euo pipefail

ARTIFACTS_DIR="${ARTIFACTS_DIR:-integration-artifacts}"
STATE_FILE="${STATE_FILE:-deploy.state}"

mkdir -p "$ARTIFACTS_DIR"

{
  echo "==== date ===="; date -u
  echo "==== domains ===="; virsh -c qemu:///system list --all || true
  echo "==== networks ===="; virsh -c qemu:///system net-list --all || true
  echo "==== memory ===="; free -h
  echo "==== disk ===="; df -h / "$HOME/vm_storage"
  echo "==== vm storage ===="; du -sh "$HOME"/vm_storage/* 2>/dev/null || true
  echo "==== deploy.state ===="; cat "$STATE_FILE" 2>/dev/null || true
  echo "==== apparmor ===="; sudo aa-status 2>&1 | head -20 || true
  echo "==== libvirt journal ===="
  sudo journalctl -u virtqemud -u virtnetworkd -u libvirtd \
    --no-pager -n 200 2>/dev/null || true
  echo "==== qemu domain logs ===="
  sudo tail -n 60 /var/log/libvirt/qemu/*.log 2>/dev/null || true
  echo "==== dmesg (kvm/oom) ===="
  sudo dmesg 2>/dev/null | grep -iE "kvm|oom|killed process" | tail -n 40 || true
  echo "==== nodes: SSH authentication probe ===="
  # accept-new, not yes: on a provisioning failure cms_known_hosts has no
  # entries yet, and strict checking would fail every probe with "Host key
  # verification failed" instead of reaching the node.
  for ip in 192.168.10.1 192.168.10.15 192.168.10.20; do
    echo "-- ubuntu@$ip"
    timeout 20 ssh -v -o BatchMode=yes -o StrictHostKeyChecking=accept-new \
      -o UserKnownHostsFile="$HOME/.ssh/cms_known_hosts" -o ConnectTimeout=6 \
      -i "$HOME/.ssh/id_ed25519_gar" "ubuntu@$ip" \
      'echo NODE_OK; sudo -n -H true && echo SUDO_OK || echo SUDO_DENIED' 2>&1 \
      | grep -vE "^debug1: (Reading|Offering|Trying|Authentications)" \
      | tail -14 || true
  done
  echo "==== nodes: CPU time (busy = installing, idle = done or stuck) ===="
  for d in ufw-router internal-monitor internal-storage; do
    printf -- "-- %s: " "$d"
    virsh -c qemu:///system domstats "$d" --cpu-total 2>&1 \
      | grep -E "cpu.time|state" | tr '\n' ' ' || true
    echo
  done
  echo "==== backup store (garage, off-DRBD) ===="
  docker ps -a --filter "name=cms-garage" \
    --format "{{.Names}} {{.Image}} {{.Status}}" 2>&1 || true
  docker inspect -f 'network={{.HostConfig.NetworkMode}} ports={{json .HostConfig.PortBindings}}' \
    cms-garage 2>&1 || true
  docker logs --tail 30 cms-garage 2>&1 || true
  sudo ls -ld /var/lib/cms-garage 2>&1 || true
  sudo ls -l /var/lib/cms-garage 2>&1 || true
  curl -s -o /dev/null -w "garage s3 endpoint: %{http_code}\n" -m 5 \
    http://192.168.10.254:3900/ 2>&1 || true
  # Explains why Docker port publishing was not reachable from the guests
  # (Garage now binds the internal address on the host network).
  sysctl net.bridge.bridge-nf-call-iptables 2>&1 || true

  echo "==== neighbours on virbr-int ===="
  ip neigh show dev virbr-int 2>/dev/null || true
  echo "==== router: netplan and networkd ===="
  ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new \
    -o UserKnownHostsFile="$HOME/.ssh/cms_known_hosts" \
    -i "$HOME/.ssh/id_ed25519_gar" ubuntu@192.168.10.1 '
      echo "-- /etc/netplan --"
      sudo ls -l /etc/netplan 2>&1 || true
      echo "-- overlay --"
      sudo cat /etc/netplan/99-cms-router.yaml 2>&1 || true
      echo "-- netplan get --"
      sudo netplan get 2>&1 || true
      echo "-- addresses --"
      ip -4 -o addr show 2>&1 || true
      echo "-- routes --"
      ip -4 route 2>&1 || true
      echo "-- backup --"
      sudo ls -l /root/cms-netplan-backup 2>&1 || true
      echo "-- apply log --"
      sudo tail -20 /tmp/cms-netplan.log 2>&1 || true
      echo "-- networkd journal (tail 40) --"
      sudo journalctl -u systemd-networkd --no-pager -n 40 2>&1 || true
    ' 2>&1 || true
  echo "==== jumpstart: netboot flags, services and logs ===="
  ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new \
    -o UserKnownHostsFile="$HOME/.ssh/cms_known_hosts" \
    -i "$HOME/.ssh/id_ed25519_gar" ubuntu@192.168.10.10 '
      echo "-- netboot flags --"
      for n in ufw-router internal-monitor internal-storage; do
        printf "%s: " "$n"
        sudo cobbler system report --name "$n" 2>/dev/null \
          | grep -i "netboot" || echo "(no netboot line)"
      done
      echo "-- services --"
      systemctl is-active named isc-dhcp-server apache2 cobblerd \
        tftpd-hpa nfs-kernel-server 2>&1 | tr "\n" " "; echo
      echo "-- cobbler version --"
      sudo cobbler --version 2>&1 | head -5 || true
      echo "-- cobbler objects --"
      sudo cobbler distro list 2>&1 || true
      sudo cobbler profile list 2>&1 || true
      echo "-- distro mirror --"
      sudo ls -l /var/www/cobbler/distro_mirror/ubuntu-24.04/casper/ \
        2>&1 | head -20 || true
      sudo cat /var/lib/cobbler/isos/.cms-mirror-stamp 2>&1 || true
      sudo stat -c "ISO %s bytes, mtime %Y" \
        /var/lib/cobbler/isos/ubuntu-24.04-live-server-amd64.iso \
        2>&1 || true
      echo "-- cobblerd journal (tail 80) --"
      sudo journalctl -u cobblerd --no-pager -n 80 2>/dev/null || true
      echo "-- cobbler log (tail 80) --"
      sudo tail -80 /var/log/cobbler/cobbler.log 2>/dev/null || true
      echo "-- apache access log (tail 40) --"
      sudo tail -40 /var/log/apache2/access.log 2>/dev/null || true
      echo "-- named journal (tail 30) --"
      sudo journalctl -u named --no-pager -n 30 2>/dev/null || true
      echo "-- dhcp journal (tail 80) --"
      sudo journalctl -u isc-dhcp-server --no-pager -n 80 2>/dev/null || true
    ' 2>&1 || true
} > "$ARTIFACTS_DIR/diagnostics.log" 2>&1 || true

# Cluster-side state once the deploy has moved past provisioning: the later
# phases (DRBD, Kubernetes, CMS, monitoring) fail inside the guests, where the
# libvirt journal says nothing useful.
#
# Order matters. On the 2026-12-08 run the k3s API server on internal-master1
# was wedged: `kubectl get nodes` never returned, the 90 s SSH wrap killed the
# session, and every diagnostic after that point (journal, OOM, etcd health) was
# lost. The control-plane evidence is therefore collected first and every
# kubectl call is bounded, so a hung API server costs one section instead of the
# whole guest dump.
{
  echo "==== cluster nodes: role state ===="
  guest() {
    local ip="$1" cmd="$2"
    echo "-- ubuntu@$ip"
    timeout 120 ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new \
      -o UserKnownHostsFile="$HOME/.ssh/cms_known_hosts" -o ConnectTimeout=8 \
      -i "$HOME/.ssh/id_ed25519_gar" "ubuntu@$ip" "$cmd" 2>&1 \
      | tail -400 || true
  }
  guest 192.168.10.11 'echo "[k3s]"; sudo systemctl is-active k3s; echo "[k3s restarts]"; systemctl show k3s -p NRestarts; echo "[uptime]"; uptime -s; echo "[memory]"; free -m; echo "[k3s result]"; systemctl show k3s -p Result -p ExecMainStartTimestamp; echo "[journal]"; sudo journalctl -u k3s --no-pager -n 40; echo "[oom]"; sudo journalctl -k --no-pager -n 500 2>/dev/null | grep -iE "out of memory|killed process" | tail -5 || true; echo "[oomd]"; sudo journalctl -u systemd-oomd --no-pager -n 20 2>/dev/null || true; echo "[kernel tail]"; sudo journalctl -k --no-pager -n 20 2>/dev/null || true; echo "[etcd metrics]"; curl -s -m 5 http://127.0.0.1:2381/metrics | grep -E "^etcd_server_has_leader" || true; echo "[deploy kubectl]"; timeout 25 sudo -n -H bash -c "kubectl get nodes --no-headers | wc -l" 2>&1 || true; echo "[nodes]"; timeout 25 sudo k3s kubectl get nodes -o wide 2>&1 || true; echo "[etcd members]"; timeout 25 sudo k3s kubectl get nodes -l node-role.kubernetes.io/etcd 2>&1 || true; echo "[pods]"; timeout 25 sudo k3s kubectl get pods -A 2>&1 || true; echo "[token hashes]"; sudo sha256sum /var/lib/rancher/k3s/server/token /var/lib/rancher/k3s/server/node-token /root/.k3s-join-token 2>&1 || true; echo "[node-token size]"; sudo wc -l -c /var/lib/rancher/k3s/server/node-token 2>&1 || true; echo "[node-token trimmed hash]"; sudo cat /var/lib/rancher/k3s/server/node-token 2>/dev/null | tr -d "\r\n" | sha256sum || true; echo "[drbd role]"; sudo drbdadm role cms_data; echo "[drbd]"; sudo drbdadm status; echo "[mount]"; findmnt -n -o TARGET,SOURCE,FSTYPE /mnt/data/mariadb || echo not-mounted; echo "[boot unit]"; systemctl is-enabled drbd-cms-boot.service; sudo journalctl -u drbd-cms-boot.service --no-pager -n 15; echo "[textfile]"; sudo ls -l /var/lib/prometheus/node-exporter; echo "[textfile metric]"; curl -s -m 5 http://localhost:9100/metrics | grep -E "^cms_" || echo none; echo "[drbd metrics timer]"; systemctl is-active cms-drbd-metrics.timer; systemctl is-enabled cms-drbd-metrics.timer; echo "[drbd metrics journal]"; sudo journalctl -u cms-drbd-metrics --no-pager -n 10'
  guest 192.168.10.12 'echo "[k3s]"; sudo systemctl is-active k3s; echo "[memory]"; free -m; echo "[k3s result]"; systemctl show k3s -p Result -p NRestarts -p ExecMainStartTimestamp; echo "[journal]"; sudo journalctl -u k3s --no-pager -n 40; echo "[oom]"; sudo journalctl -k --no-pager -n 500 2>/dev/null | grep -iE "out of memory|killed process" | tail -5 || true; echo "[drbd role]"; sudo drbdadm role cms_data; echo "[drbd]"; sudo drbdadm status; echo "[mount]"; findmnt -n -o TARGET,SOURCE,FSTYPE /mnt/data/mariadb || echo not-mounted; echo "[boot unit]"; systemctl is-enabled drbd-cms-boot.service; sudo journalctl -u drbd-cms-boot.service --no-pager -n 15; echo "[textfile]"; sudo ls -l /var/lib/prometheus/node-exporter; echo "[textfile metric]"; curl -s -m 5 http://localhost:9100/metrics | grep -E "^cms_" || echo none; echo "[drbd metrics timer]"; systemctl is-active cms-drbd-metrics.timer; systemctl is-enabled cms-drbd-metrics.timer; echo "[drbd metrics journal]"; sudo journalctl -u cms-drbd-metrics --no-pager -n 10'
  guest 192.168.10.16 'echo "[k3s]"; sudo systemctl is-active k3s; echo "[memory]"; free -m; echo "[k3s result]"; systemctl show k3s -p Result -p NRestarts -p ExecMainStartTimestamp; echo "[journal]"; sudo journalctl -u k3s --no-pager -n 40; echo "[oom]"; sudo journalctl -k --no-pager -n 500 2>/dev/null | grep -iE "out of memory|killed process" | tail -5 || true; echo "[etcd metrics]"; curl -s -m 5 http://127.0.0.1:2381/metrics | grep -E "^etcd_server_has_leader" || true'
  guest 192.168.10.13 'echo "[k3s-agent]"; sudo systemctl is-active k3s-agent; echo "[join token]"; sudo sha256sum /root/.k3s-join-token 2>&1 || true; echo "[join token size]"; sudo wc -l -c /root/.k3s-join-token 2>&1 || true; echo "[join token trimmed hash]"; sudo cat /root/.k3s-join-token 2>/dev/null | tr -d "\r\n" | sha256sum || true; echo "[env]"; sudo sed -E "s/(TOKEN=).*/\1REDACTED/" /etc/systemd/system/k3s-agent.service.env 2>&1 || true; echo "[service]"; systemctl show k3s-agent -p ExecStart -p EnvironmentFiles -p Result -p NRestarts; echo "[journal]"; sudo journalctl -u k3s-agent --no-pager -n 30'
  guest 192.168.10.14 'echo "[k3s-agent]"; sudo systemctl is-active k3s-agent; echo "[join token]"; sudo sha256sum /root/.k3s-join-token 2>&1 || true; echo "[join token size]"; sudo wc -l -c /root/.k3s-join-token 2>&1 || true; echo "[join token trimmed hash]"; sudo cat /root/.k3s-join-token 2>/dev/null | tr -d "\r\n" | sha256sum || true; echo "[env]"; sudo sed -E "s/(TOKEN=).*/\1REDACTED/" /etc/systemd/system/k3s-agent.service.env 2>&1 || true; echo "[service]"; systemctl show k3s-agent -p ExecStart -p EnvironmentFiles -p Result -p NRestarts; echo "[journal]"; sudo journalctl -u k3s-agent --no-pager -n 30'
  guest 192.168.10.15 'echo "[nfs]"; sudo systemctl is-active nfs-kernel-server; echo "[exports]"; sudo exportfs -v'
  # shellcheck disable=SC2016 # $pw expands on the guest, not the runner
  guest 192.168.10.20 'echo "[units]"; systemctl is-active prometheus prometheus-node-exporter prometheus-alertmanager prometheus-blackbox-exporter grafana-server; echo "[prometheus]"; curl -sS -m 5 http://localhost:9090/-/ready; echo; echo "[grafana]"; curl -sS -m 5 http://localhost:3000/api/health; echo; echo "[grafana home]"; pw=$(sudo sed -n "s/^GF_SECURITY_ADMIN_PASSWORD=//p" /etc/grafana/grafana-admin.env 2>/dev/null); printf "user = \"admin:%s\"\n" "${pw:-admin}" | curl -sS -m 5 -K - http://localhost:3000/api/dashboards/home; echo; echo "[grafana env]"; systemctl show grafana-server -p Environment | sed -E "s/(PASSWORD|SECRET|TOKEN)=[^ ]*/\\1=REDACTED/g"; echo "[prometheus files]"; sudo ls -l /etc/prometheus; echo "[remote write]"; sudo grep -c -- "--web.enable-remote-write-receiver" /etc/default/prometheus; echo "[k6 metrics]"; curl -sS -m 5 "http://localhost:9090/api/v1/query?query=count(k6_http_reqs_total)"; echo; echo "[config check]"; echo "(alert-rules.yml is deployed by the monitoring phase, so an early run reports it missing)"; sudo promtool check config /etc/prometheus/prometheus.yml 2>&1 | tail -5; echo "[grafana listen]"; sudo ss -ltnp 2>/dev/null | grep -E ":3000" || true; echo "[grafana bind]"; sudo grep -nE "^[[:space:]]*;?[[:space:]]*http_addr" /etc/grafana/grafana.ini 2>/dev/null || true; echo "[grafana start]"; systemctl show grafana-server -p ActiveEnterTimestamp -p NRestarts; echo "[grafana journal]"; sudo journalctl -u grafana-server --no-pager -n 60 2>/dev/null || true; echo "[monitor ufw]"; sudo ufw status verbose 2>/dev/null || true'
  guest 192.168.20.103 'echo "[units]"; systemctl is-active nginx keepalived prometheus-nginx-exporter; echo "[memory]"; free -m; echo "[nginx -t]"; sudo nginx -t; echo "[nginx error log]"; sudo tail -n 50 /var/log/nginx/error.log 2>/dev/null || true; echo "[vip]"; ip -4 -o addr show; echo "[keepalived]"; sudo journalctl -u keepalived --no-pager -n 30; echo "[vip https]"; curl -sk -m 8 -H "Host: cms.fake-enterprise.com" -o /dev/null -w "http_code=%{http_code}\n" https://192.168.20.100/; echo "[textfile]"; sudo ls -l /var/lib/prometheus/node-exporter; echo "[textfile metric]"; curl -s -m 5 http://localhost:9100/metrics | grep -E "^cms_" || echo none; echo "[keepalived metrics timer]"; systemctl is-active cms-keepalived-metrics.timer; systemctl is-enabled cms-keepalived-metrics.timer; echo "[keepalived metrics journal]"; sudo journalctl -u cms-keepalived-metrics --no-pager -n 10'
  guest 192.168.20.104 'echo "[units]"; systemctl is-active nginx keepalived prometheus-nginx-exporter; echo "[memory]"; free -m; echo "[nginx -t]"; sudo nginx -t; echo "[nginx error log]"; sudo tail -n 50 /var/log/nginx/error.log 2>/dev/null || true; echo "[vip]"; ip -4 -o addr show; echo "[keepalived]"; sudo journalctl -u keepalived --no-pager -n 30'
  guest 192.168.20.101 'echo "[units]"; systemctl is-active apache2 prometheus-apache-exporter; echo "[memory]"; free -m; echo "[mounts]"; mount | grep -i nfs || true; echo "[apache error log]"; sudo tail -n 50 /var/log/apache2/error.log 2>/dev/null || true; echo "[apache wordpress log]"; sudo tail -n 50 /var/log/apache2/wordpress_error.log 2>/dev/null || true; echo "[db nodeport]"; timeout 5 bash -c "cat < /dev/null > /dev/tcp/192.168.10.11/30306" && echo mariadb-nodeport-open || echo mariadb-nodeport-closed'
  guest 192.168.20.102 'echo "[units]"; systemctl is-active apache2 prometheus-apache-exporter; echo "[memory]"; free -m; echo "[mounts]"; mount | grep -i nfs || true; echo "[apache error log]"; sudo tail -n 50 /var/log/apache2/error.log 2>/dev/null || true; echo "[apache wordpress log]"; sudo tail -n 50 /var/log/apache2/wordpress_error.log 2>/dev/null || true; echo "[db nodeport]"; timeout 5 bash -c "cat < /dev/null > /dev/tcp/192.168.10.11/30306" && echo mariadb-nodeport-open || echo mariadb-nodeport-closed'
} >> "$ARTIFACTS_DIR/diagnostics.log" 2>&1 || true

# Serial console and screen of the stalled installers. `virsh console` refuses
# to run without a controlling TTY, so it goes through `script`; --force
# reattaches even if another console holds the pty. Reading the pty path is not
# enough: after the guest finishes booting it stops writing to serial, and a
# hung cloud-init (the 2026-11-21 daily-run failure mode: network up, sshd never
# listening) leaves the pty silent too. Poking a newline pulls either a login
# banner or the last cloud-init lines, which is what says where boot stopped.
# The clients also carry a SPICE display, so a screenshot shows whatever the
# installer last drew on the VGA.
command -v convert >/dev/null 2>&1 \
  || sudo apt-get install -y -qq imagemagick >/dev/null 2>&1 || true
{
  echo "==== guest consoles ===="
  for d in jumpstart ufw-router internal-monitor internal-storage; do
    virsh -c qemu:///system screenshot "$d" "$ARTIFACTS_DIR/console-$d.ppm" \
      2>&1 | sed "s/^/screenshot $d: /" || true
    convert "$ARTIFACTS_DIR/console-$d.ppm" "$ARTIFACTS_DIR/console-$d.png" \
      2>/dev/null || true
    (sleep 2; printf "\n"; sleep 8) | timeout 15 script -qec \
      "virsh -c qemu:///system console $d --force" /dev/null \
      > "$ARTIFACTS_DIR/console-$d.txt" 2>&1 || true
    echo "-- $d serial console (tail) --"
    tr -d "\000" < "$ARTIFACTS_DIR/console-$d.txt" | tail -40 || true
  done
} >> "$ARTIFACTS_DIR/diagnostics.log" 2>&1 || true
