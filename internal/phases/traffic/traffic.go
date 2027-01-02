package traffic

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	cms "github.com/Aitor42/CMS-HA-Infrastructure"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/container"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/dashboards"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/logging"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/shell"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/ssh"
)

const (
	// k6ScriptPath is the embedded k6 profile executed against the CMS.
	k6ScriptPath = "templates/traffic/cms-smoke.js"
	// hostCACertPath is the lab root CA installed system-wide by the PKI
	// phase. When present it is mounted into the k6 container so TLS is
	// verified instead of skipped.
	hostCACertPath = "/usr/local/share/ca-certificates/cms_root_ca.crt"
	// hostCACertCopy is the copy the PKI phase leaves under the deploy
	// account's HOME, which is readable without root.
	hostCACertCopy = ".cms-ha/cms_root_ca.crt"
	// containerCACert is the mount point of the root CA inside the container.
	containerCACert = "/certs/cms_root_ca.crt"
)

// findHostCACert returns the first existing copy of the lab root CA, or "" when
// the PKI phase has not run on this host.
func findHostCACert() string {
	return firstExistingFile(hostCACertCandidates())
}

// hostCACertCandidates lists the places the PKI phase may have left the root
// CA, most privileged first.
func hostCACertCandidates() []string {
	candidates := []string{hostCACertPath}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, hostCACertCopy))
	}
	return candidates
}

