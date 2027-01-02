package verify

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/libvirt"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/logging"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/retry"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/shell"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/ssh"
)

// lbRootCAPath is where the PKI phase installs the internal root CA on every
// node; the verify phase uses it to check the balancer certificate chain.
const lbRootCAPath = "/usr/local/share/ca-certificates/cms_root_ca.crt"

// stackReadyRetry bounds the wait for a just-deployed lab to start serving.
// Verification runs immediately after the deploy and the cluster can still be
// settling then: on the 2026-11-30 nightly both masters restarted k3s while
// the monitoring/CA phases were running, so the database NodePort refused
// connections for the first ~45 s of verification and every DB-dependent check
// failed. A stack that never answers still fails every check afterwards; this
// only absorbs the window in which the cluster heals on its own.
//
// It is a variable so tests can shrink the backoff.
var stackReadyRetry = retry.Config{
	MaxAttempts: 24,
	Interval:    5 * time.Second,
	MaxInterval: 15 * time.Second,
	Timeout:     3 * time.Minute,
}

// monitoringProbeRetry gives Prometheus one scrape cycle to catch up with a
// stack that just came back. The blackbox probes scrape every 15 s, so right
// after waitForStackReady sees the CMS answer again the last stored
// probe_success can still be the failure from the previous cycle.
var monitoringProbeRetry = retry.Config{
	MaxAttempts: 8,
	Interval:    5 * time.Second,
	MaxInterval: 15 * time.Second,
	Timeout:     90 * time.Second,
}

// grafanaReadyRetry absorbs Grafana's own startup work. The unit binds the
// HTTP listener and answers /api/health before the dashboard provisioning and
// the search index have finished; under a CPU-starved monitor node those
// background writers hold Grafana's SQLite database long enough for the
// authenticated API to answer 500 "sqlstore.max-retries-reached" (nightly
// 48074019267). Retrying a transient 5xx is not hiding a real failure: a
// Grafana that never settles exhausts the budget and still fails verification.
var grafanaReadyRetry = retry.Config{
	MaxAttempts: 12,
	Interval:    5 * time.Second,
	MaxInterval: 15 * time.Second,
	Timeout:     90 * time.Second,
}

// Verifier holds the dependencies needed to check the deployment.
type Verifier struct {
	cfg     *config.Config
	ssh     ssh.Executor
	libvirt *libvirt.Client
}

// NewVerifier initializes a new Verifier.
func NewVerifier(cfg *config.Config, s ssh.Executor, l *libvirt.Client) *Verifier {
	return &Verifier{cfg: cfg, ssh: s, libvirt: l}
}

// CheckResult holds the status of an infrastructure check.
type CheckResult struct {
	Phase   string
	Name    string
	Pass    bool
	Details string
}

// waitForStackReady gives the lab a bounded chance to answer before the
// snapshot checks start. It polls the CMS entry point the clients use (the
// keepalived VIP with the configured vhost), so a 500 from WordPress while
// MariaDB is still coming back - or a refused connection while kube-proxy
// reinstalls the NodePort - does not fail every downstream check.
func (v *Verifier) waitForStackReady(ctx context.Context) {
	if v.cfg == nil || v.cfg.LBVIP() == "" {
		return
	}
	site := v.site()
	attempts := 0
	var last string
	err := retry.DoContext(ctx, stackReadyRetry, func(attemptCtx context.Context) error {
		attempts++
		status, body, err := httpGetWithClient(attemptCtx, cmsHTTPClient, site.httpsBase+"/", site.vhost, functionalTimeout)
		switch {
		case err != nil:
			last = err.Error()
			return err
		case status != http.StatusOK:
			last = fmt.Sprintf("HTTP %d", status)
			return fmt.Errorf("%s", last)
		case !strings.Contains(strings.ToLower(body), "wp-"):
			last = "HTTP 200 without WordPress markup"
			return fmt.Errorf("%s", last)
		}
		return nil
	})
	if err != nil {
		logging.Warn("the CMS did not answer before verification (%s); running the checks anyway", last)
		return
	}
	if attempts > 1 {
		logging.Info("CMS answered after %d attempt(s) while the lab settled", attempts)
	}
}

