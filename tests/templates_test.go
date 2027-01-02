package tests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	cms "github.com/Aitor42/CMS-HA-Infrastructure"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"gopkg.in/yaml.v3"
)

func TestTemplates_EmbeddedNetworkXML(t *testing.T) {
	// The bridge and domain are rendered from config.yaml at deploy time, so
	// the embedded files keep placeholders; a hardcoded value here would make
	// network.*.bridge and network.*.domain silently ineffective.
	nets := []struct {
		file   string
		bridge string
		domain string
	}{
		{"templates/libvirt/internal-net.xml", "{{BRIDGE}}", "{{DOMAIN}}"},
		{"templates/libvirt/main-net.xml", "{{BRIDGE}}", "{{DOMAIN}}"},
	}

	for _, n := range nets {
		t.Run(n.file, func(t *testing.T) {
			data, err := cms.TemplatesFS.ReadFile(n.file)
			if err != nil {
				t.Fatalf("failed to read embedded template %s: %v", n.file, err)
			}
			content := string(data)
			if !strings.Contains(content, "stp='on'") {
				t.Errorf("template %s must enable STP (stp='on') for loop prevention", n.file)
			}
			if !strings.Contains(content, fmt.Sprintf("bridge name='%s'", n.bridge)) {
				t.Errorf("template %s missing the bridge placeholder", n.file)
			}
			if !strings.Contains(content, fmt.Sprintf("domain name='%s'", n.domain)) {
				t.Errorf("template %s missing the domain placeholder", n.file)
			}
		})
	}
}

func TestTemplates_EmbeddedCobblerAutoinstall(t *testing.T) {
	data, err := cms.TemplatesFS.ReadFile("templates/cobbler/ubuntu-24.04-autoinstall.yaml")
	if err != nil {
		t.Fatalf("failed to read embedded autoinstall template: %v", err)
	}

	content := string(data)
	if !strings.HasPrefix(content, "#cloud-config") {
		t.Errorf("autoinstall template must start with #cloud-config header")
	}
	expectedSections := []string{
		"autoinstall:",
		"identity:",
		"keyboard:",
		"late-commands:",
		"cblr/pub/authorized_keys",
		"nopxe",
	}
	for _, sec := range expectedSections {
		if !strings.Contains(content, sec) {
			t.Errorf("autoinstall template missing required directive: %s", sec)
		}
	}
}

func TestTemplates_CobblerRendersTheConfiguredNetwork(t *testing.T) {
	// These files are rendered by internal/phases/cobbler before upload. A
	// hardcoded lab address here would make network.*.cidr/gateway/domain in
	// config.yaml silently ineffective on the PXE path.
	files := map[string][]string{
		"templates/cobbler/dhcp.template": {
			"{{internal_network}}",
			"{{internal_netmask}}",
			"{{internal_gateway}}",
			"{{internal_domain}}",
			"{{internal_dhcp_start}}",
			"{{internal_dhcp_end}}",
			"{{jumpstart_ip}}",
			"{{main_network}}",
			"{{jumpstart_ip_main}}",
		},
		"templates/cobbler/settings-patch.py": {"{{jumpstart_ip}}"},
		"templates/cobbler/ubuntu-24.04-autoinstall.yaml": {
			"{{jumpstart_ip}}",
			"{{jumpstart_ip_main}}",
			"{{deploy_user}}",
		},
	}
	for file, wants := range files {
		data, err := cms.TemplatesFS.ReadFile(file)
		if err != nil {
			t.Fatalf("failed to read %s: %v", file, err)
		}
		content := string(data)
		for _, want := range wants {
			if !strings.Contains(content, want) {
				t.Errorf("%s is missing the %s placeholder", file, want)
			}
		}
		for _, unwanted := range []string{"192.168.10.10", "192.168.20.10", "192.168.10.0/24", "192.168.20.0/24", "/target/home/ubuntu"} {
			if strings.Contains(content, unwanted) {
				t.Errorf("%s hardcodes the default lab value %s", file, unwanted)
			}
		}
	}

	named, err := cms.TemplatesFS.ReadFile("templates/cobbler/named.template")
	if err != nil {
		t.Fatalf("failed to read named.template: %v", err)
	}
	if strings.Contains(string(named), "172.20.32.3") {
		t.Error("named.template must not forward to the hosted runner's private resolver")
	}
}

