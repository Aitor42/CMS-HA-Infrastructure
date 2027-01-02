package repairssh

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func TestBootstrapHostsUsesTheConfiguredJumpstartIdentity(t *testing.T) {
	nodes := []config.NodeSpec{
		{Name: "provisioner", IP: "10.10.0.10", FQDN: "provisioner.lab.internal"},
		{Name: "master1", IP: "10.10.0.11", FQDN: "master1.lab.internal"},
	}
	content := bootstrapHostsContent(nodes, "10.10.0.10", "provisioner")
	if !strings.Contains(content, "10.10.0.10 provisioner.lab.internal provisioner puppet\n") {
		t.Fatalf("renamed jumpstart is missing the puppet alias:\n%s", content)
	}
	if strings.Contains(content, "master1.lab.internal master1 puppet") {
		t.Fatalf("ordinary node was treated as jumpstart:\n%s", content)
	}

	// The IP identifies the jumpstart even if only its name changed upstream.
	content = bootstrapHostsContent(nodes, "10.10.0.10", "")
	if !strings.Contains(content, "10.10.0.10 provisioner.lab.internal provisioner puppet\n") {
		t.Fatalf("jumpstart IP was not recognised:\n%s", content)
	}
}

func TestBootstrapHostsFallsBackToNodeNameWithoutFQDN(t *testing.T) {
	nodes := []config.NodeSpec{
		{Name: "jumpstart", IP: "10.10.0.10"},
		{Name: "master1", IP: "10.10.0.11"},
	}
	content := bootstrapHostsContent(nodes, "10.10.0.10", "jumpstart")
	for _, want := range []string{
		"10.10.0.10 jumpstart puppet\n",
		"10.10.0.11 master1\n",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("bootstrap hosts missing %q:\n%s", want, content)
		}
	}
}

func TestSetHostnamesFallsBackToNodeNameWithoutFQDN(t *testing.T) {
	fake := &testutil.FakeExecutor{}
	p := &Phase{pool: fake}
	if err := p.setHostnames(context.Background(), []config.NodeSpec{
		{Name: "master1", IP: "10.10.0.11"},
	}); err != nil {
		t.Fatalf("setHostnames() = %v", err)
	}
	if len(fake.Commands) != 1 || !strings.Contains(fake.Commands[0].Cmd, "hostnamectl set-hostname master1") {
		t.Fatalf("hostnamectl commands = %+v, want fallback hostname master1", fake.Commands)
	}
}

func TestAuthorizedKeyScriptUsesTheAccountsPrimaryGroup(t *testing.T) {
	script := authorizedKeyScript("deploy", "ssh-ed25519 AAAA test")
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("generated script is not valid shell: %v\n%s", err, out)
	}
	for _, want := range []string{
		"cut -d: -f4",
		`install -d -m 700 -o 'deploy' -g "$deploy_group"`,
		`chown 'deploy':"$deploy_group"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script is missing %q:\n%s", want, script)
		}
	}
	for _, bad := range []string{"-g 'deploy'", "chown 'deploy':'deploy'"} {
		if strings.Contains(script, bad) {
			t.Errorf("script still assumes a same-named group %q:\n%s", bad, script)
		}
	}
}

type trackingForgetExecutor struct {
	testutil.FakeExecutor
	forgotten []string
}

func (e *trackingForgetExecutor) ForgetHost(host string) {
	e.forgotten = append(e.forgotten, host)
}

func TestCleanKnownHostsCallsPoolForgetHost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pool := &trackingForgetExecutor{}
	cfg := &config.Config{
		SSH: config.SSHConfig{KnownHostsFile: filepath.Join(t.TempDir(), "cms_known_hosts")},
	}
	p := &Phase{cfg: cfg, pool: pool}
	ips := []string{"192.168.10.11", "192.168.10.12"}
	if err := p.cleanKnownHosts(ips); err != nil {
		t.Fatalf("cleanKnownHosts: %v", err)
	}
	if len(pool.forgotten) != len(ips) || pool.forgotten[0] != ips[0] || pool.forgotten[1] != ips[1] {
		t.Fatalf("ForgetHost called with %v, want %v", pool.forgotten, ips)
	}
}