// VerifyAll executes a full infrastructure health check concurrently.
func (v *Verifier) VerifyAll(ctx context.Context) error {
	timer := logging.PhaseStart("Infrastructure Verification")
	defer timer.End()

	v.waitForStackReady(ctx)

	checks := []func(ctx context.Context) CheckResult{
		v.phase00,
		v.phase01,
		v.phase02,
		v.phase03,
		v.phase04,
		v.phase05,
		v.phase06,
		v.phase07,
		v.phase08,
		v.phase10,
	}

	results := make([]CheckResult, len(checks))
	var wg sync.WaitGroup

	for i, chk := range checks {
		idx := i
		f := chk
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = f(ctx)
		}()
	}

	wg.Wait()

	allPassed := true
	for _, res := range results {
		v.printResult(res.Phase, res.Name, res.Pass, res.Details)
		if !res.Pass {
			allPassed = false
		}
	}

	if !allPassed {
		return fmt.Errorf("infrastructure verification failed: one or more checks did not pass")
	}

	return nil
}

func (v *Verifier) printResult(phase, name string, pass bool, details string) {
	status := "[FAIL]"
	if pass {
		status = "[PASS]"
	}
	msg := fmt.Sprintf("%s - %s: %s", phase, name, status)
	if details != "" {
		msg += " (" + details + ")"
	}
	if pass {
		logging.Success("%s", msg)
	} else {
		logging.Error("%s", msg)
	}
}

func (v *Verifier) phase00(ctx context.Context) CheckResult {
	running, err := v.libvirt.ListRunning(ctx)
	pass := err == nil && len(running) > 0
	return CheckResult{"Phase 00", "Libvirt VMs & Networks", pass, fmt.Sprintf("%d running VMs", len(running))}
}

func (v *Verifier) phase01(ctx context.Context) CheckResult {
	// bind9 and named are aliases for the same resolver on Ubuntu 24.04;
	// use --quiet so an inactive/absent alias never pollutes stdout, and
	// require cobbler system list to exit 0.
	cmd := `set -o pipefail; { for unit in cobblerd apache2 isc-dhcp-server tftpd-hpa; do systemctl is-active --quiet "$unit" && echo active || echo inactive; done; ((systemctl is-active --quiet bind9 || systemctl is-active --quiet named) && echo active || echo inactive); } | sort -u; echo "---CMS_DELIM---"; out=$(cobbler system list 2>/dev/null) && printf '%s\n' "$out" | awk 'NF { c++ } END { print c+0 }'`
	out, _, code, err := v.ssh.RunCommand(ctx, v.cfg.Nodes.Jumpstart.IP, cmd)
	parts := strings.Split(out, "---CMS_DELIM---")
	servicesOut := ""
	sysCount := ""
	if len(parts) >= 2 {
		servicesOut = parts[0]
		sysCount = strings.TrimSpace(parts[1])
	} else {
		servicesOut = out
	}
	pass := err == nil && code == 0 && serviceStatesActive(servicesOut)
	if sysCount == "0" || sysCount == "" {
		pass = false
	}
	details := fmt.Sprintf("Systems: %s", sysCount)
	return CheckResult{"Phase 01", "Cobbler Services & Systems", pass, details}
}

// serviceStatesActive checks every `systemctl is-active` state token; a
// multi-unit invocation prints one state per line and the SSH output carries
// one state per line (sorted), with no extra noise.
func serviceStatesActive(out string) bool {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		if f != "active" {
			return false
		}
	}
	return true
}

// countReadyNodes counts the nodes reported Ready in `kubectl get nodes`
// output. "NotReady" contains the substring "Ready", so the negative form has
// to be excluded explicitly, and the header line does not match either.
func countReadyNodes(nodesOut string) int {
	ready := 0
	for _, line := range strings.Split(nodesOut, "\n") {
		if strings.Contains(line, "NotReady") || !strings.Contains(line, "Ready") {
			continue
		}
		ready++
	}
	return ready
}

func (v *Verifier) phase02(ctx context.Context) CheckResult {
	// Count only entries under "Signed Certificates:" up to the next section
	// header so the section heading itself and requested/revoked certs are
	// never counted as signed certificates.
	cmd := `systemctl is-active puppetserver; echo "---CMS_DELIM---"; puppetserver ca list --all 2>/dev/null | awk '/^Signed Certificates:/{s=1;next} /^[A-Za-z].*:/{s=0} s && /\(SHA256\)/{c++} END{print c+0}'`
	out, _, _, err := v.ssh.RunCommand(ctx, v.cfg.Nodes.Jumpstart.IP, cmd)
	parts := strings.Split(out, "---CMS_DELIM---")
	svcOut := ""
	certCount := ""
	if len(parts) >= 2 {
		svcOut = strings.TrimSpace(parts[0])
		certCount = strings.TrimSpace(parts[1])
	} else {
		svcOut = strings.TrimSpace(out)
	}
	pass := err == nil && svcOut == "active"
	if certCount == "0" || certCount == "" {
		pass = false
	}
	return CheckResult{"Phase 02", "Puppet Server & Certs", pass, fmt.Sprintf("Certs: %s", certCount)}
}

