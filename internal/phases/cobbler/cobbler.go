package cobbler

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	cms "github.com/Aitor42/CMS-HA-Infrastructure"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/logging"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/phases"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/phases/catalog"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/retry"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/shell"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/ssh"
)

const (
	cobblerISO     = "/var/lib/cobbler/isos/ubuntu-24.04-live-server-amd64.iso"
	cobblerMirror  = "/var/www/cobbler/distro_mirror/ubuntu-24.04"
	cobblerDistro  = "ubuntu-24.04-x86_64"
	cobblerProfile = "ubuntu-24.04-x86_64"
	// cobblerMirrorStamp records the size:mtime of the ISO the mirror was built
	// from. It is what makes the mirror rebuild idempotent: the stamp and the
	// casper patch marker both have to match to skip the 52.8s rsync + md5sum.
	cobblerMirrorStamp = "/var/lib/cobbler/isos/.cms-mirror-stamp"
	// cobblerTemplateDir stages rendered templates inside root's private home
	// directory instead of world-writable /tmp.
	cobblerTemplateDir = "/root/.cms-cobbler-tpl"
)

// ProfileName and MirrorPath are exported so 02-register-nodes uses the same
// objects the setup phase created instead of a second copy of the strings.
const (
	ProfileName = cobblerProfile
	MirrorPath  = cobblerMirror
)

// cobblerVars expands the placeholders used by the remote scripts below. It
// avoids fmt.Sprintf so shell formats such as stat's '%s:%Y' stay literal.
var cobblerVars = strings.NewReplacer(
	"{{iso}}", cobblerISO,
	"{{mirror}}", cobblerMirror,
	"{{stamp}}", cobblerMirrorStamp,
	"{{distro}}", cobblerDistro,
	"{{profile}}", cobblerProfile,
)

// cobblerNetworkPlan is one lab subnet rendered into the DHCP, DNS, NFS and
// autoinstall templates. The templates used to hardcode 192.168.10.0/24 and
// 192.168.20.0/24, so changing network.*.cidr/gateway/domain in config.yaml
// produced a Cobbler server that answered for a network the lab no longer had.
type cobblerNetworkPlan struct {
	CIDR      string
	Network   string
	Netmask   string
	Gateway   string
	Domain    string
	DHCPStart string
	DHCPEnd   string
}

// cobblerTemplateData is the configuration subset the PXE templates need.
type cobblerTemplateData struct {
	JumpstartIP          string
	JumpstartIPMain      string
	JumpstartMACInternal string
	JumpstartMACMain     string
	DeployUser           string
	Internal             cobblerNetworkPlan
	Main                 cobblerNetworkPlan
}

// planCobblerNetwork derives the DHCP network/netmask/pool from a configured
// CIDR. The pool keeps the lab's documented .50-.99 window and is clamped to
// the usable host range for prefixes smaller than /24.
func planCobblerNetwork(detail config.NetworkDetail, defaultDomain string) (cobblerNetworkPlan, error) {
	_, ipnet, err := net.ParseCIDR(detail.CIDR)
	if err != nil {
		return cobblerNetworkPlan{}, fmt.Errorf("parse CIDR %q: %w", detail.CIDR, err)
	}
	if ipnet.IP.To4() == nil {
		return cobblerNetworkPlan{}, fmt.Errorf("CIDR %q is not IPv4", detail.CIDR)
	}
	network := binary.BigEndian.Uint32(ipnet.IP.To4())
	mask := binary.BigEndian.Uint32(ipnet.Mask)
	broadcast := network | ^mask
	start := network + 50
	end := network + 99
	if end > broadcast-1 {
		end = broadcast - 1
	}
	if start < network+1 {
		start = network + 1
	}
	if start > end {
		return cobblerNetworkPlan{}, fmt.Errorf("CIDR %q is too small for the DHCP pool", detail.CIDR)
	}
	// gateway and domain are optional in config.yaml (init-vms, Puppet and
	// router-bootstrap all default them). Rendering the empty strings would
	// produce a DHCP router option and DNS zone with no value, so apply the
	// same defaults here instead of making Cobbler the odd phase out.
	gateway := strings.TrimSpace(detail.Gateway)
	if gateway == "" {
		gateway = ipv4String(network + 1)
	}
	domain := strings.TrimSpace(detail.Domain)
	if domain == "" {
		domain = defaultDomain
	}
	return cobblerNetworkPlan{
		CIDR:      detail.CIDR,
		Network:   ipv4String(network),
		Netmask:   net.IP(ipnet.Mask).String(),
		Gateway:   gateway,
		Domain:    domain,
		DHCPStart: ipv4String(start),
		DHCPEnd:   ipv4String(end),
	}, nil
}

