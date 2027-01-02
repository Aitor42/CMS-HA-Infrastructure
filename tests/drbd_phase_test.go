package tests

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/phases/drbd"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func drbdConfig() *config.Config {
	return &config.Config{
		DRBD: config.DRBDConfig{Fencing: false},
		Network: config.NetworkConfig{
			Internal: config.NetworkDetail{CIDR: "192.168.10.0/24"},
		},
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{
				{Name: "master1", IP: "192.168.10.11"},
				{Name: "master2", IP: "192.168.10.12"},
			},
		},
	}
}

func hasScript(scripts []testutil.Command, host, substr string) bool {
	for _, s := range scripts {
		if s.Host == host && strings.Contains(s.Cmd, substr) {
			return true
		}
	}
	return false
}

func TestDRBDPhaseRun(t *testing.T) {
	cfg := drbdConfig()
	master1 := cfg.Nodes.Masters[0].IP
	master2 := cfg.Nodes.Masters[1].IP
	promoted := false
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm primary cms_data --force"):
				promoted = true
				return "", "", 0, nil
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master1 && promoted {
					return "Primary/Unknown\n", "", 0, nil
				}
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "Inconsistent/Inconsistent\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm status cms_data"):
				return "cms_data role:Primary\n  disk:UpToDate\n  master2 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	for _, ip := range []string{master1, master2} {
		if len(fake.Files[ip]["/etc/drbd.d/cms_data.res"]) == 0 {
			t.Errorf("%s did not receive the DRBD resource", ip)
		}
		if len(fake.Files[ip]["/etc/drbd-fence.conf"]) == 0 {
			t.Errorf("%s did not receive the fence configuration", ip)
		}
		if len(fake.Files[ip]["/usr/local/bin/drbd-failover.sh"]) == 0 {
			t.Errorf("%s did not receive the failover script", ip)
		}
		if len(fake.Files[ip]["/etc/systemd/system/drbd-failover-watchdog.service"]) == 0 {
			t.Errorf("%s did not receive the watchdog unit", ip)
		}
		if !hasScript(fake.Scripts, ip, "if ! drbdadm create-md cms_data; then") {
			t.Errorf("%s never initialized DRBD metadata", ip)
		}
		if hasScript(fake.Scripts, ip, "drbdadm create-md cms_data --force") {
			t.Errorf("%s must not overwrite existing DRBD metadata on a re-run", ip)
		}
		if !hasCommand(fake.Commands, ip, "modinfo drbd") {
			t.Errorf("%s did not check for the DRBD kernel module", ip)
		}
		if !hasCommand(fake.Commands, ip, `linux-modules-extra-$(uname -r)`) {
			t.Errorf("%s did not install the DRBD kernel module package", ip)
		}
		if !hasCommand(fake.Commands, ip, "/dev/drbd0 /mnt/data/mariadb") {
			t.Errorf("%s did not get the fstab entry", ip)
		}
		if len(fake.Files[ip]["/etc/tmpfiles.d/mariadb-datadir.conf"]) == 0 {
			t.Errorf("%s did not receive the tmpfiles entry", ip)
		}
	}

	if !hasCommand(fake.Commands, master1, "drbdadm primary cms_data --force") {
		t.Error("master1 was not promoted to Primary")
	}
	if hasCommand(fake.Commands, master2, "drbdadm primary cms_data --force") {
		t.Error("master2 must never promote itself")
	}
	if !hasCommand(fake.Commands, master1, "drbdadm status cms_data") {
		t.Error("phase did not verify replication")
	}
	if !hasScript(fake.Scripts, master1, "mkfs.ext4") || !hasScript(fake.Scripts, master1, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("master1 did not format and mount the DRBD volume")
	}

	boot1 := string(fake.Files[master1]["/etc/systemd/system/drbd-cms-boot.service"])
	boot2 := string(fake.Files[master2]["/etc/systemd/system/drbd-cms-boot.service"])
	if !strings.Contains(boot1, "Environment=PROMOTE=1") {
		t.Errorf("master1 boot unit = %q, want PROMOTE=1", boot1)
	}
	if !strings.Contains(boot2, "Environment=PROMOTE=0") {
		t.Errorf("master2 boot unit = %q, want PROMOTE=0", boot2)
	}
}