func (v *Verifier) phase03(ctx context.Context) CheckResult {
	var lbIPs []string
	for _, lb := range v.cfg.Nodes.LBs {
		if lb.IP != "" {
			lbIPs = append(lbIPs, lb.IP)
		}
	}
	pass := true
	var issues []string

	// The load balancers must serve a certificate issued by the internal CA
	// (not the self-signed bootstrap) that is valid for at least
	// pki.cert_min_valid_days and chains to the distributed root CA. `-checkend`
	// makes openssl exit non-zero when the certificate expires before the given
	// number of seconds; the chain checks also prove every SAN the balancer
	// serves (DNS names, the VIP and both balancer addresses) is present.
	minDays := v.cfg.LBTLSCertMinValidDays()
	caName := v.cfg.PKICommonName()
	sans := v.cfg.LBTLSSANs()
	lbCmd := fmt.Sprintf("systemctl is-active nginx && systemctl is-active keepalived && "+
		"openssl x509 -in /etc/nginx/ssl/cms.crt -noout -issuer -checkend %d && %strue",
		minDays*86400, certificateChainChecks(sans))

	resLB := v.ssh.RunParallel(ctx, lbIPs, lbCmd)
	for _, r := range resLB {
		if r.Err != nil || r.ExitCode != 0 {
			pass = false
			issues = append(issues, fmt.Sprintf("%s: services or certificate check failed", r.Host))
			continue
		}
		if !strings.Contains(r.Output, caName) {
			pass = false
			issues = append(issues, fmt.Sprintf("%s: certificate not issued by %q", r.Host, caName))
		}
	}

	// Exactly one balancer must hold the keepalived VIP. "keepalived is active"
	// on both nodes is also true when nobody owns the VIP (no MASTER) or when
	// both claim it (VRRP split); either case breaks the router DNAT path.
	vip := v.cfg.LBVIP()
	holders := []string{}
	resVIP := v.ssh.RunParallel(ctx, lbIPs, "ip -4 -o addr show")
	for _, r := range resVIP {
		if r.Err != nil || r.ExitCode != 0 {
			pass = false
			issues = append(issues, fmt.Sprintf("%s: cannot list addresses", r.Host))
			continue
		}
		if outputHasIPv4(r.Output, vip) {
			holders = append(holders, r.Host)
		}
	}
	if vip == "" {
		pass = false
		issues = append(issues, "network.main.vip is not configured")
	} else if len(holders) != 1 {
		pass = false
		issues = append(issues, fmt.Sprintf("VIP %s must be held by exactly one load balancer, holders: %v", vip, holders))
	}

	var cmsIPs []string
	for _, cms := range v.cfg.Nodes.CMSFrontends {
		if cms.IP != "" {
			cmsIPs = append(cmsIPs, cms.IP)
		}
	}
	if len(cmsIPs) == 0 {
		pass = false
		issues = append(issues, "no CMS frontend nodes with an IP are configured")
	}
	resApache := v.ssh.RunParallel(ctx, cmsIPs, "systemctl is-active apache2 && mountpoint -q /var/www/html/wp-content/uploads")
	for _, r := range resApache {
		if r.Err != nil || r.ExitCode != 0 {
			pass = false
			issues = append(issues, fmt.Sprintf("%s: apache2 or uploads mount failed", r.Host))
		}
	}

	details := ""
	if len(issues) > 0 {
		details = strings.Join(issues, "; ")
	} else if len(lbIPs) > 0 {
		details = fmt.Sprintf("certificate issued by %q, valid > %d days, chain and %d SANs verified",
			caName, minDays, len(sans))
	}
	return CheckResult{"Phase 03", "Nginx & Apache & SSL", pass, details}
}

