package libvirt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVirshForcesCLocaleAndNetExistsRejectsEmpty(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "virsh.log")
	fakeVirsh := `#!/bin/sh
printf 'LC_ALL=%s LANG=%s ARGS=%s\n' "${LC_ALL:-}" "${LANG:-}" "$*" >> "$FAKE_VIRSH_LOG"
case "$*" in
  *"net-list --all --name"*)
    printf 'internal\nmain\n\n'
    ;;
  *"dumpxml --inactive"*)
    printf '<domain/>'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(fakeVirsh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "es_ES.UTF-8")
	t.Setenv("LANG", "es_ES.UTF-8")
	t.Setenv("FAKE_VIRSH_LOG", logPath)

	c := &Client{URI: "qemu:///system"}
	exists, err := c.NetExistsChecked(t.Context(), "")
	if err != nil {
		t.Fatalf("NetExistsChecked empty: %v", err)
	}
	if exists {
		t.Fatal("NetExistsChecked(\"\") = true, want false")
	}
	exists, err = c.NetExistsChecked(t.Context(), "internal")
	if err != nil || !exists {
		t.Fatalf("NetExistsChecked(internal) = %v, %v; want true, nil", exists, err)
	}
	xml, err := c.DumpInactiveXML(t.Context(), "vm1")
	if err != nil || xml != "<domain/>" {
		t.Fatalf("DumpInactiveXML = %q, %v", xml, err)
	}

	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(logged)), "\n") {
		if !strings.Contains(line, "LC_ALL=C LANG=C") {
			t.Errorf("virsh invocation missing C locale: %q", line)
		}
	}
	if !strings.Contains(string(logged), "dumpxml --inactive vm1") {
		t.Errorf("DumpInactiveXML did not pass --inactive:\n%s", logged)
	}
}
