package traffic

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func testConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Network.Main.CIDR = "192.168.20.0/24"
	cfg.Network.Internal.CIDR = "192.168.10.0/24"
	cfg.Network.Main.VIP = "192.168.20.100"
	cfg.Nodes.CMSFrontends = []config.NodeDetail{{Name: "main-cms1", IP: "192.168.20.101"}}
	cfg.Traffic = config.TrafficConfig{VHost: "cms.example.test"}
	return cfg
}

func TestResolveBaseURL(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want string
	}{
		{"target with scheme", Options{TargetIP: "http://10.0.0.5:8080"}, "http://10.0.0.5:8080"},
		{"target bare host", Options{TargetIP: "10.0.0.5"}, "https://10.0.0.5"},
		{"external uses the VIP", Options{Mode: "external"}, "https://192.168.20.100"},
		{"internal uses the first frontend", Options{Mode: "internal"}, "http://192.168.20.101"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveBaseURL(testConfig(), tc.opts)
			if err != nil {
				t.Fatalf("resolveBaseURL() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveBaseURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveBaseURL_RequiresAConfiguredTarget(t *testing.T) {
	t.Run("internal without a frontend address", func(t *testing.T) {
		cfg := testConfig()
		cfg.Nodes.CMSFrontends = nil
		if _, err := resolveBaseURL(cfg, Options{Mode: "internal"}); err == nil || !strings.Contains(err.Error(), "cms_frontends") {
			t.Fatalf("resolveBaseURL() error = %v, want the missing frontend error", err)
		}
	})
	t.Run("external without a VIP", func(t *testing.T) {
		cfg := testConfig()
		cfg.Network.Main.VIP = ""
		if _, err := resolveBaseURL(cfg, Options{Mode: "external"}); err == nil || !strings.Contains(err.Error(), "network.main.vip") {
			t.Fatalf("resolveBaseURL() error = %v, want the missing VIP error", err)
		}
	})
}

func TestRunDBCheckRequiresAMaster(t *testing.T) {
	cfg := testConfig()
	cfg.Database.Password = "secret"
	traffic := New(cfg, Options{WithDB: true})

	// Without a master the NodePort is not on the jumpstart address; guessing
	// one would report a misleading "database unreachable" error.
	err := traffic.runDBCheck(context.Background())
	if err == nil || !strings.Contains(err.Error(), "requires a master node") {
		t.Fatalf("runDBCheck() = %v, want the missing-master error", err)
	}
}

func TestBuildArgs_WithCAStreamsToPrometheus(t *testing.T) {
	args := buildArgs("grafana/k6:2.3.0", k6Run{
		baseURL:  "https://192.168.20.100",
		vhost:    "cms.example.test",
		caCert:   hostCACertPath,
		rwURL:    "http://192.168.10.20:9090/api/v1/write",
		vus:      7,
		duration: 90,
	})
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--network host",
		"-e BASE_URL=https://192.168.20.100",
		"-e VHOST=cms.example.test",
		"-v " + hostCACertPath + ":" + containerCACert + ":ro",
		"-e SSL_CERT_FILE=" + containerCACert,
		"-e K6_PROMETHEUS_RW_SERVER_URL=http://192.168.10.20:9090/api/v1/write",
		"-e K6_PROMETHEUS_RW_TREND_STATS=p(50),p(95),p(99)",
		"grafana/k6:2.3.0 run",
		"--vus 7",
		"--duration 90s",
		"--out experimental-prometheus-rw",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q\nfull: %s", want, joined)
		}
	}
	if strings.Contains(joined, "insecure-skip-tls-verify") {
		t.Errorf("TLS verification must not be skipped when a CA is mounted: %s", joined)
	}
	if !strings.HasSuffix(joined, " -") {
		t.Errorf("script must be read from stdin (trailing '-'): %s", joined)
	}
}

func TestBuildArgs_NoCASkipsTLSVerification(t *testing.T) {
	args := buildArgs("grafana/k6:2.3.0", k6Run{
		baseURL:  "https://192.168.20.100",
		vhost:    "cms.example.test",
		vus:      5,
		duration: 60,
	})
	joined := strings.Join(args, " ")

	// k6 removed the bare `--insecure` flag; the load test must use the
	// documented `--insecure-skip-tls-verify`, right after `k6 run`.
	if !strings.Contains(joined, "run --insecure-skip-tls-verify --vus 5") {
		t.Errorf("expected --insecure-skip-tls-verify right after `run`: %s", joined)
	}
	if strings.Contains(joined, "SSL_CERT_FILE") {
		t.Errorf("no CA should be mounted: %s", joined)
	}
	if strings.Contains(joined, "experimental-prometheus-rw") {
		t.Errorf("no remote-write output when prometheus_rw_url is empty: %s", joined)
	}
}

// TestFirstExistingFile covers the CA lookup the load test performs before it
// mounts the certificate into the k6 container: the home copy the PKI phase
// leaves for the unprivileged account must be used when it is there, and a
// missing CA must fall through to skipping verification instead of failing.
func TestFirstExistingFile(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "present.crt")
	if err := os.WriteFile(present, []byte("cert"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.crt")

	if got := firstExistingFile([]string{missing, present}); got != present {
		t.Errorf("firstExistingFile = %q, want %q", got, present)
	}
	if got := firstExistingFile([]string{missing}); got != "" {
		t.Errorf("firstExistingFile with no match = %q, want empty", got)
	}
	if got := firstExistingFile(nil); got != "" {
		t.Errorf("firstExistingFile(nil) = %q, want empty", got)
	}
}

type stdinCapturingExecutor struct {
	testutil.FakeExecutor
	lastCmd   string
	lastStdin string
	out       string
}

func (e *stdinCapturingExecutor) RunCommandStdin(_ context.Context, _, cmd string, stdin io.Reader, dst io.Writer) (string, int, error) {
	e.lastCmd = cmd
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		e.lastStdin = string(b)
	}
	if dst != nil {
		_, _ = io.WriteString(dst, e.out)
	}
	return "", 0, nil
}

func TestDBQueriesStreamsPasswordViaStdinNotArgv(t *testing.T) {
	const secret = "super-secret-db-pass!"
	exec := &stdinCapturingExecutor{out: "http://cms.example.test\n"}
	if err := testDBQueries(t.Context(), exec, "192.168.10.11", "wp_user", secret, "wordpress"); err != nil {
		t.Fatalf("testDBQueries: %v", err)
	}
	if strings.Contains(exec.lastCmd, secret) || strings.Contains(exec.lastCmd, "MYSQL_PWD=") {
		t.Fatalf("DB password leaked into remote command/argv: %q", exec.lastCmd)
	}
	if !strings.Contains(exec.lastStdin, secret) {
		t.Fatalf("DB password not passed via stdin: %q", exec.lastStdin)
	}
	if !strings.Contains(exec.lastCmd, `[ -n "$POD" ]`) {
		t.Fatalf("command does not guard against empty $POD: %q", exec.lastCmd)
	}
	for _, bad := range []string{"pass\nssl=0", "pass\rfoo", "pass\x00bar"} {
		if err := testDBQueries(t.Context(), exec, "192.168.10.11", "wp_user", bad, "wordpress"); err == nil {
			t.Fatalf("testDBQueries accepted password with control char %q", bad)
		}
	}
}
