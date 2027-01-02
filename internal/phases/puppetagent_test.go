package phases

import (
	"strings"
	"testing"
)

func TestPuppetAgentCommandWithServiceKeepsTheDaemonRunning(t *testing.T) {
	cmd := PuppetAgentCommandWithService("puppet.lab.example")
	for _, want := range []string{
		"systemctl stop puppet",
		"puppet agent -t --server 'puppet.lab.example'",
		"systemctl start puppet",
		"systemctl is-active --quiet puppet",
		"systemctl start puppet 2>/dev/null || true",
		"exit $code",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("PuppetAgentCommandWithService() is missing %q:\n%s", want, cmd)
		}
	}
	// Must not embed `|| [ $? -eq 2 ]` before `code=$?`, which would collapse
	// Puppet's exit codes 4 and 6 into 1.
	if strings.Contains(cmd, "|| [ $? -eq 2 ]") {
		t.Errorf("PuppetAgentCommandWithService() collapses non-2 exit codes:\n%s", cmd)
	}
}
