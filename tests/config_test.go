package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func TestConfig_LoadAndNodeSpecs(t *testing.T) {
	yamlContent := `
vm:
  storage_dir: "~/vm_storage"
  libvirt_uri: "qemu:///system"

ssh:
  private_key: "~/.ssh/` + testutil.FakeSecret("id") + `"
  connect_timeout: 10s

network:
  internal:
    cidr: "192.168.10.0/24"
    gateway: "192.168.10.1"
    domain: "internal.local"
    bridge: "virbr-int"
  main:
    cidr: "192.168.20.0/24"
    gateway: "192.168.20.1"
    domain: "main.local"
    bridge: "virbr-main"
    vip: "192.168.20.100"

nodes:
  router:
    name: "ufw-router"
    ip: "192.168.10.1"
    mac: "52:54:00:10:01:02"
    ram_install_mb: 3072
    ram_final_mb: 768
    vcpus: 1
    disk_gb: 5
  jumpstart:
    name: "jumpstart"
    ip: "192.168.10.10"
    ip_main: "192.168.20.10"
    mac_internal: "52:54:00:10:00:01"
    mac_main: "52:54:00:10:02:0a"
    ram_install_mb: 3072
    ram_final_mb: 2048
    vcpus: 2
    disk_gb: 30
  masters:
    - name: "internal-master1"
      ip: "192.168.10.11"
      mac: "52:54:00:10:01:11"
      ram_install_mb: 4096
      ram_final_mb: 1024
      vcpus: 1
      disk_gb: 8
      drbd_disk_gb: 3
    - name: "internal-master2"
      ip: "192.168.10.12"
      mac: "52:54:00:10:01:12"
      ram_install_mb: 4096
      ram_final_mb: 1024
      vcpus: 1
      disk_gb: 8
      drbd_disk_gb: 3
    - name: "internal-master3"
      ip: "192.168.10.16"
      mac: "52:54:00:10:01:16"
      ram_install_mb: 4096
      ram_final_mb: 1024
      vcpus: 1
      disk_gb: 8
  workers:
    - name: "internal-worker1"
      ip: "192.168.10.13"
      mac: "52:54:00:10:01:13"
      ram_install_mb: 4096
      ram_final_mb: 768
      vcpus: 1
      disk_gb: 8
  storage:
    name: "internal-storage"
    ip: "192.168.10.15"
    mac: "52:54:00:10:01:15"
    ram_install_mb: 3072
    ram_final_mb: 1024
    vcpus: 1
    disk_gb: 8
  monitor:
    name: "internal-monitor"
    ip: "192.168.10.20"
    mac: "52:54:00:10:01:10"
    ram_install_mb: 3072
    ram_final_mb: 1024
    vcpus: 1
    disk_gb: 4
  lbs:
    - name: "main-lb1"
      ip: "192.168.20.103"
      mac: "52:54:00:10:02:67"
      ram_install_mb: 3072
      ram_final_mb: 768
      vcpus: 1
      disk_gb: 4
    - name: "main-lb2"
      ip: "192.168.20.104"
      mac: "52:54:00:10:02:68"
      ram_install_mb: 3072
      ram_final_mb: 768
      vcpus: 1
      disk_gb: 4
  cms_frontends:
    - name: "main-cms1"
      ip: "192.168.20.101"
      mac: "52:54:00:10:02:65"
      ram_install_mb: 3072
      ram_final_mb: 1024
      vcpus: 1
      disk_gb: 4
  hotdesks:
    count: 2
    max: 8
    ram_install_mb: 3072
    ram_final_mb: 768
    vcpus: 1
    disk_gb: 3
    base_ip_octet: 201

database:
  name: "wordpress"
  user: "wp_user"
  password: "` + testutil.FakeSecret("database") + `"
  root_password: "mysqlrootpass"
  port: 30306

monitoring:
  exporters:
    nginx_version: "1.4.1"
    apache_version: "1.0.9"
    mysqld_version: "0.16.0"

pki:
  ca_port: 8443
  provisioner_password: "` + testutil.FakeSecret("provisioner") + `"
  step_version: "0.27.5"
  step_ca_version: "0.27.5"
  domain: "ca.internal.local"

deploy:
  ssh_timeout: 600s
  stagger_delay: 5s
`
	tmpFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(tmpFile, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	cfg, err := config.Load(tmpFile)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Database.Name != "wordpress" {
		t.Errorf("expected DB name wordpress, got %s", cfg.Database.Name)
	}

	// Verify path expansion (no raw ~)
	if cfg.VM.StorageDir == "~/vm_storage" {
		t.Errorf("expected tilde expansion in StorageDir, got %s", cfg.VM.StorageDir)
	}

	internalNodes := cfg.InternalNodes()
	if len(internalNodes) != 8 {
		t.Errorf("expected 8 internal nodes, got %d", len(internalNodes))
	}

	mainNodes := cfg.MainNodes()
	if len(mainNodes) != 6 {
		t.Errorf("expected 6 main nodes, got %d", len(mainNodes))
	}

	allNodes := cfg.AllNodes()
	if len(allNodes) == 0 {
		t.Errorf("expected allNodes to be populated")
	}
}

// TestConfig_LegacyBatchModeFieldIsIgnored makes sure that removing the
// batch_mode field does not break config.yaml files that still carry it.
func TestConfig_LegacyBatchModeFieldIsIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
vm:
  storage_dir: "~/vm_storage"
ssh:
  private_key: "~/.ssh/` + testutil.FakeSecret("id") + `"
  batch_mode: true
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading a config with the removed batch_mode field failed: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected a non-nil config")
	}
}