func ipv4String(v uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return net.IP(b[:]).String()
}

// cobblerTemplateReplacer builds the renderer used for both uploaded template
// files and the inline install scripts.
func (p *Phase) cobblerTemplateReplacer() (*strings.Replacer, error) {
	if p.cfg.Nodes.Jumpstart.IP == "" {
		return nil, fmt.Errorf("nodes.jumpstart.ip is empty; Cobbler cannot render its server address")
	}
	if p.cfg.Nodes.Jumpstart.IPMain == "" {
		return nil, fmt.Errorf("nodes.jumpstart.ip_main is empty; main-network PXE clients need it")
	}
	if p.cfg.Nodes.Jumpstart.MACInternal == "" || p.cfg.Nodes.Jumpstart.MACMain == "" {
		return nil, fmt.Errorf("nodes.jumpstart.mac_internal/mac_main are required to scope DHCP to the lab interfaces")
	}
	internal, err := planCobblerNetwork(p.cfg.Network.Internal, "internal.local")
	if err != nil {
		return nil, fmt.Errorf("internal network: %w", err)
	}
	main, err := planCobblerNetwork(p.cfg.Network.Main, "main.local")
	if err != nil {
		return nil, fmt.Errorf("main network: %w", err)
	}
	data := cobblerTemplateData{
		JumpstartIP:          p.cfg.Nodes.Jumpstart.IP,
		JumpstartIPMain:      p.cfg.Nodes.Jumpstart.IPMain,
		JumpstartMACInternal: strings.ToLower(p.cfg.Nodes.Jumpstart.MACInternal),
		JumpstartMACMain:     strings.ToLower(p.cfg.Nodes.Jumpstart.MACMain),
		DeployUser:           p.cfg.SSHUser(),
		Internal:             internal,
		Main:                 main,
	}
	return strings.NewReplacer(
		"{{jumpstart_ip}}", data.JumpstartIP,
		"{{jumpstart_ip_main}}", data.JumpstartIPMain,
		"{{jumpstart_mac_internal}}", data.JumpstartMACInternal,
		"{{jumpstart_mac_main}}", data.JumpstartMACMain,
		"{{deploy_user}}", data.DeployUser,
		"{{internal_cidr}}", data.Internal.CIDR,
		"{{internal_network}}", data.Internal.Network,
		"{{internal_netmask}}", data.Internal.Netmask,
		"{{internal_gateway}}", data.Internal.Gateway,
		"{{internal_domain}}", data.Internal.Domain,
		"{{internal_dhcp_start}}", data.Internal.DHCPStart,
		"{{internal_dhcp_end}}", data.Internal.DHCPEnd,
		"{{main_cidr}}", data.Main.CIDR,
		"{{main_network}}", data.Main.Network,
		"{{main_netmask}}", data.Main.Netmask,
		"{{main_gateway}}", data.Main.Gateway,
		"{{main_domain}}", data.Main.Domain,
		"{{main_dhcp_start}}", data.Main.DHCPStart,
		"{{main_dhcp_end}}", data.Main.DHCPEnd,
	), nil
}