func TestTemplates_EmbeddedMonitoringConfigs(t *testing.T) {
	t.Run("prometheus.yml", func(t *testing.T) {
		// Puppet (role::monitor) is the single source of truth for the scrape
		// configuration; the monitoring phase only deploys the alert rules.
		data, err := os.ReadFile(repoFile(t, "puppet/modules/role/files/prometheus/prometheus.yml"))
		if err != nil {
			t.Fatalf("failed to read prometheus.yml: %v", err)
		}
		var parsed map[string]interface{}
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			t.Fatalf("prometheus.yml is not valid YAML: %v", err)
		}
		if _, ok := parsed["scrape_configs"]; !ok {
			t.Error("prometheus.yml missing scrape_configs")
		}
		if _, ok := parsed["rule_files"]; !ok {
			t.Error("prometheus.yml must load /etc/prometheus/alert-rules.yml via rule_files")
		}
		if !strings.Contains(string(data), "job_name: 'etcd'") {
			t.Error("prometheus.yml missing the etcd job (required by the EtcdNoQuorum alert)")
		}
		if _, ok := parsed["alerting"]; !ok {
			t.Error("prometheus.yml must configure alerting (Alertmanager)")
		}
		if !strings.Contains(string(data), "localhost:9093") {
			t.Error("prometheus.yml must forward alerts to Alertmanager on localhost:9093")
		}
	})

	t.Run("alertmanager.yml", func(t *testing.T) {
		// Deployed by Puppet (role::monitor) to /etc/prometheus/alertmanager.yml.
		data, err := os.ReadFile(repoFile(t, "puppet/modules/role/files/prometheus/alertmanager.yml"))
		if err != nil {
			t.Fatalf("failed to read alertmanager.yml: %v", err)
		}
		var parsed map[string]interface{}
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			t.Fatalf("alertmanager.yml is not valid YAML: %v", err)
		}
		if _, ok := parsed["route"]; !ok {
			t.Error("alertmanager.yml missing a route")
		}
		receivers, ok := parsed["receivers"].([]interface{})
		if !ok || len(receivers) == 0 {
			t.Error("alertmanager.yml must define at least one receiver")
		}
	})

	t.Run("monitor.pp deploys alertmanager", func(t *testing.T) {
		data, err := os.ReadFile(repoFile(t, "puppet/modules/role/manifests/monitor.pp"))
		if err != nil {
			t.Fatalf("failed to read monitor.pp: %v", err)
		}
		manifest := string(data)
		for _, want := range []string{
			"package { 'prometheus-alertmanager'",
			"/etc/prometheus/alertmanager.yml",
			"service { 'prometheus-alertmanager'",
		} {
			if !strings.Contains(manifest, want) {
				t.Errorf("monitor.pp missing Alertmanager wiring: %q", want)
			}
		}
	})

	t.Run("alert-rules.yml", func(t *testing.T) {
		data, err := cms.TemplatesFS.ReadFile("templates/monitoring/alert-rules.yml")
		if err != nil {
			t.Fatalf("failed to read alert-rules.yml: %v", err)
		}
		var parsed map[string]interface{}
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			t.Fatalf("alert-rules.yml is not valid YAML: %v", err)
		}
		if _, ok := parsed["groups"]; !ok {
			t.Error("alert-rules.yml missing groups")
		}
		for _, alert := range []string{"EtcdNoQuorum", "DRBDPeerDown", "DRBDSplitBrain", "KeepalivedState", "ProbeLatencyHigh"} {
			if !strings.Contains(string(data), "alert: "+alert) {
				t.Errorf("alert-rules.yml missing the %s alert", alert)
			}
		}
	})

	t.Run("alert-rules.yml reads the metrics the exporters expose", func(t *testing.T) {
		data, err := cms.TemplatesFS.ReadFile("templates/monitoring/alert-rules.yml")
		if err != nil {
			t.Fatalf("failed to read alert-rules.yml: %v", err)
		}
		rules := string(data)

		// `up{job=...}` is the scrape health of the exporter, not of the
		// service it monitors: nginx_up/mysql_up/apache_up stay 1 while the
		// daemon is down. Assert the service metric is part of each alert.
		for _, want := range []string{
			"max(mysql_up) == 0 or absent(mysql_up)",
			"nginx_up == 0 or up{job=\"nginx\"} == 0",
			"apache_up == 0 or up{job=\"apache\"} == 0",
		} {
			if !strings.Contains(rules, want) {
				t.Errorf("alert-rules.yml does not check the service health metric: %q", want)
			}
		}

		// blackbox exports probe_duration_seconds as a gauge (there is no
		// _bucket series), and covers the frontend probes with a second job.
		if strings.Contains(rules, "probe_duration_seconds_bucket") {
			t.Error("alert-rules.yml uses the nonexistent probe_duration_seconds_bucket series")
		}
		if !strings.Contains(rules, `probe_duration_seconds{job=~"blackbox.*"}`) {
			t.Error("ProbeLatencyHigh does not cover every blackbox job")
		}
		if !strings.Contains(rules, `probe_success{job=~"blackbox.*"}`) {
			t.Error("BlackboxProbeFailed does not cover every blackbox job")
		}
		if !strings.Contains(rules, "probe_http_status_code") {
			t.Error("the 5xx alert must use a status code the exporters actually expose")
		}
		if strings.Contains(rules, `nginx_http_requests_total{status`) {
			t.Error("nginx_http_requests_total has no status label; the 5xx rate cannot be derived from it")
		}
	})

	t.Run("cms-smoke.js rejects transport errors with status 0", func(t *testing.T) {
		data, err := cms.TemplatesFS.ReadFile("templates/traffic/cms-smoke.js")
		if err != nil {
			t.Fatalf("read cms-smoke.js: %v", err)
		}
		src := string(data)
		if strings.Contains(src, "=> r.status < 400") {
			t.Fatal("cms-smoke.js uses `r.status < 400` which treats k6 transport errors (status === 0) as successes")
		}
		if strings.Count(src, "r.status >= 200 && r.status < 400") < 2 {
			t.Fatal("cms-smoke.js must require `r.status >= 200 && r.status < 400` in both browse and login checks")
		}
	})

	t.Run("prometheus.yml scrapes mysqld_exporter on all three masters", func(t *testing.T) {
		data, err := os.ReadFile("../puppet/modules/role/files/prometheus/prometheus.yml")
		if err != nil {
			t.Fatalf("read prometheus.yml: %v", err)
		}
		prom := string(data)
		for _, want := range []string{"192.168.10.11:9104", "192.168.10.12:9104", "192.168.10.16:9104"} {
			if !strings.Contains(prom, want) {
				t.Errorf("prometheus.yml missing mysql target %s", want)
			}
		}
		if strings.Contains(prom, "192.168.10.13:9104") {
			t.Error("prometheus.yml targets worker1 (192.168.10.13:9104) instead of master3 (192.168.10.16:9104)")
		}
	})
}