func TestDRBDPhaseLeavesExistingPrimaryInPlace(t *testing.T) {
	cfg := drbdConfig()
	master1 := cfg.Nodes.Masters[0].IP
	master2 := cfg.Nodes.Masters[1].IP
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master2 {
					return "Primary/Unknown\n", "", 0, nil
				}
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "UpToDate/UpToDate\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm status cms_data"):
				return "cms_data role:Primary\n  disk:UpToDate\n  master1 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if hasCommand(fake.Commands, master1, "drbdadm primary cms_data") {
		t.Error("master1 must not be promoted while master2 is already Primary")
	}
	if !hasCommand(fake.Commands, master2, "drbdadm status cms_data") {
		t.Error("replication was not checked on the existing Primary")
	}
	if !hasScript(fake.Scripts, master2, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("the existing Primary was not mounted")
	}
	if hasScript(fake.Scripts, master1, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("the Secondary must not be mounted")
	}
}

func TestDRBDPhaseRejectsAnExistingPrimaryWithAStaleDisk(t *testing.T) {
	cfg := drbdConfig()
	master1 := cfg.Nodes.Masters[0].IP
	master2 := cfg.Nodes.Masters[1].IP
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master2 {
					return "Primary/Unknown\n", "", 0, nil
				}
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				if host == master2 {
					return "Inconsistent/Inconsistent\n", "", 0, nil
				}
				return "UpToDate/UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	err := drbd.NewPhase(cfg, fake).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "local disk state is Inconsistent") {
		t.Fatalf("Run() = %v, want the stale-primary refusal", err)
	}
	if hasScript(fake.Scripts, master2, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("a Primary with a stale disk must not be mounted")
	}
	if hasScript(fake.Scripts, master1, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("the Secondary must not be mounted")
	}
}

func TestDRBDPhasePromotesAnUpToDatePeerWithoutForce(t *testing.T) {
	cfg := drbdConfig()
	master1 := cfg.Nodes.Masters[0].IP
	master2 := cfg.Nodes.Masters[1].IP
	promoted := false
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm primary cms_data"):
				if strings.Contains(cmd, "--force") {
					t.Errorf("unexpected forced promotion: %s", cmd)
				}
				if host != master2 {
					t.Errorf("promotion ran on %s, want master2", host)
				}
				promoted = true
				return "", "", 0, nil
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master2 && promoted {
					return "Primary/Unknown\n", "", 0, nil
				}
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				if host == master2 {
					return "UpToDate/UpToDate\n", "", 0, nil
				}
				return "Inconsistent/Inconsistent\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm status cms_data"):
				return "cms_data role:Primary\n  disk:UpToDate\n  master1 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !promoted {
		t.Error("master2 was not promoted")
	}
	if !hasScript(fake.Scripts, master2, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("the UpToDate peer was not mounted")
	}
	if hasScript(fake.Scripts, master1, "mount /dev/drbd0 /mnt/data/mariadb") {
		t.Error("the Inconsistent peer must not be mounted")
	}
}

func TestDRBDPhaseRejectsSplitBrain(t *testing.T) {
	cfg := drbdConfig()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				return "Primary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "UpToDate/UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	err := drbd.NewPhase(cfg, fake).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "both DRBD peers report Primary") {
		t.Fatalf("Run() = %v, want a split-brain refusal", err)
	}
}

func TestDRBDPhaseRequiresTwoMasters(t *testing.T) {
	cfg := drbdConfig()
	cfg.Nodes.Masters = cfg.Nodes.Masters[:1]

	err := drbd.NewPhase(cfg, &testutil.FakeExecutor{}).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "at least 2 master nodes") {
		t.Fatalf("Run() = %v, want the master-count error", err)
	}
}