// cobblerInstallSteps is the ordered package/configuration payload for the
// Cobbler host. It is data, not logic: runCobblerInstallSteps logs each
// step and stops at the first failure.
var cobblerInstallSteps = []string{
	`add-apt-repository -y universe 2>/dev/null || true
apt-get -o DPkg::Lock::Timeout=120 update -qq`,

	`COBBLER_REPO_24="https://download.opensuse.org/repositories/systemsmanagement:/cobbler:/release33/xUbuntu_24.04"
if ! grep -q "systemsmanagement.*cobbler" /etc/apt/sources.list /etc/apt/sources.list.d/* 2>/dev/null; then
    curl -fsSL --connect-timeout 15 --max-time 60 --retry 3 --retry-delay 2 "${COBBLER_REPO_24}/Release.key" | gpg --dearmor --yes -o /etc/apt/trusted.gpg.d/cobbler.gpg
    curl -fsSL --connect-timeout 15 --max-time 30 "${COBBLER_REPO_24}/Release" >/dev/null
    echo "deb [signed-by=/etc/apt/trusted.gpg.d/cobbler.gpg] ${COBBLER_REPO_24}/ /" > /etc/apt/sources.list.d/cobbler.list
    apt-get -o DPkg::Lock::Timeout=120 update -qq
fi
apt-cache show cobbler >/dev/null`,

	`DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y cobbler apache2 isc-dhcp-server tftpd-hpa nfs-kernel-server libapache2-mod-wsgi-py3 python3-yaml bind9 bind9utils pxelinux ipxe shim-signed grub-efi-amd64-signed syslinux-common curl wget rsync || {
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y --fix-broken cobbler apache2 isc-dhcp-server tftpd-hpa nfs-kernel-server libapache2-mod-wsgi-py3 python3-yaml bind9 bind9utils pxelinux ipxe syslinux-common curl wget rsync
}`,

	`if ! python3 -c "import django" &>/dev/null; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y python3-pip
    pip3 install "django>=3.2,<5" --break-system-packages || pip3 install "django>=3.2,<5"
fi`,

	`for svc in named.service isc-dhcp-server.service cobblerd.service; do
    svc_dir="/etc/systemd/system/${svc}.d"
    mkdir -p "$svc_dir"
    cp /root/.cms-cobbler-tpl/tpl_no_rate_limit.conf "${svc_dir}/override.conf"
done
mkdir -p /etc/systemd/system/isc-dhcp-server.service.d
mkdir -p /etc/systemd/system/cobblerd.service.d
cat /root/.cms-cobbler-tpl/tpl_isc_dhcp_timeout.conf >> /etc/systemd/system/isc-dhcp-server.service.d/override.conf
cat /root/.cms-cobbler-tpl/tpl_cobblerd_timeout.conf >> /etc/systemd/system/cobblerd.service.d/override.conf
systemctl daemon-reload`,

	`INT_IF=$(ip -o link show 2>/dev/null | awk -F': ' 'tolower($0) ~ /{{jumpstart_mac_internal}}/{print $2; exit}' || true)
[ -z "$INT_IF" ] && INT_IF="enp1s0"
MAIN_IF=$(ip -o link show 2>/dev/null | awk -F': ' 'tolower($0) ~ /{{jumpstart_mac_main}}/{print $2; exit}' || true)
[ -z "$MAIN_IF" ] && MAIN_IF="enp2s0"
IFACES_LINE="INTERFACESv4=\"${INT_IF} ${MAIN_IF}\""
if grep -q 'INTERFACESv4=' /etc/default/isc-dhcp-server 2>/dev/null; then
    sed -i "s|INTERFACESv4=.*|${IFACES_LINE}|" /etc/default/isc-dhcp-server
else
    echo "${IFACES_LINE}" >> /etc/default/isc-dhcp-server
fi`,

	`tmp_settings=$(mktemp /root/.cms-cobbler-tpl/settings-patched.XXXXXX)
trap 'rm -f "$tmp_settings"' EXIT
python3 /root/.cms-cobbler-tpl/tpl_settings_patch.py > "$tmp_settings"
install -m 0644 "$tmp_settings" /etc/cobbler/settings.yaml`,

	`cp /root/.cms-cobbler-tpl/tpl_dhcp.template /etc/cobbler/dhcp.template
cp /root/.cms-cobbler-tpl/tpl_named.template /etc/cobbler/named.template
mkdir -p /var/cache/bind/data
chown -R bind:bind /var/cache/bind`,

	`if [ -f /etc/default/tftpd-hpa ]; then
    sed -i 's|^TFTP_DIRECTORY=.*|TFTP_DIRECTORY="/srv/tftpboot"|' /etc/default/tftpd-hpa
    sed -i 's|^TFTP_OPTIONS=.*|TFTP_OPTIONS="--secure --create"|' /etc/default/tftpd-hpa
fi
mkdir -p /srv/tftpboot`,

	`mkdir -p /var/www/cobbler/distro_mirror/ubuntu-24.04
NFS_PATH="/var/www/cobbler/distro_mirror/ubuntu-24.04"
# PXE clients live on both lab subnets; scope the export to those two CIDRs
# instead of a wildcard, and rewrite an existing line so an upgraded host
# loses the previous world-readable export.
NFS_EXPORT="${NFS_PATH} {{internal_cidr}}(ro,async,no_subtree_check) {{main_cidr}}(ro,async,no_subtree_check)"
if grep -qF "$NFS_PATH" /etc/exports 2>/dev/null; then
    sed -i "\|^${NFS_PATH}|d" /etc/exports
fi
echo "$NFS_EXPORT" >> /etc/exports
exportfs -ra`,

	`a2enmod wsgi 2>/dev/null || true
a2enconf cobbler 2>/dev/null || true`,

	`for svc in tftpd-hpa apache2 cobblerd nfs-kernel-server named; do
    systemctl restart "$svc"
    systemctl enable "$svc"
done`,
}