// certificateChainChecks renders the openssl verify commands that prove the
// installed balancer certificate chains to the internal root CA and covers
// every SAN the balancers serve. IP SANs need -verify_ip; DNS names need
// -verify_hostname. The installed file also carries the intermediate CA that
// `step ca certificate` writes, so it is passed as -untrusted; without it
// openssl only sees the leaf and cannot build the chain to the root. Each
// command prints its error to stdout so a failure reaches the verification
// report.
func certificateChainChecks(sans []string) string {
	var checks strings.Builder
	for _, san := range sans {
		if san == "" {
			continue
		}
		flag := "-verify_hostname"
		if net.ParseIP(san) != nil {
			flag = "-verify_ip"
		}
		fmt.Fprintf(&checks, "openssl verify -CAfile %s -untrusted /etc/nginx/ssl/cms.crt %s %s /etc/nginx/ssl/cms.crt 2>&1 && ",
			shell.Quote(lbRootCAPath), flag, shell.Quote(san))
	}
	return checks.String()
}

func (v *Verifier) phase04(ctx context.Context) CheckResult {
	master, ok := v.cfg.FirstMaster()
	if !ok {
		return CheckResult{"Phase 04", "K3s & MariaDB Pod", false, "No master node configured"}
	}

	// Query the exact StatefulSet pod (both phase and Ready condition), not
	// every pod carrying app=mariadb: backup and restore CronJob pods share
	// that label and can be Running while the database itself is Pending or
	// CrashLooping. Preserve kubectl get nodes' exit status so API failures
	// surface cleanly instead of being masked by `|| true`.
	cmd := `nodes_out=$(kubectl --request-timeout=10s get nodes --no-headers) || exit $?; printf '%s\n---CMS_DELIM---\n' "$nodes_out"; kubectl --request-timeout=10s get pod mariadb-0 -n cms -o jsonpath='{.status.phase} {.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true`

	expectedNodes := make([]config.NodeDetail, 0, len(v.cfg.Nodes.Masters)+len(v.cfg.Nodes.Workers))
	expectedNodes = append(expectedNodes, v.cfg.Nodes.Masters...)
	expectedNodes = append(expectedNodes, v.cfg.Nodes.Workers...)
	wantNodes := len(expectedNodes)
	wantEtcd := len(v.cfg.Nodes.Masters)

	readyNodes := 0
	etcdMembers := 0
	mariadbRunning := false
	problem := ""
	pass := false

	// A k3s restart - the process can be lost to the OOM killer on the small CI
	// guests - leaves the API server unreachable for a few seconds. A single
	// shot would fail the whole verification for that blip, so retry within a
	// bounded budget, mirroring the deploy phase's own etcd check (3 minutes):
	// under the parallel verify storm a small master can starve kubectl well
	// past the 10s request timeouts (run 42496928670). Timeout is the overall
	// budget shared by every attempt, not a per-attempt deadline.
	_ = retry.DoContext(ctx, retry.Config{MaxAttempts: 40, Interval: 3 * time.Second, MaxInterval: 6 * time.Second, Timeout: 3 * time.Minute}, func(attemptCtx context.Context) error {
		out, errOut, code, err := v.ssh.RunCommand(attemptCtx, master.IP, cmd)
		parts := strings.Split(out, "---CMS_DELIM---")
		nodesOut := out
		podOut := ""
		if len(parts) >= 2 {
			nodesOut = parts[0]
			podOut = strings.TrimSpace(parts[1])
		}

		ready := readyNodeNames(nodesOut)
		readyNodes = 0
		var missingNodes []string
		for _, node := range expectedNodes {
			if ready[node.Name] || ready[node.FQDN] {
				readyNodes++
			} else {
				missingNodes = append(missingNodes, node.Name)
			}
		}

		// etcd must report every configured master by name, otherwise the
		// cluster has no real quorum even though the nodes look Ready. K3s
		// keeps etcd inside the server process, so members are the nodes
		// carrying the etcd role label rather than kube-system pods. Extra
		// stale node objects are tolerated.
		members := etcdMemberNames(nodesOut)
		etcdMembers = 0
		var missingEtcd []string
		for _, node := range v.cfg.Nodes.Masters {
			if members[node.Name] || members[node.FQDN] {
				etcdMembers++
			} else {
				missingEtcd = append(missingEtcd, node.Name)
			}
		}

		podFields := strings.Fields(podOut)
		mariadbRunning = len(podFields) >= 2 && podFields[0] == "Running" && podFields[1] == "True"
		pass = err == nil && code == 0 && wantNodes > 0 &&
			len(missingNodes) == 0 && len(missingEtcd) == 0 && mariadbRunning
		if pass {
			problem = ""
			return nil
		}

		switch {
		case err != nil:
			problem = fmt.Sprintf("ssh: %v", err)
		case code != 0:
			problem = fmt.Sprintf("kubectl failed with exit code %d", code)
		case len(missingNodes) > 0:
			problem = fmt.Sprintf("nodes not Ready: %s", strings.Join(missingNodes, ", "))
		case len(missingEtcd) > 0:
			problem = fmt.Sprintf("etcd members missing: %s", strings.Join(missingEtcd, ", "))
		case !mariadbRunning:
			problem = fmt.Sprintf("mariadb-0 is not Running and Ready (%q)", podOut)
		default:
			problem = "cluster check failed"
		}
		if msg := strings.TrimSpace(errOut); msg != "" {
			// kubectl repeats the same message for each call in the session.
			lines := strings.Split(msg, "\n")
			problem += ": " + strings.TrimSpace(lines[len(lines)-1])
		}
		return fmt.Errorf("%s", problem)
	})

	details := fmt.Sprintf("ready nodes: %d/%d, etcd members: %d/%d, MariaDB: %t", readyNodes, wantNodes, etcdMembers, wantEtcd, mariadbRunning)
	if !pass && problem != "" {
		details += "; " + problem
	}
	return CheckResult{"Phase 04", "K3s & MariaDB Pod", pass, details}
}