func TestTemplates_NoDuplicatedMonitoringConfig(t *testing.T) {
	// Monitoring configuration lives in exactly one place (the Puppet role
	// files). templates/monitoring/ must only carry the alert rules the
	// monitoring phase deploys; any other file would silently drift from the
	// Puppet copy that actually lands on the node.
	entries, err := os.ReadDir(repoFile(t, "templates/monitoring"))
	if err != nil {
		t.Fatalf("failed to read templates/monitoring: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "alert-rules.yml" {
		t.Fatalf("templates/monitoring must contain only alert-rules.yml, got %v", names)
	}
}

func TestTemplates_EmbeddedNginxConfig(t *testing.T) {
	data, err := cms.TemplatesFS.ReadFile("templates/nginx/cms-lb.conf")
	if err != nil {
		t.Fatalf("failed to read cms-lb.conf: %v", err)
	}
	content := string(data)
	expectedDirectives := []string{
		"upstream cms_backend",
		"proxy_pass",
		"listen 80",
		"listen 443 ssl",
	}
	for _, dir := range expectedDirectives {
		if !strings.Contains(content, dir) {
			t.Errorf("cms-lb.conf missing expected directive: %s", dir)
		}
	}
}

func TestTemplates_NginxConfigCopiesAreIdentical(t *testing.T) {
	// templates/nginx/cms-lb.conf is embedded in the binary but only the
	// Puppet fileserver copy is deployed. Keeping two hand-maintained copies
	// meant an edit to the embedded one silently did nothing; fail loudly when
	// they drift instead of relying on review.
	embedded, err := cms.TemplatesFS.ReadFile("templates/nginx/cms-lb.conf")
	if err != nil {
		t.Fatalf("failed to read embedded cms-lb.conf: %v", err)
	}
	deployed, err := os.ReadFile(repoFile(t, "puppet/modules/role/files/nginx/cms-lb.conf"))
	if err != nil {
		t.Fatalf("failed to read deployed cms-lb.conf: %v", err)
	}
	if string(embedded) != string(deployed) {
		t.Error("templates/nginx/cms-lb.conf and the Puppet cms-lb.conf have drifted; the deployed copy is the one that matters")
	}
}

func TestTemplates_NginxAvoidsPreforkKeepaliveMismatch(t *testing.T) {
	// Apache frontends run mpm_prefork capped at MaxRequestWorkers 4 with a
	// short KeepAliveTimeout. Pooling upstream keepalive connections in nginx
	// pins prefork workers idle and races Apache's socket close (502 in ~4ms).
	data, err := cms.TemplatesFS.ReadFile("templates/nginx/cms-lb.conf")
	if err != nil {
		t.Fatalf("failed to read cms-lb.conf: %v", err)
	}
	var activeLines []string
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = line[:idx]
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			activeLines = append(activeLines, trimmed)
		}
	}
	content := strings.Join(activeLines, "\n")
	for _, forbidden := range []string{
		"keepalive ",
		"keepalive_requests",
		"keepalive_timeout",
		`proxy_set_header Connection ""`,
		"non_idempotent",
	} {
		if strings.Contains(content, forbidden) {
			t.Errorf("cms-lb.conf active directives must not contain %q", forbidden)
		}
	}
	for _, want := range []string{
		"client_max_body_size 32m;",
		"gzip on;",
		"proxy_http_version 1.1;",
		`proxy_set_header Connection "close";`,
		"proxy_connect_timeout 5s;",
		"proxy_read_timeout 60s;",
		"proxy_next_upstream error timeout invalid_header http_502 http_503;",
		"proxy_next_upstream_tries 2;",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("cms-lb.conf active directives missing expected directive %q", want)
		}
	}
}