// Phase installs and configures the Cobbler provisioning server.
type Phase struct {
	cfg  *config.Config
	pool ssh.Executor
}

// NewPhase creates a new Cobbler Phase.
func NewPhase(cfg *config.Config, pool ssh.Executor) phases.Phase {
	return &Phase{cfg: cfg, pool: pool}
}

func (p *Phase) Name() string        { return catalog.Cobbler.Name }
func (p *Phase) Description() string { return catalog.Cobbler.Description }

func (p *Phase) Run(ctx context.Context) error {
	timer := logging.PhaseStart(p.Name())
	defer timer.End()

	jumpIP := p.cfg.Nodes.Jumpstart.IP

	if err := p.waitForJumpstartSSH(ctx, jumpIP); err != nil {
		return fmt.Errorf("failed waiting for Jumpstart SSH: %w", err)
	}

	logging.Info("Transferring Ubuntu ISO...")
	if err := p.transferISO(ctx, jumpIP); err != nil {
		return fmt.Errorf("failed to transfer ISO: %w", err)
	}

	logging.Info("Uploading template files...")
	if err := p.uploadTemplates(ctx, jumpIP); err != nil {
		return fmt.Errorf("failed to upload templates: %w", err)
	}

	logging.Info("Installing and configuring Cobbler...")
	if err := p.installCobbler(ctx, jumpIP); err != nil {
		return fmt.Errorf("failed to install Cobbler: %w", err)
	}

	logging.Info("Verifying Cobbler services...")
	if err := p.verifyCobbler(ctx, jumpIP); err != nil {
		return fmt.Errorf("failed to verify Cobbler: %w", err)
	}

	logging.Success("Cobbler setup completed successfully")
	return nil
}

// waitForJumpstartSSH waits until the Jumpstart node accepts SSH as the
// configured non-root deploy account (`ssh.user`). Direct root logins are
// disabled by the installers, so the orchestrator never tries to enable them;
// privileged commands are elevated transparently with sudo (see docs/SECURITY.md).
func (p *Phase) waitForJumpstartSSH(ctx context.Context, jumpIP string) error {
	logging.Info("Waiting for SSH on Jumpstart (%s) as %q...", jumpIP, p.cfg.SSHUser())
	// Eight minutes: the init-vms phase may have just recovered a stalled
	// first boot with a reboot, and a slow boot still needs to rerun
	// cloud-init before sshd listens.
	if err := p.pool.WaitForSSH(ctx, jumpIP, 8*time.Minute); err != nil {
		return fmt.Errorf("timed out waiting for SSH on %s: %w", jumpIP, err)
	}
	logging.Success("SSH accessible on %s", jumpIP)
	return nil
}

func (p *Phase) transferISO(ctx context.Context, jumpIP string) error {
	isoPath, err := selectLocalISO(p.cfg.VM.StorageDir)
	if err != nil {
		return err
	}
	info, err := os.Stat(isoPath)
	if err != nil {
		return fmt.Errorf("stat local ISO %s: %w", isoPath, err)
	}

	remotePath := cobblerISO

	// Compare the exact size, not just "larger than 1 GB": a local ISO upgrade
	// with a different size would otherwise be ignored forever, and the mirror
	// stamp would keep pointing at the old image.
	if p.remoteISOMatches(ctx, jumpIP, remotePath, info.Size()) {
		logging.Success("Ubuntu ISO already exists on Jumpstart (%s), skipping transfer", remotePath)
		return nil
	}

	_, _, _, err = p.pool.RunCommand(ctx, jumpIP, "mkdir -p /var/lib/cobbler/isos")
	if err != nil {
		return err
	}

	logging.Info("Uploading %s to %s", isoPath, remotePath)
	return p.pool.CopyFile(ctx, jumpIP, isoPath, remotePath)
}