func TestConfig_SecretsEncryption(t *testing.T) {
	pub, priv, err := config.GenerateKey()
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	if !strings.HasPrefix(pub, "age1pq1") || !strings.HasPrefix(priv, "AGE-SECRET-KEY-PQ-1") {
		t.Fatalf("expected post-quantum hybrid keypair, got public key %q", pub)
	}

	secret := "SuperSecretPassword123"
	encrypted, err := config.EncryptValue(secret, pub)
	if err != nil {
		t.Fatalf("failed to encrypt value: %v", err)
	}

	if !config.IsEncrypted(encrypted) {
		t.Fatalf("expected value to be marked as encrypted: %s", encrypted)
	}

	keyFile := filepath.Join(t.TempDir(), "age.key")
	if err := os.WriteFile(keyFile, []byte(priv), 0600); err != nil {
		t.Fatalf("failed to write key file: %v", err)
	}

	decrypted, err := config.DecryptValue(encrypted, keyFile)
	if err != nil {
		t.Fatalf("failed to decrypt value: %v", err)
	}

	if decrypted != secret {
		t.Fatalf("expected decrypted value %q, got %q", secret, decrypted)
	}
}

func TestConfig_JumpstartImageMode(t *testing.T) {
	cases := []struct {
		set  string
		want string
	}{
		{"", "iso"},
		{"iso", "iso"},
		{" Cloud ", "cloud"},
	}
	for _, tc := range cases {
		cfg := &config.Config{VM: config.VMConfig{JumpstartImage: tc.set}}
		if got := cfg.JumpstartImageMode(); got != tc.want {
			t.Errorf("JumpstartImageMode(%q) = %q, want %q", tc.set, got, tc.want)
		}
	}
}

func TestConfig_ClientProvisioningMode(t *testing.T) {
	cases := []struct {
		set  string
		want string
	}{
		{"", "pxe"},
		{"pxe", "pxe"},
		{" Cloud ", "cloud"},
	}
	for _, tc := range cases {
		cfg := &config.Config{VM: config.VMConfig{Provisioning: tc.set}}
		if got := cfg.ClientProvisioningMode(); got != tc.want {
			t.Errorf("ClientProvisioningMode(%q) = %q, want %q", tc.set, got, tc.want)
		}
	}
}