// puppetStringParam returns the default of a `String $name = '...'` class
// parameter from a Puppet manifest.
func puppetStringParam(t *testing.T, manifest, name string) string {
	t.Helper()
	prefix := "String $" + name
	for _, line := range strings.Split(manifest, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		_, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("cannot parse Puppet parameter %s from %q", name, line)
		}
		value = strings.TrimSpace(value)
		value = strings.TrimSuffix(value, ",")
		if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
			t.Fatalf("Puppet parameter %s is not a single-quoted string: %q", name, value)
		}
		return value[1 : len(value)-1]
	}
	t.Fatalf("Puppet parameter %s not found", name)
	return ""
}

// TestTemplates_PuppetRolesReadTopologyFromHiera keeps the manifests free of
// the default lab's addresses and account. The phase generates site.pp and
// data/common.yaml from config.yaml; a role that hardcodes a CIDR, the deploy
// user or a node address would silently keep the default topology on a custom
// deployment (and, for the deploy user, undo the ssh.user fix).
func TestTemplates_PuppetRolesReadTopologyFromHiera(t *testing.T) {
	hiera, err := os.ReadFile(repoFile(t, "puppet/hiera.yaml"))
	if err != nil {
		t.Fatalf("failed to read puppet/hiera.yaml: %v", err)
	}
	for _, want := range []string{"version: 5", "datadir: data", "path: \"common.yaml\""} {
		if !strings.Contains(string(hiera), want) {
			t.Errorf("puppet/hiera.yaml is missing %q", want)
		}
	}

	raw, err := os.ReadFile(repoFile(t, "puppet/data/common.yaml"))
	if err != nil {
		t.Fatalf("failed to read puppet/data/common.yaml: %v", err)
	}
	var data map[string]string
	if err := yaml.Unmarshal(raw, &data); err != nil {
		t.Fatalf("puppet/data/common.yaml is not valid YAML: %v", err)
	}
	for _, key := range []string{
		"cms_ha::deploy_user",
		"cms_ha::jumpstart_ip",
		"cms_ha::jumpstart_ip_main",
		"cms_ha::internal_cidr",
		"cms_ha::main_cidr",
		"cms_ha::main_vip",
		"cms_ha::monitor_ip",
		"cms_ha::storage_ip",
		"cms_ha::hosts_content",
	} {
		if data[key] == "" {
			t.Errorf("puppet/data/common.yaml is missing %s", key)
		}
	}

	lookups := map[string][]string{
		"base.pp":         {"cms_ha::deploy_user", "cms_ha::jumpstart_ip", "cms_ha::monitor_ip", "cms_ha::hosts_content"},
		"jumpstart.pp":    {"cms_ha::internal_cidr", "cms_ha::main_cidr", "cms_ha::jumpstart_ip", "cms_ha::jumpstart_ip_main"},
		"router.pp":       {"cms_ha::internal_cidr", "cms_ha::main_cidr", "cms_ha::main_vip", "cms_ha::monitor_ip"},
		"storage.pp":      {"cms_ha::main_cidr"},
		"cms_frontend.pp": {"cms_ha::storage_ip", "cms_ha::monitor_ip"},
		"monitor.pp":      {"cms_ha::internal_cidr"},
		"k3s_master.pp":   {"cms_ha::internal_cidr", "cms_ha::monitor_ip"},
		"k3s_worker.pp":   {"cms_ha::internal_cidr"},
		"loadbalancer.pp": {"cms_ha::main_cidr", "cms_ha::monitor_ip"},
	}
	for file, keys := range lookups {
		content := string(mustRead(t, "puppet/modules/role/manifests/"+file))
		for _, key := range keys {
			if !strings.Contains(content, "lookup('"+key+"'") {
				t.Errorf("%s does not read %s from Hiera", file, key)
			}
		}
	}

	forbidden := map[string][]string{
		"base.pp": {
			"Defaults:ubuntu",
			"server 192.168.10.10",
			"192.168.10.20   internal-monitor",
		},
		"jumpstart.pp":    {"allow in on enp1s0", "allow in on enp2s0", "allow from 192.168.10.0/24"},
		"router.pp":       {"from 192.168.20.0/24 to any", "to 192.168.20.100 port", "from 192.168.10.20"},
		"storage.pp":      {"/srv/nfs/wp-uploads 192.168.20.0/24", "from 192.168.20.0/24 to any"},
		"cms_frontend.pp": {"device  => '192.168.10.15:", "from 192.168.10.20 to any port 9117"},
		"monitor.pp":      {"from 192.168.10.0/24"},
		"k3s_master.pp":   {"from 192.168.10.0/24", "from 192.168.10.20"},
		"k3s_worker.pp":   {"from 192.168.10.0/24"},
		"loadbalancer.pp": {
			"$lb_is_master = $facts['networking']['hostname']",
			"${vip}/24",
			"from 192.168.10.20 to any port 9113",
			"from 192.168.20.0/24 proto vrrp",
		},
	}
	for file, needles := range forbidden {
		content := string(mustRead(t, "puppet/modules/role/manifests/"+file))
		for _, needle := range needles {
			if strings.Contains(content, needle) {
				t.Errorf("%s still hardcodes %q instead of reading the generated topology", file, needle)
			}
		}
	}

	// The keepalived MASTER must follow the configured LB order, not the
	// default "main-lb1" hostname.
	lb := string(mustRead(t, "puppet/modules/role/manifests/loadbalancer.pp"))
	for _, want := range []string{"Boolean $is_master", "$lb_is_master = $is_master"} {
		if !strings.Contains(lb, want) {
			t.Errorf("loadbalancer.pp is missing %q", want)
		}
	}
}