// remoteISOMatches reports whether the jumpstart already holds an ISO of
// exactly this size. A missing file, an unreadable stat or a different size all
// mean the transfer has to run.
func (p *Phase) remoteISOMatches(ctx context.Context, jumpIP, remotePath string, size int64) bool {
	out, _, _, _ := p.pool.RunCommand(ctx, jumpIP, fmt.Sprintf("stat -c%%s %s 2>/dev/null || echo 0", remotePath))
	remoteSize, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return err == nil && remoteSize == size
}

// selectLocalISO picks the preferred Ubuntu 24.04 ISO in dir. The candidate
// order matches the jumpstart installer, so a host with several downloaded
// point releases does not silently transfer an older one just because it sorts
// first in a glob.
func selectLocalISO(dir string) (string, error) {
	const minISO = int64(1024 * 1024 * 1024)
	candidates := []string{
		"ubuntu-24.04.4-live-server-amd64.iso",
		"ubuntu-24.04.2-live-server-amd64.iso",
		"ubuntu-24.04-live-server-amd64.iso",
	}
	for _, name := range candidates {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Size() > minISO {
			return path, nil
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*ubuntu-24.04*.iso"))
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	for _, match := range matches {
		if info, err := os.Stat(match); err == nil && info.Size() > minISO {
			return match, nil
		}
	}
	return "", fmt.Errorf("could not find an Ubuntu ISO > 1GB in %s", dir)
}

func (p *Phase) uploadTemplates(ctx context.Context, jumpIP string) error {
	templates, err := p.renderedTemplates()
	if err != nil {
		return err
	}

	if _, stderr, code, err := p.pool.RunCommand(ctx, jumpIP, "install -d -m 0700 "+shell.Quote(cobblerTemplateDir)); err != nil || code != 0 {
		return fmt.Errorf("failed to create Cobbler template staging dir %s (exit %d): %v %s",
			cobblerTemplateDir, code, err, strings.TrimSpace(stderr))
	}

	paths := make([]string, 0, len(templates))
	for dst := range templates {
		paths = append(paths, dst)
	}
	sort.Strings(paths)
	for _, dst := range paths {
		if err := p.pool.CopyContent(ctx, jumpIP, templates[dst], dst, 0644); err != nil {
			return fmt.Errorf("failed to upload template %s: %w", dst, err)
		}
	}
	return nil
}

// renderedTemplates reads every embedded Cobbler template and substitutes the
// configured network, jumpstart addresses and MACs. Keeping this separate from
// the upload makes the rendering directly unit-testable.
func (p *Phase) renderedTemplates() (map[string][]byte, error) {
	templates := map[string]string{
		"templates/systemd/no-rate-limit.conf":            cobblerTemplateDir + "/tpl_no_rate_limit.conf",
		"templates/systemd/isc-dhcp-timeout.conf":         cobblerTemplateDir + "/tpl_isc_dhcp_timeout.conf",
		"templates/systemd/cobblerd-timeout.conf":         cobblerTemplateDir + "/tpl_cobblerd_timeout.conf",
		"templates/cobbler/settings-patch.py":             cobblerTemplateDir + "/tpl_settings_patch.py",
		"templates/cobbler/dhcp.template":                 cobblerTemplateDir + "/tpl_dhcp.template",
		"templates/cobbler/named.template":                cobblerTemplateDir + "/tpl_named.template",
		"templates/cobbler/ubuntu-24.04-autoinstall.yaml": cobblerTemplateDir + "/tpl_autoinstall.yaml",
		"templates/cobbler/casper_initrd_tcp.sh":          cobblerTemplateDir + "/casper_initrd_tcp.sh",
	}
	renderer, err := p.cobblerTemplateReplacer()
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(templates))
	for src, dst := range templates {
		content, err := cms.TemplatesFS.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("failed to read template %s: %w", src, err)
		}
		out[dst] = []byte(renderer.Replace(string(content)))
	}
	return out, nil
}

func (p *Phase) installCobbler(ctx context.Context, jumpIP string) error {
	logging.Info("Waiting for package manager lock to be released...")
	if err := p.pool.WaitForAptLock(ctx, jumpIP); err != nil {
		return fmt.Errorf("apt lock wait failed: %w", err)
	}

	if err := p.runCobblerInstallSteps(ctx, jumpIP); err != nil {
		return err
	}
	if err := p.waitForCobblerd(ctx, jumpIP); err != nil {
		return err
	}
	if err := p.publishAuthorizedKeys(ctx, jumpIP); err != nil {
		return fmt.Errorf("publish authorized keys: %w", err)
	}
	return p.ensureCobblerObjects(ctx, jumpIP)
}