func TestDRBDPhaseReportsPromotionFailure(t *testing.T) {
	cfg := drbdConfig()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "drbdadm primary cms_data --force") {
				return "", "no valid meta data", 1, nil
			}
			if strings.Contains(cmd, "drbdadm dstate cms_data") {
				return "Inconsistent/Inconsistent\n", "", 0, nil
			}
			if strings.Contains(cmd, "drbdadm status cms_data") {
				return "replication:Established\npeer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	err := drbd.NewPhase(cfg, fake).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "failed to promote") {
		t.Fatalf("Run() = %v, want the promotion failure", err)
	}
}

func TestDRBDPhaseFailsClosedWhenDiskStateIsUnreadable(t *testing.T) {
	cfg := drbdConfig()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "", "no such resource", 1, nil
			}
			return "", "", 0, nil
		},
	}

	err := drbd.NewPhase(cfg, fake).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "read DRBD disk state") {
		t.Fatalf("Run() = %v, want the unreadable-disk-state refusal", err)
	}
	if hasCommand(fake.Commands, cfg.Nodes.Masters[0].IP, "drbdadm primary cms_data") {
		t.Error("an unreadable disk state must never lead to a promotion")
	}
}

func TestDRBDPhaseRefusesToForceAnOutdatedDisk(t *testing.T) {
	cfg := drbdConfig()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				return "Secondary/Unknown\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "Outdated/UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	err := drbd.NewPhase(cfg, fake).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "local disk state is Outdated") {
		t.Fatalf("Run() = %v, want the outdated-disk refusal", err)
	}
	if hasCommand(fake.Commands, cfg.Nodes.Masters[0].IP, "drbdadm primary cms_data") {
		t.Error("an Outdated disk must not be promoted, not even with --force")
	}
}

func TestDRBDPhaseInitMetadataIsIdempotentWhenAlreadyActive(t *testing.T) {
	cfg := drbdConfig()
	master1 := cfg.Nodes.Masters[0].IP
	master2 := cfg.Nodes.Masters[1].IP
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master1 {
					return "Primary/Secondary\n", "", 0, nil
				}
				return "Secondary/Primary\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "UpToDate/UpToDate\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm status cms_data"):
				return "cms_data role:Primary\n  disk:UpToDate\n  master2 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, ip := range []string{master1, master2} {
		if !hasScript(fake.Scripts, ip, "Primary|Secondary") || !hasScript(fake.Scripts, ip, "drbdadm adjust cms_data") {
			t.Errorf("%s initDRBDMetadata must detect an already-active resource and run drbdadm adjust", ip)
		}
		if !hasCommand(fake.Commands, ip, "systemctl restart drbd-failover-watchdog.service") {
			t.Errorf("%s deployFailoverScripts must restart drbd-failover-watchdog.service so updated scripts/conf take effect", ip)
		}
	}
}