func mustRead(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, rel))
	if err != nil {
		t.Fatalf("failed to read %s: %v", rel, err)
	}
	return data
}

func TestTemplates_NginxConfigMatchesLabConfig(t *testing.T) {
	// The vhost, upstream pool and keepalived addresses are duplicated in
	// Puppet because it has no access to config.yaml. Pin the copies to both
	// shipped configurations so a topology edit cannot leave nginx proxying to
	// an address that no longer exists.
	conf, err := os.ReadFile(repoFile(t, "puppet/modules/role/files/nginx/cms-lb.conf"))
	if err != nil {
		t.Fatalf("failed to read cms-lb.conf: %v", err)
	}
	manifest, err := os.ReadFile(repoFile(t, "puppet/modules/role/manifests/loadbalancer.pp"))
	if err != nil {
		t.Fatalf("failed to read loadbalancer.pp: %v", err)
	}
	pp := string(manifest)

	for _, path := range []string{"config.yaml", "config.ci.yaml"} {
		t.Run(path, func(t *testing.T) {
			cfg, err := config.Load(repoFile(t, path))
			if err != nil {
				t.Fatalf("load %s: %v", path, err)
			}
			if len(cfg.Nodes.CMSFrontends) == 0 || len(cfg.Nodes.LBs) < 2 {
				t.Fatalf("%s does not define the expected frontends/balancers", path)
			}
			vhost := cfg.TrafficVHost()
			for _, cmsNode := range cfg.Nodes.CMSFrontends {
				if !strings.Contains(string(conf), "server "+cmsNode.IP+" ") {
					t.Errorf("cms-lb.conf has no upstream for %s (%s)", cmsNode.Name, cmsNode.IP)
				}
			}
			if !strings.Contains(string(conf), "server_name "+vhost+";") {
				t.Errorf("cms-lb.conf does not serve the configured vhost %q", vhost)
			}

			want := map[string]string{
				"cms_vhost": vhost,
				"vip":       cfg.LBVIP(),
				"master_ip": cfg.Nodes.LBs[0].IP,
				"backup_ip": cfg.Nodes.LBs[1].IP,
			}
			for name, value := range want {
				if got := puppetStringParam(t, pp, name); got != value {
					t.Errorf("role::loadbalancer $%s = %q, want %q from %s", name, got, value, path)
				}
			}
		})
	}

	// The bootstrap certificate is what nginx serves before the PKI phase, so
	// it must cover the same names as the CA-issued certificate; otherwise the
	// nginx phase's HTTPS probe would be the only thing that ever noticed.
	if !strings.Contains(pp, "subjectAltName=DNS:${cms_vhost},IP:${vip},IP:${master_ip},IP:${backup_ip}") {
		t.Error("the bootstrap certificate does not include the vhost, VIP and balancer SANs")
	}
}