// readyNodeNames parses `kubectl get nodes --no-headers` and returns the names
// whose STATUS column starts with Ready. "NotReady" contains "Ready", so the
// prefix check is deliberate; cordoned nodes still count.
func readyNodeNames(out string) map[string]bool {
	ready := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "Ready") {
			continue
		}
		ready[fields[0]] = true
	}
	return ready
}

// etcdMemberNames returns the node names carrying the etcd role label, parsed
// from a plain `kubectl get nodes --no-headers` listing: the ROLES column
// (fields[2]) of the same listing the readiness count uses. Selecting with the
// label would duplicate the listing as a second kubectl start, which a
// CPU-starved master may not answer in time; a stale object with the label
// must not make a missing member look present, so callers compare against the
// configured names.
func etcdMemberNames(out string) map[string]bool {
	members := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.Contains(fields[2], "etcd") {
			continue
		}
		members[fields[0]] = true
	}
	return members
}

func (v *Verifier) phase05(ctx context.Context) CheckResult {
	// `systemctl is-active` alone passes while a listener is still starting or
	// after Prometheus rejected a rule file on reload. Probe the same endpoints
	// the monitoring phase waits for, and confirm the rule groups are loaded.
	//
	// The probes are retried: the monitoring phase hands over as soon as
	// /api/health answers once, but Grafana's dashboard provisioning and search
	// index can keep the SQLite database locked afterwards, making the health
	// endpoint answer 500 for a few dozen seconds (nightly 48074019267).
	cmd := "systemctl is-active prometheus grafana-server prometheus-alertmanager && " +
		"curl -fsS --max-time 3 -o /dev/null http://127.0.0.1:3000/api/health && " +
		"curl -fsS --max-time 3 -o /dev/null http://127.0.0.1:9090/-/ready && " +
		"curl -fsS --max-time 3 -o /dev/null http://127.0.0.1:9093/-/ready && " +
		`curl -fsS --max-time 3 http://127.0.0.1:9090/api/v1/rules | grep -qE '"name"[[:space:]]*:[[:space:]]*"infrastructure"'`

	var (
		out      string
		errOut   string
		exitCode int
		attempts int
	)
	err := retry.DoContext(ctx, grafanaReadyRetry, func(attemptCtx context.Context) error {
		attempts++
		var runErr error
		out, errOut, exitCode, runErr = v.ssh.RunCommand(attemptCtx, v.cfg.Nodes.Monitor.IP, cmd)
		if runErr != nil {
			return runErr
		}
		if exitCode != 0 {
			return fmt.Errorf("readiness command exited %d", exitCode)
		}
		return nil
	})

	pass := err == nil && serviceStatesActive(out)
	details := ""
	if pass {
		details = "services active, Grafana health OK, Prometheus and Alertmanager ready, alert rules loaded"
	} else {
		// Keep the failed probe's output: an empty detail was all the nightly
		// 48074019267 report had to explain the failure.
		details = fmt.Sprintf("readiness check failed after %d attempt(s)", attempts)
		if err != nil {
			details += ": " + err.Error()
		}
		if msg := strings.TrimSpace(errOut); msg != "" {
			details += "; stderr: " + msg
		}
		if msg := strings.TrimSpace(out); msg != "" {
			details += "; output: " + msg
		}
	}
	return CheckResult{"Phase 05", "Prometheus & Grafana", pass, details}
}

