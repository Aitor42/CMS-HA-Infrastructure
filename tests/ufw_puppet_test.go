package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestUFWPuppetChecksMatchTheSingleLinePolicyOutput guards two idempotency
// regressions that only show up as every Puppet run re-applying a default
// policy: ufw prints the three defaults on one line, so only the incoming
// policy is prefixed with "Default:".
func TestUFWPuppetChecksMatchTheSingleLinePolicyOutput(t *testing.T) {
	base := readRepoFile(t, "puppet/modules/role/manifests/base.pp")
	if strings.Contains(base, `grep -q "Default: allow (outgoing)"`) {
		t.Error("base.pp matches a prefixed outgoing policy that ufw never prints")
	}
	if !strings.Contains(base, `grep -q "allow (outgoing)"`) {
		t.Error("base.pp does not check the outgoing policy token")
	}

	router := readRepoFile(t, "puppet/modules/role/manifests/router.pp")
	if strings.Contains(router, `grep -q "Default: deny (routed)"`) {
		t.Error("router.pp matches a prefixed routed policy that ufw never prints")
	}
	if !strings.Contains(router, `grep -q "deny (routed)"`) {
		t.Error("router.pp does not check the routed policy token")
	}
}

// TestNATRulesAreRenderedFromConfiguration keeps the router's DNAT/MASQUERADE
// targets tied to the configured networks. A hardcoded VIP or subnet is a
// silent breakage for any deployment that changes network.*.cidr or
// network.main.vip.
func TestNATRulesAreRenderedFromConfiguration(t *testing.T) {
	nat := readRepoFile(t, "templates/ufw/nat-rules")
	for _, placeholder := range []string{"${WAN_IF}", "${INTERNAL_CIDR}", "${MAIN_CIDR}", "${LB_VIP}"} {
		if !strings.Contains(nat, placeholder) {
			t.Errorf("templates/ufw/nat-rules is missing placeholder %s", placeholder)
		}
	}
	for _, hardcoded := range []string{"192.168.10.0/24", "192.168.20.0/24", "192.168.20.100"} {
		if strings.Contains(nat, hardcoded) {
			t.Errorf("templates/ufw/nat-rules still hardcodes %s", hardcoded)
		}
	}
}

// TestJumpstartUFWScopesProvisioningServices prevents the provisioning server
// from regressing to "allow <port> from anywhere". DHCP is the one exception:
// its clients source from 0.0.0.0, so it is scoped to the two provisioning
// interfaces instead of a source CIDR.
func TestJumpstartUFWScopesProvisioningServices(t *testing.T) {
	jumpstart := readRepoFile(t, "puppet/modules/role/manifests/jumpstart.pp")
	for _, line := range strings.Split(jumpstart, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, "/usr/sbin/ufw allow ") {
			continue
		}
		if strings.Contains(trimmed, " from ") || strings.Contains(trimmed, " in on ") {
			continue
		}
		t.Errorf("jumpstart.pp still opens a provisioning port to any source: %s", trimmed)
	}
	for _, want := range []string{
		"$provisioning_sources = [$internal_cidr, $main_cidr]",
		"ufw-remove-public-provisioning-rules",
		// The interface is resolved from the configured address instead of
		// assuming the libvirt NIC order.
		"lookup('cms_ha::internal_cidr'",
		"lookup('cms_ha::main_cidr'",
		"ufw allow in on ${internal_iface} to any port 67 proto udp",
		"ufw allow in on ${main_iface} to any port 67 proto udp",
	} {
		if !strings.Contains(jumpstart, want) {
			t.Errorf("jumpstart.pp is missing %q", want)
		}
	}
}

func TestStorageExportSquashesRoot(t *testing.T) {
	storage := readRepoFile(t, "puppet/modules/role/manifests/storage.pp")
	if strings.Contains(storage, "no_root_squash") {
		t.Error("storage.pp still exports WordPress uploads with no_root_squash")
	}
	if !strings.Contains(storage, "all_squash,anonuid=33,anongid=33") {
		t.Error("storage.pp does not map NFS clients to www-data")
	}
}

func TestWordPressDeployPreservesUploadsAndConfig(t *testing.T) {
	cms := readRepoFile(t, "puppet/modules/role/manifests/cms_frontend.pp")
	if strings.Contains(cms, "rm -rf /var/www/html/*") {
		t.Error("cms_frontend.pp still deletes the whole WordPress tree before deploying")
	}
	if !strings.Contains(cms, "/bin/cp -a /var/lib/cms-ha/wordpress/. /var/www/html/") {
		t.Error("cms_frontend.pp no longer deploys WordPress by copying over the existing tree from root-owned staging")
	}
}