// runCobblerInstallSteps executes the ordered package/configuration payloads
// and stops at the first failure.
func (p *Phase) runCobblerInstallSteps(ctx context.Context, jumpIP string) error {
	renderer, err := p.cobblerTemplateReplacer()
	if err != nil {
		return err
	}
	for i, step := range cobblerInstallSteps {
		logging.Info("Executing install step %d/%d...", i+1, len(cobblerInstallSteps))
		script := "set -euo pipefail\n" + renderer.Replace(step)
		if _, err := p.pool.RunScript(ctx, jumpIP, script); err != nil {
			return fmt.Errorf("install step %d failed: %w", i+1, err)
		}
	}
	return nil
}

func (p *Phase) waitForCobblerd(ctx context.Context, jumpIP string) error {
	logging.Info("Waiting for cobblerd to become active...")
	err := retry.PollContext(ctx, retry.Config{MaxAttempts: 40, Interval: 3 * time.Second, MaxInterval: 15 * time.Second, Timeout: 2 * time.Minute}, func(attemptCtx context.Context) (bool, error) {
		_, _, code, _ := p.pool.RunCommand(attemptCtx, jumpIP, "systemctl is-active --quiet cobblerd")
		return code == 0, nil
	})
	if err != nil {
		return fmt.Errorf("cobblerd failed to start: %w", err)
	}
	return nil
}

// ensureCobblerObjects rebuilds the mirror only when the ISO stamp changed,
// then makes the distro/profile match and syncs Cobbler.
func (p *Phase) ensureCobblerObjects(ctx context.Context, jumpIP string) error {
	mirrorFresh, objectsReady, err := p.mirrorState(ctx, jumpIP)
	if err != nil {
		return err
	}
	if !mirrorFresh {
		logging.Info("Cobbler distro mirror is missing or stale; rebuilding from the ISO...")
		if err := p.ensureMirror(ctx, jumpIP); err != nil {
			return fmt.Errorf("rebuild distro mirror: %w", err)
		}
	} else {
		logging.Info("Cobbler distro mirror is current; skipping the rsync and checking the profile...")
	}

	// The autoinstall template and profile are cheap to rewrite and are part
	// of the desired state. The old steady-state shortcut returned before this
	// point, so a template change was never applied to an existing host even
	// though the ISO (the only thing the stamp tracks) had not changed.
	if err := p.ensureProfile(ctx, jumpIP); err != nil {
		return fmt.Errorf("create Cobbler distro/profile: %w", err)
	}
	if err := p.syncCobbler(ctx, jumpIP); err != nil {
		return fmt.Errorf("sync Cobbler: %w", err)
	}
	if mirrorFresh && objectsReady {
		logging.Success("Cobbler distro mirror and profile are current")
	}
	return nil
}

// publishAuthorizedKeys serves the jumpstart's public keys through Cobbler's
// Apache so the PXE installers can inject them into the deployed account.
// It reads the non-root deploy user's authorized_keys (resolved via getent
// passwd) and never /root/.ssh/authorized_keys, because Ubuntu cloud images
// prefix /root/.ssh/authorized_keys with a forced-command rejection ("exit 142").
func (p *Phase) publishAuthorizedKeys(ctx context.Context, jumpIP string) error {
	logging.Info("Publishing node authorized keys through Cobbler...")
	deployUser := p.cfg.SSHUser()
	script := fmt.Sprintf(`set -euo pipefail
mkdir -p /var/www/cobbler/pub
[ -f /root/.ssh/id_ed25519 ] || ssh-keygen -t ed25519 -N "" -f /root/.ssh/id_ed25519
deploy_entry=$(getent passwd %[1]s | head -n 1 || true)
if [ -z "$deploy_entry" ]; then
    printf 'deploy account %%s does not exist on jumpstart\n' %[1]s >&2
    exit 1
fi
deploy_home=$(printf '%%s\n' "$deploy_entry" | cut -d: -f6)
deploy_keys="${deploy_home}/.ssh/authorized_keys"
tmp_keys=$(mktemp /var/www/cobbler/pub/.authorized_keys.XXXXXX)
trap 'rm -f "$tmp_keys"' EXIT
{ cat /root/.ssh/id_ed25519.pub; [ -r "$deploy_keys" ] && cat "$deploy_keys" || true; } | awk 'NF && !seen[$0]++' > "$tmp_keys"
chmod 644 "$tmp_keys"
mv -f "$tmp_keys" /var/www/cobbler/pub/authorized_keys
trap - EXIT`, shell.Quote(deployUser))
	_, err := p.pool.RunScript(ctx, jumpIP, script)
	return err
}