func TestConfig_RuntimeRAMMB(t *testing.T) {
	cases := []struct {
		name string
		node config.NodeDetail
		want int
	}{
		{"final wins", config.NodeDetail{RAMInstallMB: 3072, RAMFinalMB: 1024}, 1024},
		{"install fallback", config.NodeDetail{RAMInstallMB: 3072}, 3072},
		{"zero fallback", config.NodeDetail{}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.node.RuntimeRAMMB(); got != tc.want {
				t.Errorf("RuntimeRAMMB() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestConfig_Validate(t *testing.T) {
	validCfg := func() *config.Config {
		return &config.Config{
			VM: config.VMConfig{
				StorageDir: "/var/lib/libvirt/images",
			},
			Network: config.NetworkConfig{
				Internal: config.NetworkDetail{CIDR: "192.168.10.0/24"},
				Main:     config.NetworkDetail{CIDR: "192.168.20.0/24", VIP: "192.168.20.100"},
			},
			Nodes: config.NodesConfig{
				Router:    config.NodeDetail{Name: "ufw-router", IP: "192.168.10.1"},
				Jumpstart: config.NodeDetail{Name: "jumpstart", IP: "192.168.10.10"},
				Masters: []config.NodeDetail{
					{Name: "master1", IP: "192.168.10.11"},
					{Name: "master2", IP: "192.168.10.12"},
					{Name: "master3", IP: "192.168.10.16"},
				},
				LBs: []config.NodeDetail{
					{Name: "lb1", IP: "192.168.20.103"},
					{Name: "lb2", IP: "192.168.20.104"},
				},
				CMSFrontends: []config.NodeDetail{
					{Name: "cms1", IP: "192.168.20.101"},
				},
			},
		}
	}

	t.Run("valid configuration passes", func(t *testing.T) {
		cfg := validCfg()
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected valid config to pass, got: %v", err)
		}
	})

	t.Run("custom network bridge and domain pass", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.Bridge = "br-lab0"
		cfg.Network.Internal.Domain = "lab.internal"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected custom bridge and domain to pass, got: %v", err)
		}
	})

	t.Run("invalid network bridge", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Main.Bridge = "br main"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a bridge name with a space")
		}
	})

	t.Run("network bridge too long", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Main.Bridge = strings.Repeat("b", 16)
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a bridge name longer than IFNAMSIZ")
		}
	})

	t.Run("invalid network domain", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.Domain = "not a domain"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a domain name with a space")
		}
	})

	t.Run("gateway outside its subnet", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.Gateway = "192.168.99.1"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Fatalf("Validate() = %v, want the gateway-outside-subnet error", err)
		}
	})

	t.Run("router must be the internal gateway", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.Gateway = "192.168.10.254"
		cfg.Nodes.Router.IP = "192.168.10.1"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "internal gateway") {
			t.Fatalf("Validate() = %v, want the router/gateway mismatch error", err)
		}
	})

	t.Run("duplicate node IP", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters[1].IP = cfg.Nodes.Masters[0].IP
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reuses IP") {
			t.Fatalf("Validate() = %v, want the duplicate IP error", err)
		}
	})

	t.Run("duplicate node MAC", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters[0].MAC = "52:54:00:10:01:11"
		cfg.Nodes.Masters[1].MAC = "52:54:00:10:01:11"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reuses MAC") {
			t.Fatalf("Validate() = %v, want the duplicate MAC error", err)
		}
	})

	t.Run("duplicate node name", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters[1].Name = cfg.Nodes.Masters[0].Name
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate node name") {
			t.Fatalf("Validate() = %v, want the duplicate name error", err)
		}
	})

	t.Run("duplicate Puppet certname", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters[0].FQDN = "shared.internal.local"
		cfg.Nodes.Masters[1].FQDN = "shared.internal.local"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate Puppet certname") {
			t.Fatalf("Validate() = %v, want the duplicate certname error", err)
		}
	})

	t.Run("invalid raw mac_internal", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Jumpstart.MACInternal = "not-a-mac"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "mac_internal") {
			t.Fatalf("Validate() = %v, want the mac_internal error", err)
		}
	})

	t.Run("missing storage_dir", func(t *testing.T) {
		cfg := validCfg()
		cfg.VM.StorageDir = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for empty storage_dir")
		}
	})

	t.Run("invalid jumpstart image", func(t *testing.T) {
		cfg := validCfg()
		cfg.VM.JumpstartImage = "pxe"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an unknown jumpstart image")
		}
	})

	t.Run("invalid client provisioning", func(t *testing.T) {
		cfg := validCfg()
		cfg.VM.Provisioning = "fast"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an unknown client provisioning mode")
		}
	})

	// Validate is split into helpers; the split must not reorder the checks,
	// because callers rely on the first broken field being the one reported.
	t.Run("deploy error precedes network error", func(t *testing.T) {
		cfg := validCfg()
		cfg.VM.StorageDir = ""
		cfg.Network.Internal.CIDR = "not-a-cidr"
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "vm.storage_dir") {
			t.Fatalf("Validate() = %v, want the vm.storage_dir error first", err)
		}
	})

	t.Run("network error precedes topology error", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.CIDR = "not-a-cidr"
		cfg.Nodes.Router.IP = ""
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "network.internal.cidr") {
			t.Fatalf("Validate() = %v, want the network.internal.cidr error first", err)
		}
	})

	t.Run("missing internal CIDR", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Internal.CIDR = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing internal CIDR")
		}
	})

	t.Run("missing main CIDR", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Main.CIDR = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing main CIDR")
		}
	})

	t.Run("missing router IP", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Router.IP = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing router IP")
		}
	})

	t.Run("missing jumpstart IP", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Jumpstart.IP = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing jumpstart IP")
		}
	})

	t.Run("insufficient masters for HA", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters = []config.NodeDetail{
			{Name: "master1", IP: "192.168.10.11"},
			{Name: "master2", IP: "192.168.10.12"},
		}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for <3 masters (even count has no failure tolerance)")
		}
	})

	t.Run("even number of masters is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Masters = []config.NodeDetail{
			{Name: "master1", IP: "192.168.10.11"},
			{Name: "master2", IP: "192.168.10.12"},
			{Name: "master3", IP: "192.168.10.16"},
			{Name: "master4", IP: "192.168.10.17"},
		}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an even number of masters (no failure tolerance)")
		}
	})

	t.Run("half-configured fence is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.DRBD.FenceCommand = "ssh host sudo virsh destroy {domain}"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error when only fence_command is set")
		}
	})

	t.Run("missing LB VIP", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Main.VIP = ""
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing VIP")
		}
	})

	t.Run("single load balancer is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.LBs = cfg.Nodes.LBs[:1]
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a single LB (no HA)")
		}
	})

	t.Run("VIP colliding with a node is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Network.Main.VIP = "192.168.20.103"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error when the VIP collides with an LB IP")
		}
	})

	t.Run("missing CMS frontends", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.CMSFrontends = nil
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for missing CMS frontends")
		}
	})

	t.Run("invalid node name", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Router.Name = "router; rm -rf /"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a node name with unsafe characters")
		}
	})

	t.Run("invalid database identifier", func(t *testing.T) {
		cfg := validCfg()
		cfg.Database.Name = "wordpress; DROP"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an unsafe database.name")
		}
	})

	t.Run("hotdesk range overflow reports the dedicated message", func(t *testing.T) {
		cfg := validCfg()
		cfg.Nodes.Hotdesks = config.HotdesksConf{Count: 60}
		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected error for an overflowing hotdesk range")
		}
		// The overflow check must run before the per-node IP sweep, otherwise
		// this surfaces as the far less clear "invalid IPv4 .../192.168.20.260".
		if !strings.Contains(err.Error(), "overflows") {
			t.Errorf("expected the dedicated overflow message, got: %v", err)
		}
	})

	t.Run("floating k6 tag is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Traffic.K6Version = "latest"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a floating traffic.k6_version")
		}
	})

	t.Run("invalid prometheus remote-write URL is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Traffic.PrometheusRWURL = "192.168.10.20:9090/api/v1/write"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a scheme-less traffic.prometheus_rw_url")
		}
	})

	t.Run("unsafe Grafana admin password is rejected", func(t *testing.T) {
		cfg := validCfg()
		cfg.Monitoring.GrafanaAdminPassword = environmentFileBreakingPassword()
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a Grafana password that breaks the EnvironmentFile")
		}
	})
}