func TestTemplates_KeepalivedMetricsUsesTheConfiguredVIP(t *testing.T) {
	service, err := os.ReadFile(repoFile(t, "puppet/modules/role/files/cms-ha/cms-keepalived-metrics.service"))
	if err != nil {
		t.Fatalf("failed to read cms-keepalived-metrics.service: %v", err)
	}
	unit := string(service)
	if strings.Contains(unit, "192.168.20.100") {
		t.Error("cms-keepalived-metrics.service still hardcodes the VIP; it must come from /etc/default/cms-keepalived-metrics")
	}
	for _, want := range []string{
		"EnvironmentFile=/etc/default/cms-keepalived-metrics",
		"ExecStart=/usr/local/bin/cms-keepalived-metrics.sh",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("cms-keepalived-metrics.service is missing %q", want)
		}
	}
}

func TestTemplates_KeepalivedMetricsFailsClosedWithoutVIP(t *testing.T) {
	script := repoFile(t, "puppet/modules/role/files/cms-ha/cms-keepalived-metrics.sh")
	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("failed to read cms-keepalived-metrics.sh: %v", err)
	}
	if strings.Contains(string(data), "192.168.20.100") {
		t.Error("cms-keepalived-metrics.sh still has a hardcoded VIP fallback; a stale address would publish a permanent 'nobody is MASTER'")
	}

	// A missing CMS_VIP must fail loudly. Falling back to a built-in address
	// would hide a broken /etc/default file behind a plausible metric.
	cmd := exec.Command("bash", script)
	cmd.Env = keepalivedMetricsEnv(t, "")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("script exited 0 without a VIP; output:\n%s", out)
	}
	if !strings.Contains(string(out), "CMS_VIP") {
		t.Errorf("script error does not mention CMS_VIP: %s", out)
	}

	// With an explicit VIP the publisher writes the textfile series and marks
	// the address as absent when this host does not hold it.
	dir := t.TempDir()
	cmd = exec.Command("bash", script, "192.0.2.1")
	cmd.Env = keepalivedMetricsEnv(t, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed with a VIP: %v\n%s", err, out)
	}
	body, err := os.ReadFile(filepath.Join(dir, "cms_keepalived.prom"))
	if err != nil {
		t.Fatalf("metrics textfile was not written: %v", err)
	}
	if !strings.Contains(string(body), "cms_keepalived_vip_present 0") {
		t.Errorf("metrics do not report the VIP as absent on this host:\n%s", body)
	}
}

// keepalivedMetricsEnv returns the current environment without any inherited
// CMS_VIP/CMS_TEXTFILE_DIR, so the script under test only sees what the test
// sets.
func keepalivedMetricsEnv(t *testing.T, textfileDir string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CMS_VIP=") || strings.HasPrefix(kv, "CMS_TEXTFILE_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	if textfileDir != "" {
		env = append(env, "CMS_TEXTFILE_DIR="+textfileDir)
	}
	return env
}

func TestTemplates_CasperHelperSingleSource(t *testing.T) {
	// The helper that forces casper's NFS-over-TCP mount must exist as a single
	// canonical copy (templates/cobbler/, embedded in the binary and uploaded by
	// the Go phase). The removed v1 suite had a second copy that drifted from it.
	data, err := cms.TemplatesFS.ReadFile("templates/cobbler/casper_initrd_tcp.sh")
	if err != nil {
		t.Fatalf("failed to read embedded casper helper: %v", err)
	}
	if !strings.HasPrefix(string(data), "#!/usr/bin/env bash") {
		t.Error("casper helper must be a bash script")
	}
	if !strings.Contains(string(data), "070701") {
		t.Error("casper helper is missing its cpio parser")
	}
}