// mirrorState reports whether the distro mirror matches the ISO it was built
// from and whether the Cobbler distro/profile objects exist. Both checks are
// one SSH round-trip and no large reads: the stamp is the ISO's size:mtime, not
// a checksum, so it costs nothing to compare on every run.
func (p *Phase) mirrorState(ctx context.Context, jumpIP string) (mirrorFresh, objectsReady bool, err error) {
	script := cobblerVars.Replace(`set -e
ISO="{{iso}}"
MIRROR="{{mirror}}"
STAMP="{{stamp}}"
fresh=0
if [ -f "$ISO" ] && [ -f "$STAMP" ] && [ -f "$MIRROR/casper/.tcp-patched" ] \
   && [ "$(cat "$STAMP")" = "$(stat -c '%s:%Y' "$ISO")" ]; then
    fresh=1
fi
objects=0
has_distro=0
has_profile=0
# cobbler distro report and cobbler profile report exit 0 even when the
# object does not exist (Cobbler 3.3 prints "No distro/profile found"), so
# their exit status cannot be used as an existence check.
if cobbler distro list 2>/dev/null | sed 's/^[[:space:]]*//' | grep -Fqx "{{distro}}"; then
    has_distro=1
fi
if cobbler profile list 2>/dev/null | sed 's/^[[:space:]]*//' | grep -Fqx "{{profile}}"; then
    has_profile=1
fi
if [ "$has_distro" = 1 ] && [ "$has_profile" = 1 ]; then
    objects=1
fi
echo "mirror=$fresh objects=$objects"`)

	out, stderr, code, runErr := p.pool.RunCommand(ctx, jumpIP, script)
	if runErr != nil || code != 0 {
		return false, false, fmt.Errorf("inspect Cobbler mirror state (exit %d): %v %s", code, runErr, strings.TrimSpace(stderr))
	}
	return strings.Contains(out, "mirror=1"), strings.Contains(out, "objects=1"), nil
}

// ensureMirror rebuilds the distro mirror from the ISO and patches the casper
// initrd. It only runs when mirrorState reports the mirror missing or stale.
func (p *Phase) ensureMirror(ctx context.Context, jumpIP string) error {
	script := cobblerVars.Replace(`set -e
ISO_FILE="{{iso}}"
MIRROR="{{mirror}}"
STAMP="{{stamp}}"
MOUNT_POINT="/mnt/ubuntu-24.04"
trap 'umount "$MOUNT_POINT" 2>/dev/null || true' EXIT
[ -f "$ISO_FILE" ] || { echo "ISO not found: $ISO_FILE" >&2; exit 1; }

# Systems reference the profile, so they have to go before it can be removed;
# 02-register-nodes recreates them. This path only runs when the mirror is
# missing or stale, so the removal is not part of the steady-state deploy.
cobbler system list 2>/dev/null | awk '{print $1}' | while read -r sys; do
    [ -n "$sys" ] && cobbler system remove --name="$sys" &>/dev/null || true
done
cobbler profile remove --name="{{profile}}" 2>/dev/null || true
cobbler distro remove --name="{{distro}}" 2>/dev/null || true

mkdir -p "$MOUNT_POINT" "$MIRROR"
if [ -f "$ISO_FILE" ]; then
    # mount/rsync failures must abort: an incomplete mirror breaks
    # 'cobbler distro add' or produces a PXE installer that never boots.
    mount -o loop "$ISO_FILE" "$MOUNT_POINT"
    # --delete keeps the mirror an exact copy: files removed from a newer ISO
    # must not survive and be served to PXE clients.
    rsync -a --delete "${MOUNT_POINT}/" "$MIRROR/"
    umount "$MOUNT_POINT"
fi

# Casper (BusyBox nfsmount) mounts the PXE root via NFSv3/UDP by default and
# ignores all command-line NFS options; concurrent clients then die in
# SQASHFS I/O errors and install-batches never sees SSH. The helper verifies
# the mirror (md5sum -c) and appends a cpio segment to casper/initrd that
# forces the mount over TCP (ro,tcp); a failure here must abort the phase.
install -m 0755 /root/.cms-cobbler-tpl/casper_initrd_tcp.sh /usr/local/bin/casper_initrd_tcp.sh
/usr/local/bin/casper_initrd_tcp.sh "$MIRROR"

# Stamp after the patch succeeded, so a failed run is rebuilt next time.
stat -c '%s:%Y' "$ISO_FILE" > "$STAMP"`)
	_, err := p.pool.RunScript(ctx, jumpIP, script)
	return err
}