// TestConfig_ValidatePartial guards the relaxed validation used by commands
// that act on whatever resources are present (cleanup/destroy, VM lifecycle,
// status and repair): they must accept an incomplete topology so the operator
// can still manage or remove whatever VMs, disks and networks exist after the
// config was broken.
func TestConfig_ValidatePartial(t *testing.T) {
	t.Run("partial topology is accepted", func(t *testing.T) {
		// No router, masters, LBs or VIP: none of it is needed to tear down.
		cfg := &config.Config{
			VM: config.VMConfig{StorageDir: "/var/lib/libvirt/images"},
		}
		if err := cfg.ValidatePartial(); err != nil {
			t.Fatalf("expected a partial config to be accepted for teardown, got: %v", err)
		}
	})

	t.Run("storage_dir is still required", func(t *testing.T) {
		if err := (&config.Config{}).ValidatePartial(); err == nil {
			t.Fatal("expected an error when vm.storage_dir is empty")
		}
	})

	t.Run("unsafe node name is still rejected", func(t *testing.T) {
		cfg := &config.Config{
			VM:    config.VMConfig{StorageDir: "/var/lib/libvirt/images"},
			Nodes: config.NodesConfig{Router: config.NodeDetail{Name: "router; rm -rf /"}},
		}
		if err := cfg.ValidatePartial(); err == nil {
			t.Fatal("expected partial validation to reject an unsafe node name")
		}
	})
}