func (v *Verifier) phase06(ctx context.Context) CheckResult {
	cmd := `cat /proc/sys/net/ipv4/ip_forward; echo "---CMS_DELIM---"; ufw status`
	out, _, _, err := v.ssh.RunCommand(ctx, v.cfg.Nodes.Router.IP, cmd)
	parts := strings.Split(out, "---CMS_DELIM---")
	fwdOut := ""
	ufwOut := ""
	if len(parts) >= 2 {
		fwdOut = strings.TrimSpace(parts[0])
		ufwOut = parts[1]
	} else {
		fwdOut = strings.TrimSpace(out)
	}
	pass := err == nil && fwdOut == "1" && strings.Contains(ufwOut, "Status: active")
	return CheckResult{"Phase 06", "Router UFW & IP Forward", pass, ""}
}

func (v *Verifier) phase07(ctx context.Context) CheckResult {
	var drbdIPs []string
	for _, m := range v.cfg.Nodes.Masters {
		if m.IP != "" {
			drbdIPs = append(drbdIPs, m.IP)
			if len(drbdIPs) == 2 {
				break
			}
		}
	}
	if len(drbdIPs) < 2 {
		return CheckResult{"Phase 07", "DRBD Status", false, "Requires at least 2 master nodes with IPs for DRBD"}
	}
	res := v.ssh.RunParallel(ctx, drbdIPs, "drbdadm role cms_data && drbdadm dstate cms_data && drbdadm cstate cms_data")
	primaries := 0
	secondaries := 0
	var issues []string
	for _, r := range res {
		if r.Err != nil || r.ExitCode != 0 {
			issues = append(issues, fmt.Sprintf("%s: drbdadm failed", r.Host))
			continue
		}
		lines := strings.Split(strings.TrimSpace(r.Output), "\n")
		if len(lines) < 3 {
			issues = append(issues, fmt.Sprintf("%s: incomplete DRBD state %q", r.Host, strings.TrimSpace(r.Output)))
			continue
		}
		rolePair := strings.TrimSpace(lines[0])
		dstate := strings.TrimSpace(lines[1])
		cstate := strings.TrimSpace(lines[2])
		localRole, _, _ := strings.Cut(rolePair, "/")
		switch localRole {
		case "Primary":
			primaries++
		case "Secondary":
			secondaries++
		default:
			issues = append(issues, fmt.Sprintf("%s: unexpected role %q", r.Host, rolePair))
		}
		if dstate != "UpToDate/UpToDate" {
			issues = append(issues, fmt.Sprintf("%s: dstate=%s", r.Host, dstate))
		}
		if cstate != "Connected" && cstate != "Established" {
			issues = append(issues, fmt.Sprintf("%s: cstate=%s", r.Host, cstate))
		}
	}
	if primaries != 1 || secondaries != 1 {
		issues = append(issues, fmt.Sprintf("expected 1 Primary and 1 Secondary, got %d Primary / %d Secondary", primaries, secondaries))
	}
	if len(issues) > 0 {
		return CheckResult{"Phase 07", "DRBD Status", false, strings.Join(issues, "; ")}
	}
	return CheckResult{"Phase 07", "DRBD Status", true, fmt.Sprintf("Primary/Secondary UpToDate Connected (%s, %s)", drbdIPs[0], drbdIPs[1])}
}

// outputHasIPv4 reports whether `ip -4 -o addr show` output contains the given
// address. Matching a bare substring would accept 192.168.20.1001, so compare
// the address column after stripping the prefix length.
func outputHasIPv4(output, addr string) bool {
	if addr == "" {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			if f != "inet" || i+1 >= len(fields) {
				continue
			}
			if got, _, _ := strings.Cut(fields[i+1], "/"); got == addr {
				return true
			}
		}
	}
	return false
}