// ensureProfile installs the autoinstall template and creates or updates the
// Cobbler distro/profile. It is idempotent: an existing profile is edited
// instead of removed and recreated.
func (p *Phase) ensureProfile(ctx context.Context, jumpIP string) error {
	script := cobblerVars.Replace(`set -e
mkdir -p /etc/cobbler/autoinstall_templates /var/lib/cobbler/templates
cp /root/.cms-cobbler-tpl/tpl_autoinstall.yaml /etc/cobbler/autoinstall_templates/ubuntu-24.04-autoinstall.yaml
cp /etc/cobbler/autoinstall_templates/ubuntu-24.04-autoinstall.yaml /var/lib/cobbler/templates/ubuntu-24.04-autoinstall.yaml

# cobbler distro report and cobbler profile report return exit 0 even when
# the object is missing, so use the list commands for existence checks.
distro_exists() {
    cobbler distro list 2>/dev/null | sed 's/^[[:space:]]*//' | grep -Fqx "{{distro}}"
}
profile_exists() {
    cobbler profile list 2>/dev/null | sed 's/^[[:space:]]*//' | grep -Fqx "{{profile}}"
}

if ! distro_exists; then
    cobbler distro add --name="{{distro}}" \
        --kernel="{{mirror}}/casper/vmlinuz" \
        --initrd="{{mirror}}/casper/initrd" \
        --breed=ubuntu
fi

if profile_exists; then
    cobbler profile edit --name="{{profile}}" \
        --distro="{{distro}}" \
        --autoinstall="ubuntu-24.04-autoinstall.yaml"
else
    cobbler profile add --name="{{profile}}" \
        --distro="{{distro}}" \
        --autoinstall="ubuntu-24.04-autoinstall.yaml" \
        --autoinstall-meta="hostname=default"
fi`)
	out, err := p.pool.RunScript(ctx, jumpIP, script)
	if err != nil {
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			return fmt.Errorf("%w\nStdout: %s", err, trimmed)
		}
		return err
	}
	return nil
}

func (p *Phase) syncCobbler(ctx context.Context, jumpIP string) error {
	logging.Info("Synchronizing Cobbler...")
	_, err := p.pool.RunScript(ctx, jumpIP, `set -e
cobbler mkloaders 2>/dev/null || true
cobbler sync`)
	return err
}

func (p *Phase) verifyCobbler(ctx context.Context, jumpIP string) error {
	services := []string{"cobblerd", "apache2", "tftpd-hpa", "isc-dhcp-server", "named", "nfs-kernel-server"}
	// A single `systemctl is-active` call checks every unit at once (one SSH
	// round-trip per poll instead of one per service) and exits non-zero while
	// any of them is inactive.
	cmd := "systemctl is-active " + strings.Join(services, " ")
	var out string
	err := retry.PollContext(ctx, retry.Config{MaxAttempts: 10, Interval: 1 * time.Second, Timeout: 30 * time.Second}, func(attemptCtx context.Context) (bool, error) {
		o, _, code, _ := p.pool.RunCommand(attemptCtx, jumpIP, cmd)
		out = o
		return code == 0, nil
	})
	if err != nil {
		var failed []string
		states := strings.Fields(strings.TrimSpace(out))
		for i, svc := range services {
			if i < len(states) && states[i] != "active" {
				failed = append(failed, fmt.Sprintf("%s (%s)", svc, states[i]))
			}
		}
		if len(failed) == 0 {
			return fmt.Errorf("cobbler verification failed: %w", err)
		}
		return fmt.Errorf("cobbler verification failed: inactive services: %s", strings.Join(failed, ", "))
	}
	return nil
}