func TestConfig_HypervisorIPAndFenceCommands(t *testing.T) {
	cfg := &config.Config{
		Network: config.NetworkConfig{
			Internal: config.NetworkDetail{CIDR: "192.168.10.0/24"},
		},
	}

	if got := cfg.HypervisorIP(); got != "192.168.10.254" {
		t.Errorf("HypervisorIP() = %q, want 192.168.10.254", got)
	}

	t.Run("derived fencing commands target the hypervisor", func(t *testing.T) {
		off, state, err := cfg.FenceCommandsChecked()
		if err != nil {
			t.Fatalf("FenceCommandsChecked() error = %v", err)
		}
		for _, cmd := range []string{off, state} {
			if !strings.Contains(cmd, "192.168.10.254") {
				t.Errorf("derived fence command %q must target the hypervisor address", cmd)
			}
			if !strings.Contains(cmd, "{domain}") {
				t.Errorf("derived fence command %q must keep the {domain} placeholder", cmd)
			}
		}
		if !strings.Contains(off, "destroy") {
			t.Errorf("power-off command %q must use virsh destroy", off)
		}
		if !strings.Contains(state, "domstate") {
			t.Errorf("state command %q must use virsh domstate", state)
		}
	})

	t.Run("custom commands are returned verbatim", func(t *testing.T) {
		cfg.DRBD.FenceCommand = "fence-off {domain}"
		cfg.DRBD.FenceStateCommand = "fence-state {domain}"
		off, state, err := cfg.FenceCommandsChecked()
		if err != nil {
			t.Fatalf("FenceCommandsChecked() error = %v", err)
		}
		if off != "fence-off {domain}" || state != "fence-state {domain}" {
			t.Errorf("custom commands not returned verbatim: %q / %q", off, state)
		}
	})
}

func TestConfig_LoadBalancerTLS(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Network: config.NetworkConfig{
				Main: config.NetworkDetail{CIDR: "192.168.20.0/24", VIP: "192.168.20.100"},
			},
			Nodes: config.NodesConfig{
				LBs: []config.NodeDetail{
					{Name: "lb1", IP: "192.168.20.103"},
					{Name: "lb2", IP: "192.168.20.104"},
				},
			},
		}
	}

	t.Run("defaults when unset", func(t *testing.T) {
		cfg := base()
		if got := cfg.PKICommonName(); got != "CMS Local CA" {
			t.Errorf("PKICommonName() = %q, want CMS Local CA", got)
		}
		if got := cfg.LBTLSDNSNames(); len(got) != 1 || got[0] != "cms.fake-enterprise.com" {
			t.Errorf("LBTLSDNSNames() = %v, want [cms.fake-enterprise.com]", got)
		}
		if got := cfg.LBTLSCertMinValidDays(); got != 30 {
			t.Errorf("LBTLSCertMinValidDays() = %d, want 30", got)
		}
		if got := cfg.LBTLSCertLifetimeHours(); got != 2160 {
			t.Errorf("LBTLSCertLifetimeHours() = %d, want 2160", got)
		}
	})

	t.Run("SANs include DNS names, VIP and both balancers", func(t *testing.T) {
		cfg := base()
		cfg.PKI.CertDNSNames = []string{"cms.example.com", "www.example.com"}
		sans := cfg.LBTLSSANs()
		for _, want := range []string{"cms.example.com", "www.example.com", "192.168.20.100", "192.168.20.103", "192.168.20.104"} {
			if !contains(sans, want) {
				t.Errorf("LBTLSSANs() = %v, missing %q", sans, want)
			}
		}
	})

	t.Run("overrides are honoured", func(t *testing.T) {
		cfg := base()
		cfg.PKI.CAName = "Custom CA"
		cfg.PKI.CertMinValidDays = 45
		cfg.PKI.CertLifetimeHours = 4380
		if got := cfg.PKICommonName(); got != "Custom CA" {
			t.Errorf("PKICommonName() = %q", got)
		}
		if got := cfg.LBTLSCertMinValidDays(); got != 45 {
			t.Errorf("LBTLSCertMinValidDays() = %d", got)
		}
		if got := cfg.LBTLSCertLifetimeHours(); got != 4380 {
			t.Errorf("LBTLSCertLifetimeHours() = %d", got)
		}
	})

	t.Run("validation rejects a lifetime shorter than the minimum validity", func(t *testing.T) {
		cfg := base()
		cfg.VM.StorageDir = "/var/lib/libvirt/images"
		cfg.Network.Internal.CIDR = "192.168.10.0/24"
		cfg.Nodes.Router.IP = "192.168.10.1"
		cfg.Nodes.Jumpstart.IP = "192.168.10.10"
		cfg.Nodes.Masters = []config.NodeDetail{
			{Name: "m1", IP: "192.168.10.11"},
			{Name: "m2", IP: "192.168.10.12"},
			{Name: "m3", IP: "192.168.10.16"},
		}
		cfg.Nodes.CMSFrontends = []config.NodeDetail{{Name: "cms1", IP: "192.168.20.101"}}
		cfg.PKI.CertMinValidDays = 30
		cfg.PKI.CertLifetimeHours = 720 // 30 days, not strictly greater
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for a lifetime not exceeding cert_min_valid_days")
		}
	})

	t.Run("validation rejects an invalid certificate DNS name", func(t *testing.T) {
		cfg := base()
		cfg.VM.StorageDir = "/var/lib/libvirt/images"
		cfg.Network.Internal.CIDR = "192.168.10.0/24"
		cfg.Nodes.Router.IP = "192.168.10.1"
		cfg.Nodes.Jumpstart.IP = "192.168.10.10"
		cfg.Nodes.Masters = []config.NodeDetail{
			{Name: "m1", IP: "192.168.10.11"},
			{Name: "m2", IP: "192.168.10.12"},
			{Name: "m3", IP: "192.168.10.16"},
		}
		cfg.Nodes.CMSFrontends = []config.NodeDetail{{Name: "cms1", IP: "192.168.20.101"}}
		cfg.PKI.CertDNSNames = []string{"not a valid name"}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an invalid certificate DNS name")
		}
	})
}

