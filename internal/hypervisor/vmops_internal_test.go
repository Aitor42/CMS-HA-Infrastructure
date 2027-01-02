package hypervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/libvirt"
)

func TestRecreateFailedVMsSkipsDestroyForShutOffDomain(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "virsh.log")
	fakeVirsh := `#!/bin/sh
echo "$*" >> "$FAKE_VIRSH_LOG"
case "$*" in
  *"list --all"*)
    printf ' Id   Name              State\n-----------------------------------\n -    internal-master1  shut off\n -    internal-master2  crashed\n'
    ;;
  *"destroy internal-master1"*)
    echo "error: domain is not running" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(fakeVirsh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_VIRSH_LOG", logPath)

	storageDir := t.TempDir()
	disk1 := filepath.Join(storageDir, "internal-master1.qcow2")
	disk2 := filepath.Join(storageDir, "internal-master2.qcow2")
	for _, d := range []string{disk1, disk2} {
		if err := os.WriteFile(d, []byte("disk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{
		VM: config.VMConfig{StorageDir: storageDir},
		Nodes: config.NodesConfig{
			Jumpstart: config.NodeDetail{Name: "jumpstart"},
			Masters: []config.NodeDetail{
				{Name: "internal-master1"},
				{Name: "internal-master2"},
			},
		},
	}
	lv := &libvirt.Client{URI: "qemu:///system"}

	if err := RecreateFailedVMs(t.Context(), cfg, lv); err != nil {
		t.Fatalf("RecreateFailedVMs: %v", err)
	}
	if _, err := os.Stat(disk1); !os.IsNotExist(err) {
		t.Fatal("shut off VM disk was not deleted")
	}
	if _, err := os.Stat(disk2); !os.IsNotExist(err) {
		t.Fatal("crashed VM disk was not deleted")
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(logged)
	if strings.Contains(out, "destroy internal-master1") {
		t.Fatalf("RecreateFailedVMs called destroy on shut off VM:\n%s", out)
	}
	if !strings.Contains(out, "undefine internal-master1") || !strings.Contains(out, "destroy internal-master2") {
		t.Fatalf("unexpected virsh calls:\n%s", out)
	}
}

func TestStopAllVMsForceReturnsDestroyError(t *testing.T) {
	dir := t.TempDir()
	fakeVirsh := `#!/bin/sh
case "$*" in
  *"list --all"*)
    printf ' Id   Name              State\n-----------------------------------\n 1    internal-master1  running\n'
    ;;
  *"destroy internal-master1"*)
    echo "destroy failed" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(fakeVirsh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "internal-master1"}},
		},
	}
	lv := &libvirt.Client{URI: "qemu:///system"}
	err := StopAllVMs(t.Context(), cfg, lv, StopOptions{Timeout: time.Millisecond, Force: true})
	if err == nil || !strings.Contains(err.Error(), "force destroy internal-master1") {
		t.Fatalf("StopAllVMs(--force) = %v, want force destroy error", err)
	}
}

func TestStopAllVMsForceAcceptsCleanShutdownRaceAndShrinkRejectsPaused(t *testing.T) {
	dir := t.TempDir()
	fakeVirsh := `#!/bin/sh
case "$*" in
  *"list --all"*)
    printf ' Id   Name              State\n-----------------------------------\n 1    internal-master1  running\n 2    internal-master2  paused\n'
    ;;
  *"destroy internal-master1"*)
    echo "error: domain is not running" >&2
    exit 1
    ;;
  *"domstate internal-master1"*)
    echo "shut off"
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(fakeVirsh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	lv := &libvirt.Client{URI: "qemu:///system"}
	cfgStop := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "internal-master1"}},
		},
	}
	if err := StopAllVMs(t.Context(), cfgStop, lv, StopOptions{Timeout: time.Millisecond, Force: true}); err != nil {
		t.Fatalf("StopAllVMs(--force) failed when domain already shut off: %v", err)
	}

	cfgShrink := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "internal-master2", RAMFinalMB: 1024}},
		},
	}
	if err := ShrinkVMRAM(t.Context(), cfgShrink, lv); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("ShrinkVMRAM(paused) = %v, want paused refusal", err)
	}
}