// TestWordPressDefaultIndexRemovalIsIndependentOfDeployGuard guards the upgrade
// path: wordpress-deploy is guarded by creates, so removing Apache's default
// index.html inside that command only works on a fresh node. On an existing
// node the whole exec is skipped and the "It works" page keeps shadowing
// WordPress. The removal must be its own idempotent resource that still runs
// after the apache2 package may have (re)created the file.
func TestWordPressDefaultIndexRemovalIsIndependentOfDeployGuard(t *testing.T) {
	cms := readRepoFile(t, "puppet/modules/role/manifests/cms_frontend.pp")

	deploy := puppetResourceBlock(t, cms, "exec { 'wordpress-deploy':")
	if strings.Contains(deploy, "/var/www/html/index.html") {
		t.Error("wordpress-deploy still removes index.html behind its creates guard; an upgrade re-run would skip it")
	}

	removal := puppetResourceBlock(t, cms, "file { '/var/www/html/index.html':")
	if !strings.Contains(removal, "ensure  => absent") && !strings.Contains(removal, "ensure => absent") {
		t.Error("index.html removal is not an idempotent ensure => absent file resource")
	}
	if !strings.Contains(removal, "Package['apache2']") {
		t.Error("index.html removal does not run after the apache2 package can recreate it")
	}
}