func TestConfig_ValidatePKI(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			VM: config.VMConfig{StorageDir: "/var/lib/libvirt/images"},
			Network: config.NetworkConfig{
				Internal: config.NetworkDetail{CIDR: "192.168.10.0/24"},
				Main:     config.NetworkDetail{CIDR: "192.168.20.0/24", VIP: "192.168.20.100"},
			},
			Nodes: config.NodesConfig{
				Router:    config.NodeDetail{Name: "ufw-router", IP: "192.168.10.1"},
				Jumpstart: config.NodeDetail{Name: "jumpstart", IP: "192.168.10.10"},
				Masters: []config.NodeDetail{
					{Name: "master1", IP: "192.168.10.11"},
					{Name: "master2", IP: "192.168.10.12"},
					{Name: "master3", IP: "192.168.10.16"},
				},
				LBs: []config.NodeDetail{
					{Name: "lb1", IP: "192.168.20.103"},
					{Name: "lb2", IP: "192.168.20.104"},
				},
				CMSFrontends: []config.NodeDetail{{Name: "cms1", IP: "192.168.20.101"}},
			},
		}
	}

	t.Run("valid custom PKI settings pass", func(t *testing.T) {
		cfg := base()
		cfg.PKI.Domain = "ca.example.test"
		cfg.PKI.CAName = "Lab CA 2"
		cfg.PKI.CAPort = 9443
		cfg.PKI.CertLifetimeHours = config.MaxPKICertLifetimeHours
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want a pass", err)
		}
	})

	tests := []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"invalid domain", func(c *config.Config) { c.PKI.Domain = "ca internal" }, "pki.domain"},
		{"invalid CA name", func(c *config.Config) { c.PKI.CAName = "CA; rm -rf /" }, "pki.ca_name"},
		{"CA name too long", func(c *config.Config) { c.PKI.CAName = strings.Repeat("a", 65) }, "pki.ca_name"},
		{"CA port out of range", func(c *config.Config) { c.PKI.CAPort = 70000 }, "pki.ca_port"},
		{"negative CA port", func(c *config.Config) { c.PKI.CAPort = -1 }, "pki.ca_port"},
		{"lifetime above the provisioner maximum", func(c *config.Config) {
			c.PKI.CertLifetimeHours = config.MaxPKICertLifetimeHours + 1
		}, "pki.cert_lifetime_hours"},
		{"negative lifetime", func(c *config.Config) { c.PKI.CertLifetimeHours = -1 }, "pki.cert_lifetime_hours"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error mentioning %q", err, tt.want)
			}
		})
	}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// TestConfig_SSHAccessHardening: config.yaml must point at a non-root deploy