func TestDRBDPhasePrefersConsistentOverInconsistentAndRefusesMixedInconsistentOutdated(t *testing.T) {
	t.Run("prefers Consistent peer over Inconsistent master1", func(t *testing.T) {
		cfg := drbdConfig()
		master1 := cfg.Nodes.Masters[0].IP
		master2 := cfg.Nodes.Masters[1].IP
		promoted := false
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
				switch {
				case strings.Contains(cmd, "drbdadm primary cms_data"):
					if host != master2 {
						t.Errorf("promoted %s, want Consistent peer master2", host)
					}
					promoted = true
					return "", "", 0, nil
				case strings.Contains(cmd, "drbdadm role cms_data"):
					if host == master2 && promoted {
						return "Primary/Secondary\n", "", 0, nil
					}
					return "Secondary/Secondary\n", "", 0, nil
				case strings.Contains(cmd, "drbdadm dstate cms_data"):
					if host == master2 {
						return "Consistent/Inconsistent\n", "", 0, nil
					}
					return "Inconsistent/Consistent\n", "", 0, nil
				case strings.Contains(cmd, "drbdadm status cms_data"):
					return "cms_data role:Primary\n  disk:UpToDate\n  master1 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
				}
				return "", "", 0, nil
			},
		}
		if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !promoted {
			t.Fatal("Consistent peer was not promoted")
		}
		if hasCommand(fake.Commands, master1, "drbdadm primary cms_data") {
			t.Fatal("Inconsistent master1 must not be force-promoted over Consistent master2")
		}
	})

	t.Run("refuses to force Inconsistent master1 when peer is Outdated", func(t *testing.T) {
		cfg := drbdConfig()
		master1 := cfg.Nodes.Masters[0].IP
		master2 := cfg.Nodes.Masters[1].IP
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
				switch {
				case strings.Contains(cmd, "drbdadm role cms_data"):
					return "Secondary/Secondary\n", "", 0, nil
				case strings.Contains(cmd, "drbdadm dstate cms_data"):
					if host == master1 {
						return "Inconsistent/Outdated\n", "", 0, nil
					}
					return "Outdated/Inconsistent\n", "", 0, nil
				}
				return "", "", 0, nil
			},
		}
		if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err == nil {
			t.Fatal("Run succeeded when forcing an Inconsistent disk over an Outdated peer")
		}
		if hasCommand(fake.Commands, master1, "drbdadm primary cms_data") || hasCommand(fake.Commands, master2, "drbdadm primary cms_data") {
			t.Fatal("must not promote when neither peer is UpToDate/Consistent and not a brand-new Inconsistent/Inconsistent pair")
		}
	})

	t.Run("refuses to force either peer when both are Consistent", func(t *testing.T) {
		cfg := drbdConfig()
		master1 := cfg.Nodes.Masters[0].IP
		master2 := cfg.Nodes.Masters[1].IP
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
				switch {
				case strings.Contains(cmd, "drbdadm role cms_data"):
					return "Secondary/Unknown\n", "", 0, nil
				case strings.Contains(cmd, "drbdadm dstate cms_data"):
					return "Consistent/DUnknown\n", "", 0, nil
				}
				return "", "", 0, nil
			},
		}
		if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err == nil {
			t.Fatal("Run succeeded when both peers were Consistent (ambiguous freshness)")
		}
		if hasCommand(fake.Commands, master1, "drbdadm primary cms_data") || hasCommand(fake.Commands, master2, "drbdadm primary cms_data") {
			t.Fatal("must not force-promote when both peers are Consistent")
		}
	})
}

func TestDRBDPhaseFenceConfSafelyQuotesSingleQuotes(t *testing.T) {
	cfg := drbdConfig()
	cfg.DRBD.Fencing = true
	cfg.DRBD.FenceCommand = "ssh host 'virsh destroy {domain}'"
	cfg.DRBD.FenceStateCommand = "ssh host 'virsh domstate {domain}'"
	master1 := cfg.Nodes.Masters[0].IP
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			switch {
			case strings.Contains(cmd, "drbdadm role cms_data"):
				if host == master1 {
					return "Primary/Secondary\n", "", 0, nil
				}
				return "Secondary/Primary\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm dstate cms_data"):
				return "UpToDate/UpToDate\n", "", 0, nil
			case strings.Contains(cmd, "drbdadm status cms_data"):
				return "cms_data role:Primary\n  disk:UpToDate\n  master2 role:Secondary\n    replication:Established\n    peer-disk:UpToDate\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	if err := drbd.NewPhase(cfg, fake).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	conf := string(fake.Files[master1]["/etc/drbd-fence.conf"])
	if conf == "" {
		t.Fatal("missing /etc/drbd-fence.conf")
	}
	confPath := filepath.Join(t.TempDir(), "drbd-fence.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", "-c", `. "$1"; printf '%s\n%s\n' "$FENCE_COMMAND" "$FENCE_STATE_COMMAND"`, "_", confPath).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed sourcing drbd-fence.conf: %v\n%s\nconf:\n%s", err, out, conf)
	}
	want := cfg.DRBD.FenceCommand + "\n" + cfg.DRBD.FenceStateCommand + "\n"
	if string(out) != want {
		t.Fatalf("sourced values = %q, want %q", string(out), want)
	}
}