// firstExistingFile returns the first path that exists, or "".
func firstExistingFile(paths []string) string {
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// Options configuration for the traffic test.
type Options struct {
	Mode        string // "internal" or "external"
	TargetIP    string // override IP
	Duration    int    // seconds (default 60)
	Concurrency int    // virtual users (default 5)
	WithDB      bool
	Verbose     bool
	// K6Image overrides the pinned k6 image (air-gapped registries, CI mirror).
	K6Image string
}

// Traffic runs the k6 load profile against the CMS entry point.
type Traffic struct {
	cfg  *config.Config
	opts Options
}

// New creates a new k6 traffic runner.
func New(cfg *config.Config, opts Options) *Traffic {
	if opts.Duration <= 0 {
		opts.Duration = 60
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 5
	}
	return &Traffic{
		cfg:  cfg,
		opts: opts,
	}
}

// Run executes the k6 load profile and, optionally, a direct database check.
func (t *Traffic) Run(ctx context.Context) error {
	timer := logging.PhaseStart("Traffic Test Phase (k6)")
	defer timer.End()

	baseURL, err := resolveBaseURL(t.cfg, t.opts)
	if err != nil {
		return err
	}
	logging.Info("Target URL: %s", baseURL)

	script, err := cms.TemplatesFS.ReadFile(k6ScriptPath)
	if err != nil {
		return fmt.Errorf("read embedded k6 script %s: %w", k6ScriptPath, err)
	}
	if err := t.runK6(ctx, baseURL, script); err != nil {
		return err
	}

	// The dashboards are part of the deliverable: an operator opens Grafana to
	// read the test that was just run. Every panel query is evaluated against
	// Prometheus now that the k6 series exist, so a query naming a series k6
	// never exports fails here instead of showing "No data" in the browser.
	if t.cfg.Traffic.PrometheusRWURL != "" {
		if err := t.checkDashboardData(ctx); err != nil {
			return err
		}
	}

	if t.opts.WithDB {
		if err := t.runDBCheck(ctx); err != nil {
			return err
		}
	}
	return nil
}

// checkDashboardData asserts that every panel of the shipped Grafana dashboards
// resolves to at least one series in the Prometheus the load test streamed to.
func (t *Traffic) checkDashboardData(ctx context.Context) error {
	base := dashboards.PrometheusBaseURL(t.cfg.Traffic.PrometheusRWURL)
	logging.Info("Checking the Grafana dashboards against Prometheus (%s)...", base)

	report, err := dashboards.CheckPrometheus(ctx, base)
	if err != nil {
		return fmt.Errorf("dashboard data check failed: %w", err)
	}
	if !report.OK() {
		return fmt.Errorf("dashboard data check failed: %s", report.Error())
	}
	logging.Success("Grafana dashboards: %d/%d panel queries return data", report.Queries, report.Queries)
	return nil
}

// resolveBaseURL derives the entry point to exercise from the options and the
// configured topology. It returns an error instead of synthesising an address
// from a /24 assumption when the configuration does not identify one.
func resolveBaseURL(cfg *config.Config, opts Options) (string, error) {
	if opts.TargetIP != "" {
		if strings.HasPrefix(opts.TargetIP, "http://") || strings.HasPrefix(opts.TargetIP, "https://") {
			return opts.TargetIP, nil
		}
		return "https://" + opts.TargetIP, nil
	}
	if opts.Mode == "internal" {
		if len(cfg.Nodes.CMSFrontends) > 0 && cfg.Nodes.CMSFrontends[0].IP != "" {
			return "http://" + cfg.Nodes.CMSFrontends[0].IP, nil
		}
		return "", fmt.Errorf("traffic mode \"internal\" requires nodes.cms_frontends[0].ip")
	}
	if v := cfg.LBVIP(); v != "" {
		return "https://" + v, nil
	}
	return "", fmt.Errorf("traffic mode %q requires network.main.vip (the keepalived floating address)", opts.Mode)
}

// k6Run groups the parameters that shape the container invocation.
type k6Run struct {
	baseURL  string
	vhost    string
	caCert   string // host path of the CA to mount, empty to skip verification
	rwURL    string // Prometheus remote-write endpoint, empty to disable
	vus      int
	duration int
}

// buildArgs renders the container runtime arguments that run k6. It is a pure
// function so the invocation can be asserted without a container runtime.
func buildArgs(image string, r k6Run) []string {
	args := []string{
		"run", "--rm", "-i",
		// The lab networks live on the hypervisor, so the container shares its
		// network namespace to reach the VIP and the internal CIDR.
		"--network", "host",
		"-e", "BASE_URL=" + r.baseURL,
		"-e", "VHOST=" + r.vhost,
	}
	if r.caCert != "" {
		args = append(args,
			"-v", r.caCert+":"+containerCACert+":ro",
			"-e", "SSL_CERT_FILE="+containerCACert,
		)
	}
	if r.rwURL != "" {
		args = append(args,
			"-e", "K6_PROMETHEUS_RW_SERVER_URL="+r.rwURL,
			// Remote write has no histogram support by default: k6 exports a
			// gauge per requested trend statistic and defaults to p(99) only.
			// The HA dashboard plots the three percentiles the reliability
			// report quotes (p50/p95/p99), so ask for all of them instead of
			// letting the median panel stay empty.
			"-e", "K6_PROMETHEUS_RW_TREND_STATS=p(50),p(95),p(99)",
		)
	}

	args = append(args, image, "run")
	if r.caCert == "" {
		// No CA to mount: fall back to skipping TLS verification; the
		// `cms-ha verify` command still asserts the certificate chain.
		// The flag is `--insecure-skip-tls-verify`: bare `--insecure` was
		// removed from k6 long ago and only produced "unknown flag".
		args = append(args, "--insecure-skip-tls-verify")
	}
	args = append(args, "--vus", strconv.Itoa(r.vus), "--duration", fmt.Sprintf("%ds", r.duration))
	if r.rwURL != "" {
		args = append(args, "--out", "experimental-prometheus-rw")
	}
	// Read the script from stdin (it is embedded in the binary).
	args = append(args, "-")
	return args
}

// runK6 executes the embedded profile inside the pinned k6 container.
func (t *Traffic) runK6(ctx context.Context, baseURL string, script []byte) error {
	runtime, err := container.Runtime()
	if err != nil {
		return fmt.Errorf("the k6 load test requires a container runtime: %w", err)
	}

	image := t.opts.K6Image
	if image == "" {
		image = t.cfg.K6Image()
	}

	caCert := findHostCACert()
	if caCert == "" && t.opts.Verbose {
		logging.Warn("No copy of the lab root CA found; k6 will skip TLS verification")
	}

	args := buildArgs(image, k6Run{
		baseURL:  baseURL,
		vhost:    t.cfg.TrafficVHost(),
		caCert:   caCert,
		rwURL:    t.cfg.Traffic.PrometheusRWURL,
		vus:      t.opts.Concurrency,
		duration: t.opts.Duration,
	})

	logging.Info("Running k6 (%s): vus=%d, duration=%ds", image, t.opts.Concurrency, t.opts.Duration)
	cmd := exec.CommandContext(ctx, runtime, args...)
	cmd.Stdin = bytes.NewReader(script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("k6 load test failed: %w", err)
	}
	logging.Success("k6 load test completed")
	return nil
}

// runDBCheck asserts WordPress data is reachable through the database service
// (an end-to-end check the HTTP profile cannot cover). It validates the
// orchestrator→NodePort network path with a raw TCP dial and then runs a real
// query through the MariaDB pod's own client via SSH + `kubectl exec`, so no SQL
// driver is embedded in the binary.
func (t *Traffic) runDBCheck(ctx context.Context) error {
	logging.Info("Direct MariaDB SQL check")
	// The NodePort lives on the control-plane nodes. Try every configured
	// master so post-failover checks succeed even when master1 is down.
	var masterIPs []string
	for _, m := range t.cfg.Nodes.Masters {
		if m.IP != "" {
			masterIPs = append(masterIPs, m.IP)
		}
	}
	if len(masterIPs) == 0 {
		return fmt.Errorf("DB direct check requires a master node with an address")
	}
	dbPort := t.cfg.Database.Port
	if dbPort == 0 {
		dbPort = 30306
	}
	dbName := t.cfg.Database.Name
	if dbName == "" {
		dbName = "wordpress"
	}
	dbUser := t.cfg.Database.User
	if dbUser == "" {
		dbUser = "wp_user"
	}
	if err := config.RequireSecrets(config.RequiredSecret{Name: "database.password", Value: t.cfg.Database.Password}); err != nil {
		return err
	}

	// End-to-end: the database NodePort must be reachable from the orchestrator
	// on at least one control-plane node.
	var reachableMaster string
	var lastDialErr error
	for _, ip := range masterIPs {
		if err := dialTCP(ctx, ip, dbPort, 10*time.Second); err == nil {
			reachableMaster = ip
			break
		} else {
			lastDialErr = err
		}
	}
	if reachableMaster == "" {
		return fmt.Errorf("DB direct check failed: database NodePort %d is unreachable on all masters: %w", dbPort, lastDialErr)
	}

	pool, err := newTrafficSSHPool(t.cfg)
	if err != nil {
		return fmt.Errorf("DB direct check failed: %w", err)
	}
	defer pool.Close()

	if err := testDBQueries(ctx, pool, reachableMaster, dbUser, t.cfg.Database.Password, dbName); err != nil {
		return fmt.Errorf("DB direct queries failed: %w", err)
	}
	logging.Success("DB queries executed successfully")
	return nil
}

func newTrafficSSHPool(cfg *config.Config) (ssh.Executor, error) {
	timeout := cfg.SSH.ConnectTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	return ssh.NewPoolWithOptions(cfg.SSH.PrivateKey, ssh.Options{
		User:           cfg.SSHUser(),
		KnownHostsFile: cfg.SSHKnownHostsFile(),
		ConnectTimeout: timeout,
	})
}

// dialTCP verifies that host:port accepts a TCP connection within timeout.
func dialTCP(ctx context.Context, host string, port int, timeout time.Duration) error {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return conn.Close()
}

// testDBQueries runs a query against the MariaDB pod using the `mysql` client
// that ships inside the pod image (reached through kubectl on a control-plane
// node). A non-empty result proves WordPress data is loaded.
func testDBQueries(ctx context.Context, pool ssh.Executor, master, user, password, dbName string) error {
	if strings.ContainsAny(password, "\r\n\x00") {
		return fmt.Errorf("database.password cannot contain line breaks or NUL bytes")
	}
	const query = "SELECT option_value FROM wp_options LIMIT 5"
	// Resolve the pod by label so the check does not hard-code the StatefulSet
	// ordinal, then stream a [client] defaults-extra-file over stdin so the DB
	// password never lands in host argv, container argv, or kube-apiserver
	// pods/exec URL query parameters.
	script := fmt.Sprintf(
		"POD=$(kubectl get pod -n cms -l app=mariadb,role=database -o jsonpath='{.items[0].metadata.name}') && "+
			"{ [ -n \"$POD\" ] || { echo 'no MariaDB pod found' >&2; exit 1; }; } && "+
			"kubectl exec -i -n cms \"$POD\" -- mysql --defaults-extra-file=/dev/stdin -h 127.0.0.1 -P 3306 -u %s %s -N -B -e %s",
		shell.Quote(user), shell.Quote(dbName), shell.Quote(query))

	escapedPass := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(password)
	defaultsFile := fmt.Sprintf("[client]\npassword=\"%s\"\n", escapedPass)

	var stdout bytes.Buffer
	stderr, exitCode, err := pool.RunCommandStdin(ctx, master, script, strings.NewReader(defaultsFile), &stdout)
	if err != nil || exitCode != 0 {
		return fmt.Errorf("query through MariaDB pod (exit %d): %v %s", exitCode, err, strings.TrimSpace(stderr))
	}
	if strings.TrimSpace(stdout.String()) == "" {
		return fmt.Errorf("test query returned no data: wp_options is empty or the database is not loaded")
	}
	return nil
}