// account and a known-hosts store, defaults must be safe, and an invalid
// account name must be rejected.
func TestConfig_SSHAccessHardening(t *testing.T) {
	validCfg := func() *config.Config {
		cfg := &config.Config{
			VM: config.VMConfig{StorageDir: "/var/lib/libvirt/images"},
			Network: config.NetworkConfig{
				Internal: config.NetworkDetail{CIDR: "192.168.10.0/24"},
				Main:     config.NetworkDetail{CIDR: "192.168.20.0/24", VIP: "192.168.20.100"},
			},
			Nodes: config.NodesConfig{
				Router:    config.NodeDetail{Name: "ufw-router", IP: "192.168.10.1"},
				Jumpstart: config.NodeDetail{Name: "jumpstart", IP: "192.168.10.10"},
				Masters: []config.NodeDetail{
					{Name: "m1", IP: "192.168.10.11"},
					{Name: "m2", IP: "192.168.10.12"},
					{Name: "m3", IP: "192.168.10.16"},
				},
				LBs: []config.NodeDetail{
					{Name: "lb1", IP: "192.168.20.103"},
					{Name: "lb2", IP: "192.168.20.104"},
				},
				CMSFrontends: []config.NodeDetail{{Name: "cms1", IP: "192.168.20.101"}},
			},
		}
		return cfg
	}

	t.Run("config.yaml uses a non-root deploy account and a known_hosts store", func(t *testing.T) {
		cfg, err := config.Load(filepath.Join("..", "config.yaml"))
		if err != nil {
			t.Fatalf("load config.yaml: %v", err)
		}
		if got := cfg.SSHUser(); got != "ubuntu" {
			t.Errorf("SSHUser() = %q, want ubuntu", got)
		}
		if kh := cfg.SSHKnownHostsFile(); !strings.HasSuffix(kh, "cms_known_hosts") {
			t.Errorf("SSHKnownHostsFile() = %q, want a cms_known_hosts path", kh)
		}
	})

	t.Run("empty ssh.user falls back to the installer deploy account", func(t *testing.T) {
		cfg := &config.Config{}
		if got := cfg.SSHUser(); got != "ubuntu" {
			t.Errorf("SSHUser() = %q, want ubuntu", got)
		}
	})

	t.Run("validation rejects an invalid ssh.user", func(t *testing.T) {
		cfg := validCfg()
		cfg.SSH.User = "bad user; rm -rf /"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for an invalid ssh.user")
		}
	})

	t.Run("validation rejects root as the deploy account", func(t *testing.T) {
		cfg := validCfg()
		cfg.SSH.User = "root"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "non-root") {
			t.Fatalf("Validate() = %v, want the non-root ssh.user error", err)
		}
	})

	t.Run("validation accepts a valid ssh.user", func(t *testing.T) {
		cfg := validCfg()
		cfg.SSH.User = "cms-deploy"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid ssh.user rejected: %v", err)
		}
	})
}

func TestConfig_HotdeskSpecsFollowMainCIDRAndDomain(t *testing.T) {
	cfg := &config.Config{
		Network: config.NetworkConfig{Main: config.NetworkDetail{CIDR: "10.0.30.0/24", Domain: "lab.example"}},
		Nodes:   config.NodesConfig{Hotdesks: config.HotdesksConf{Count: 2, BaseIPOctet: 201}},
	}
	specs := cfg.HotdeskSpecs()
	if len(specs) != 2 {
		t.Fatalf("expected 2 hotdesk specs, got %d", len(specs))
	}
	if got, want := specs[0].IP, "10.0.30.201"; got != want {
		t.Errorf("hotdesk IP = %q, want %q (derived from network.main.cidr)", got, want)
	}
	if got, want := specs[1].IP, "10.0.30.202"; got != want {
		t.Errorf("hotdesk IP = %q, want %q (derived from network.main.cidr)", got, want)
	}
	for i, spec := range specs {
		want := fmt.Sprintf("main-hotdesk%d.lab.example", i+1)
		if spec.FQDN != want {
			t.Errorf("hotdesk FQDN = %q, want %q (derived from network.main.domain)", spec.FQDN, want)
		}
	}

	// An unset domain keeps the historical default instead of producing
	// "main-hotdesk1." with an empty label.
	cfg.Network.Main.Domain = ""
	if got, want := cfg.HotdeskSpecs()[0].FQDN, "main-hotdesk1.main.local"; got != want {
		t.Errorf("hotdesk FQDN without a domain = %q, want %q", got, want)
	}
}