func TestPuppetManifestStabilityContracts(t *testing.T) {
	t.Run("router route rules are ordered before ufw-default-deny-forward and ufw-enable", func(t *testing.T) {
		router := readRepoFile(t, "puppet/modules/role/manifests/router.pp")
		denyFwd := puppetResourceBlock(t, router, "exec { 'ufw-default-deny-forward':")
		if !strings.Contains(denyFwd, "before  => Exec['ufw-enable']") {
			t.Error("ufw-default-deny-forward must run before Exec['ufw-enable']")
		}
		for _, header := range []string{
			"exec { 'ufw-route-main-to-wan':",
			"exec { 'ufw-route-internal-to-wan':",
			"exec { 'ufw-route-internal-to-main':",
			"exec { 'ufw-route-main-to-internal':",
			"exec { 'ufw-route-dnat-http':",
			"exec { 'ufw-route-dnat-https':",
		} {
			block := puppetResourceBlock(t, router, header)
			if !strings.Contains(block, "before  => [Exec['ufw-default-deny-forward'], Exec['ufw-enable']]") {
				t.Errorf("%s must run before Exec['ufw-default-deny-forward'] and Exec['ufw-enable']", header)
			}
		}
	})

	t.Run("jumpstart public cleanup ignores interface-scoped DHCP", func(t *testing.T) {
		jumpstart := readRepoFile(t, "puppet/modules/role/manifests/jumpstart.pp")
		block := puppetResourceBlock(t, jumpstart, "exec { 'ufw-remove-public-provisioning-rules':")
		var onlyif string
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "=>"); ok && strings.TrimSpace(k) == "onlyif" {
				onlyif = strings.Trim(strings.TrimSuffix(strings.TrimSpace(v), ","), "'")
			}
		}
		if onlyif == "" {
			t.Fatal("missing onlyif in ufw-remove-public-provisioning-rules")
		}
		// Unescape Puppet single-quote backslashes (\\ -> \).
		onlyif = strings.ReplaceAll(onlyif, `\\`, `\`)
		for _, tc := range []struct {
			line string
			want bool
		}{
			{"67/udp on enp1s0           ALLOW       Anywhere                   # DHCP internal", false},
			{"67/udp                     ALLOW       Anywhere", true},
			{"8140/tcp (v6)              ALLOW       Anywhere (v6)", true},
			{"8140/tcp                   ALLOW       192.168.10.0/24", false},
		} {
			cmd := strings.ReplaceAll(onlyif, "/usr/sbin/ufw status", "printf '%s\\n' '"+tc.line+"'")
			err := exec.Command("/bin/sh", "-c", cmd).Run()
			if err != nil {
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
					t.Fatalf("guard execution failed on %q: %v", tc.line, err)
				}
			}
			got := err == nil
			if got != tc.want {
				t.Errorf("jumpstart onlyif on %q = %v, want %v (cmd: %s)", tc.line, got, tc.want, cmd)
			}
		}
	})

	t.Run("wordpress stages in root-owned 0700 dir with safe tar flags and apt lock timeout", func(t *testing.T) {
		cms := readRepoFile(t, "puppet/modules/role/manifests/cms_frontend.pp")
		dl := puppetResourceBlock(t, cms, "exec { 'wordpress-download':")
		if !strings.Contains(dl, "/var/lib/cms-ha/wordpress-deployed") || !strings.Contains(dl, "/var/lib/cms-ha/wordpress-latest.tar.gz") {
			t.Error("wordpress-download must stage in /var/lib/cms-ha and guard on root-owned sentinel")
		}
		ex := puppetResourceBlock(t, cms, "exec { 'wordpress-extract':")
		if !strings.Contains(ex, "--no-same-owner --no-same-permissions") || !strings.Contains(ex, "/var/lib/cms-ha/wordpress-deployed") {
			t.Error("wordpress-extract must use --no-same-owner --no-same-permissions and guard on sentinel")
		}
		if strings.Contains(cms, "/usr/bin/flock -w 600 /var/lib/dpkg/lock-frontend") {
			t.Error("cms_frontend.pp must use apt-get DPkg::Lock::Timeout instead of flock")
		}
	})

	t.Run("loadbalancer vrrp_auth_pass fits VRRPv2 8-byte limit, scopes VRRP and requires wget", func(t *testing.T) {
		lb := readRepoFile(t, "puppet/modules/role/manifests/loadbalancer.pp")
		if !strings.Contains(lb, "String $vrrp_auth_pass = 'cmshavip'") {
			t.Error("loadbalancer.pp vrrp_auth_pass default must be <= 8 bytes")
		}
		stepBlock := puppetResourceBlock(t, lb, "exec { 'install-step-cli':")
		if !strings.Contains(stepBlock, "Package['wget']") {
			t.Error("install-step-cli must require Package['wget']")
		}
		kaBlock := puppetResourceBlock(t, lb, "file { '/etc/keepalived/keepalived.conf':")
		if !strings.Contains(kaBlock, "mode    => '0600'") {
			t.Error("keepalived.conf must be mode 0600")
		}
		vrrpBlock := puppetResourceBlock(t, lb, "exec { 'ufw-lb-vrrp':")
		if !strings.Contains(vrrpBlock, "from ${lb_peer} proto vrrp") {
			t.Error("ufw-lb-vrrp must be scoped to ${lb_peer}")
		}
	})

	t.Run("common.yaml defines default cms_frontend_ips", func(t *testing.T) {
		common := readRepoFile(t, "puppet/data/common.yaml")
		if !strings.Contains(common, "cms_ha::cms_frontend_ips:") {
			t.Error("puppet/data/common.yaml must define cms_ha::cms_frontend_ips")
		}
	})

	t.Run("configure-mysqld-exporter uses go-ini raw quoting and configure-wordpress handles ); in password", func(t *testing.T) {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("python3 not available")
		}
		tmp := t.TempDir()
		exporterPath := repoFile(t, "puppet/modules/role/files/cms-ha/configure-mysqld-exporter.py")
		wpPath := repoFile(t, "puppet/modules/role/files/cms-ha/configure-wordpress.py")

		pyTest := `
import importlib.util, json, pathlib, sys
def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod

tmp = pathlib.Path(sys.argv[1])
exp = load("exp", sys.argv[2])
facts = tmp / "secrets.json"
facts.write_text(json.dumps({"cms_ha": {
    "database_exporter_password": 'p#s;s"w\\d',
    "database_password": "new'pass",
}}))
exp.FACTS = str(facts)
out = exp.expected_content()
assert 'password="""p#s;s"w\\d"""\n' in out, out
assert exp.ini_quote('has"""triple') == chr(96) + 'has"""triple' + chr(96)
for bad in ["has\nnewline", "has$dollar", 'both"""and' + chr(96)]:
    try:
        exp.ini_quote(bad)
        raise AssertionError(f"should reject {bad!r}")
    except ValueError:
        pass

wp = load("wp", sys.argv[3])
wp.FACTS = str(facts)
cfg = tmp / "wp-config.php"
cfg.write_text("<?php\ndefine( 'DB_PASSWORD', 'old);pass' );\ndefine( 'DB_HOST', 'localhost' );\n")
wp.WP_CONFIG = str(cfg)
wp.write_config = lambda content: cfg.write_text(content)
assert wp.configure_db(check_only=False) == 0
updated = cfg.read_text()
assert "define( 'DB_PASSWORD', 'new\\'pass' );" in updated, updated
assert "pass' );" not in updated.replace("define( 'DB_PASSWORD', 'new\\'pass' );", ""), updated
assert "define( 'DB_HOST', 'localhost' );" in updated, updated
`
		out, err := exec.Command("python3", "-B", "-c", pyTest, tmp, exporterPath, wpPath).CombinedOutput()
		if err != nil {
			t.Fatalf("python helper test failed: %v\n%s", err, out)
		}
		_ = filepath.Clean(tmp)
	})
}

func puppetResourceBlock(t *testing.T, manifest, header string) string {
	t.Helper()
	start := strings.Index(manifest, header)
	if start < 0 {
		t.Fatalf("manifest does not declare %s", header)
	}
	depth := 0
	for i := start; i < len(manifest); i++ {
		switch manifest[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return manifest[start : i+1]
			}
		}
	}
	t.Fatalf("unbalanced braces after %s", header)
	return ""
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}
