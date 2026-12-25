package tests

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSSHTestScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestSSHPuppetConvergesSocketActivatedListener pins the fix for the 2026-12-20
// run 155 hang: Ubuntu 24.04 socket-activates sshd, so Puppet must not force a
// running `sshd` service while ssh.socket owns port 22.
func TestSSHPuppetConvergesSocketActivatedListener(t *testing.T) {
	base := readRepoFile(t, "puppet/modules/role/manifests/base.pp")
	for _, forbidden := range []string{
		"service { 'sshd':",
		"Service['sshd']",
		"systemctl start ssh.service",
		"systemctl restart ssh.service",
		"systemctl reload-or-restart",
	} {
		if strings.Contains(base, forbidden) {
			t.Errorf("base.pp still contains unsafe SSH service management %q", forbidden)
		}
	}
	for _, want := range []string{
		"file { '/usr/local/sbin/cms-ha-manage-ssh.sh':",
		"source  => 'puppet:///modules/role/cms-ha/cms-manage-ssh.sh',",
		"exec { 'ssh-listener-ready':",
		"command => '/usr/local/sbin/cms-ha-manage-ssh.sh ready',",
		"unless  => '/usr/local/sbin/cms-ha-manage-ssh.sh check',",
		"exec { 'reload-ssh-config':",
		"command     => '/usr/local/sbin/cms-ha-manage-ssh.sh reload',",
		"notify  => Exec['reload-ssh-config'],",
		"refreshonly => true,",
		"timeout => 60,",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("base.pp missing SSH socket-activation handling %q", want)
		}
	}

	helper := readRepoFile(t, "puppet/modules/role/files/cms-ha/cms-manage-ssh.sh")
	for _, want := range []string{
		"systemctl enable --now ssh.socket",
		"systemctl enable --now ssh.service",
		"systemctl reload ssh.service",
		"/usr/sbin/sshd -t",
	} {
		if !strings.Contains(helper, want) {
			t.Errorf("SSH helper missing %q", want)
		}
	}

	systemctl := `#!/bin/sh
case "$1" in
  cat)
    [ "$2" = ssh.socket ] && [ -f "$TEST_DIR/ssh.socket.present" ]
    ;;
  is-active)
    [ -f "$TEST_DIR/$3.active" ]
    ;;
  is-enabled)
    [ -f "$TEST_DIR/$3.enabled" ]
    ;;
  enable)
    printf '%s\n' "$*" >> "$TEST_DIR/actions"
    shift
    now=0
    if [ "$1" = --now ]; then now=1; shift; fi
    : > "$TEST_DIR/$1.enabled"
    [ "$now" = 0 ] || : > "$TEST_DIR/$1.active"
    ;;
  reload)
    printf '%s\n' "$*" >> "$TEST_DIR/actions"
    [ -f "$TEST_DIR/$2.active" ]
    ;;
  *)
    exit 97
    ;;
esac
`

	writeHelper := func(t *testing.T, dir string) string {
		t.Helper()
		fake := filepath.Join(dir, "systemctl")
		writeSSHTestScript(t, fake, systemctl)
		path := filepath.Join(dir, "cms-manage-ssh.sh")
		writeSSHTestScript(t, path, strings.ReplaceAll(helper, "/bin/systemctl", fake))
		return path
	}

	t.Run("listener convergence", func(t *testing.T) {
		for _, tc := range []struct {
			name                                          string
			socketPresent, socketActive, socketEnabled    bool
			serviceActive, serviceEnabled                 bool
			wantAction                                    string
			wantFinalServiceActive, wantFinalSocketActive bool
		}{
			{name: "socket active and enabled", socketPresent: true, socketActive: true, socketEnabled: true, wantFinalSocketActive: true},
			{name: "socket enabled but inactive", socketPresent: true, socketEnabled: true, wantAction: "enable --now ssh.socket", wantFinalSocketActive: true},
			{name: "socket active but disabled", socketPresent: true, socketActive: true, wantAction: "enable --now ssh.socket", wantFinalSocketActive: true},
			{name: "legacy service active and enabled", serviceActive: true, serviceEnabled: true, wantFinalServiceActive: true},
			{name: "legacy active service only needs enable", serviceActive: true, wantAction: "enable ssh.service", wantFinalServiceActive: true},
			{name: "no listener enables service", wantAction: "enable --now ssh.service", wantFinalServiceActive: true},
			{name: "legacy active service keeps socket untouched", socketPresent: true, serviceActive: true, wantAction: "enable ssh.service", wantFinalServiceActive: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				set := func(name string, yes bool) {
					if yes {
						writeSSHTestScript(t, filepath.Join(dir, name), "")
					}
				}
				set("ssh.socket.present", tc.socketPresent)
				set("ssh.socket.active", tc.socketActive)
				set("ssh.socket.enabled", tc.socketEnabled)
				set("ssh.service.active", tc.serviceActive)
				set("ssh.service.enabled", tc.serviceEnabled)
				script := writeHelper(t, dir)

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				run := func(action string) error {
					cmd := exec.CommandContext(ctx, "sh", script, action)
					cmd.Env = append(os.Environ(), "TEST_DIR="+dir)
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Logf("helper %s: %v: %s", action, err, out)
					}
					return err
				}

				if err := run("check"); err == nil {
					if tc.wantAction != "" {
						t.Fatalf("check reported converged before action %q", tc.wantAction)
					}
				} else {
					if cmdErr := run("ready"); cmdErr != nil {
						t.Fatalf("ready failed: %v", cmdErr)
					}
				}
				actions, _ := os.ReadFile(filepath.Join(dir, "actions"))
				if tc.wantAction == "" {
					if len(actions) != 0 {
						t.Errorf("converged listener changed systemd state: %s", actions)
					}
				} else if !strings.Contains(string(actions), tc.wantAction) {
					t.Errorf("actions = %q, want %q", actions, tc.wantAction)
				}
				if got := fileExists(filepath.Join(dir, "ssh.service.active")); got != tc.wantFinalServiceActive {
					t.Errorf("service active = %v, want %v (%s)", got, tc.wantFinalServiceActive, actions)
				}
				if got := fileExists(filepath.Join(dir, "ssh.socket.active")); got != tc.wantFinalSocketActive {
					t.Errorf("socket active = %v, want %v (%s)", got, tc.wantFinalSocketActive, actions)
				}
			})
		}
	})

	t.Run("reload validates and only reloads active daemon", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			serviceActive bool
			sshdExit      string
			wantReload    bool
			wantError     bool
		}{
			{name: "active daemon reloads", serviceActive: true, wantReload: true},
			{name: "socket-activated idle daemon does not start", serviceActive: false},
			{name: "invalid config aborts before reload", serviceActive: true, sshdExit: "1", wantError: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if tc.serviceActive {
					writeSSHTestScript(t, filepath.Join(dir, "ssh.service.active"), "")
				}
				fakeInstall := filepath.Join(dir, "install")
				writeSSHTestScript(t, fakeInstall, "#!/bin/sh\necho \"install $*\" >> \"$TEST_DIR/actions\"\n")
				fakeSSHD := filepath.Join(dir, "sshd")
				writeSSHTestScript(t, fakeSSHD, "#!/bin/sh\necho \"sshd $*\" >> \"$TEST_DIR/actions\"\nexit \"${SSHD_EXIT:-0}\"\n")
				script := writeHelper(t, dir)
				body, err := os.ReadFile(script)
				if err != nil {
					t.Fatal(err)
				}
				rewritten := strings.NewReplacer(
					"/usr/bin/install", fakeInstall,
					"/usr/sbin/sshd", fakeSSHD,
				).Replace(string(body))
				writeSSHTestScript(t, script, rewritten)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", script, "reload")
				cmd.Env = append(os.Environ(), "TEST_DIR="+dir, "SSHD_EXIT="+tc.sshdExit)
				out, err := cmd.CombinedOutput()
				if (err != nil) != tc.wantError {
					t.Fatalf("reload error = %v, want %v: %s", err, tc.wantError, out)
				}
				actions, _ := os.ReadFile(filepath.Join(dir, "actions"))
				if !strings.Contains(string(actions), "install -d -m 0755 /run/sshd") {
					t.Errorf("reload did not ensure /run/sshd exists: %s", actions)
				}
				if !strings.Contains(string(actions), "sshd -t") {
					t.Errorf("config was not validated before reload: %s", actions)
				}
				if got := strings.Contains(string(actions), "reload ssh.service"); got != tc.wantReload {
					t.Errorf("reload = %v, want %v: %s", got, tc.wantReload, actions)
				}
			})
		}
	})
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