func TestConfig_HostAddress(t *testing.T) {
	tests := []struct {
		cidr   string
		offset uint32
		want   string
	}{
		{"192.168.30.0/24", 201, "192.168.30.201"},
		{"10.0.30.0/24", 1, "10.0.30.1"},
		// A /23 continues into the next octet instead of wrapping inside .30.
		{"10.0.30.0/23", 260, "10.0.31.4"},
		// The network address is normalised, not taken from the written octet.
		{"192.168.21.5/16", 201, "192.168.0.201"},
	}
	for _, tt := range tests {
		got, err := config.HostAddress(tt.cidr, tt.offset)
		if err != nil {
			t.Errorf("HostAddress(%q, %d): %v", tt.cidr, tt.offset, err)
			continue
		}
		if got != tt.want {
			t.Errorf("HostAddress(%q, %d) = %q, want %q", tt.cidr, tt.offset, got, tt.want)
		}
	}
	for _, tt := range []struct {
		cidr   string
		offset uint32
	}{
		{"192.168.30.0/24", 0},
		{"192.168.30.0/24", 255},
		{"", 1},
		{"not-a-cidr", 1},
	} {
		if got, err := config.HostAddress(tt.cidr, tt.offset); err == nil {
			t.Errorf("HostAddress(%q, %d) = %q, want an error", tt.cidr, tt.offset, got)
		}
	}
}

func TestConfig_HotdeskSpecsRespectNonSlash24Networks(t *testing.T) {
	cfg := &config.Config{
		Network: config.NetworkConfig{Main: config.NetworkDetail{CIDR: "10.0.30.0/23", Domain: "lab.example"}},
		Nodes:   config.NodesConfig{Hotdesks: config.HotdesksConf{Count: 10, BaseIPOctet: 250}},
	}
	specs := cfg.HotdeskSpecs()
	if len(specs) != 10 {
		t.Fatalf("expected 10 hotdesk specs, got %d", len(specs))
	}
	for i, spec := range specs {
		if spec.IP == "" {
			t.Fatalf("hotdesk %d has no address", i+1)
		}
		if !config.ValidMAC(spec.MAC) {
			t.Errorf("hotdesk %d MAC = %q, want a valid MAC", i+1, spec.MAC)
		}
	}
	if got, want := specs[0].IP, "10.0.30.250"; got != want {
		t.Errorf("first hotdesk IP = %q, want %q", got, want)
	}
	// Offset 260 crosses the /24 boundary but stays inside the /23.
	if got, want := specs[9].IP, "10.0.31.3"; got != want {
		t.Errorf("last hotdesk IP = %q, want %q", got, want)
	}
}

// environmentFileBreakingPassword builds the invalid Grafana password used to
// assert that Validate rejects values that would break the EnvironmentFile
// Grafana loads: a newline followed by an env-style assignment.
func environmentFileBreakingPassword() string {
	return "bad password\n" + strings.Join([]string{"GF_SECURITY_ADMIN_USER", "attacker"}, "=")
}

func TestConfig_CIRuntimeRAMRebalanceFitsHostedBudget(t *testing.T) {
	cfg, err := config.Load(repoFile(t, "config.ci.yaml"))
	if err != nil {
		t.Fatalf("load config.ci.yaml: %v", err)
	}
	if len(cfg.Nodes.Masters) != 3 {
		t.Fatalf("masters = %d, want 3", len(cfg.Nodes.Masters))
	}
	for _, m := range cfg.Nodes.Masters {
		if m.RAMFinalMB < 1408 {
			t.Errorf("master %s ram_final_mb = %d, want >= 1408", m.Name, m.RAMFinalMB)
		}
	}
	totalMB := 0
	for _, node := range cfg.AllNodes() {
		if node.RAMFinalMB < 512 {
			t.Errorf("node %s ram_final_mb = %d, want >= 512", node.Name, node.RAMFinalMB)
		}
		totalMB += node.RAMFinalMB
	}
	// Keep total guest runtime RAM at or below the previous 13056 MiB (12.75 GiB)
	// ceiling on the 15 GiB hosted runner.
	if totalMB > 13056 {
		t.Errorf("total config.ci.yaml guest ram_final_mb = %d MiB, exceeds 13056 MiB budget", totalMB)
	}
}
