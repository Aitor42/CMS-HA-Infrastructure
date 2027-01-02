package puppet

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
	"gopkg.in/yaml.v3"
)

// TestOrderCatalogNodesStartsHeaviestRolesFirst pins storage first (frontends
// depend on its NFS export) and then the longest-processing-time-first order:
// the frontends and the monitor do the most package work, so prioritizing them
// lets the concurrency window drain evenly instead of leaving their runtime as
// the tail.
func TestOrderCatalogNodesStartsHeaviestRolesFirst(t *testing.T) {
	cfg := puppetTestConfig()
	p := &Phase{cfg: cfg}

	var nodes []config.NodeSpec
	for _, n := range cfg.AllNodes() {
		if n.IP != "" && n.IP != cfg.Nodes.Jumpstart.IP {
			nodes = append(nodes, n)
		}
	}
	ordered := p.orderCatalogNodes(nodes)
	if len(ordered) != len(nodes) {
		t.Fatalf("ordered nodes = %d, want %d", len(ordered), len(nodes))
	}

	wantHead := []string{
		"10.10.0.15",  // storage: NFS export consumed by CMS frontends
		"10.20.0.101", // CMS frontend: WordPress, PHP and Apache
		"10.10.0.16",  // monitor: Prometheus, Grafana, Alertmanager
		"10.10.0.11",  // masters
		"10.10.0.12",
		"10.10.0.13",
	}
	for i, want := range wantHead {
		if ordered[i].IP != want {
			t.Errorf("ordered[%d] = %s (%s), want %s", i, ordered[i].IP, ordered[i].Name, want)
		}
	}

	// Reordering must not drop, duplicate or rewrite the nodes.
	seen := make(map[string]bool, len(ordered))
	for _, n := range ordered {
		if seen[n.IP] {
			t.Errorf("duplicate node %s in ordered catalog", n.IP)
		}
		seen[n.IP] = true
	}
	if !seen["10.10.0.1"] || !seen["10.20.0.103"] {
		t.Errorf("router or LB node missing after reordering: %v", ordered)
	}
}

func TestRunFirstCatalogUsesTheOrderedSchedule(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "1")
	cfg := puppetTestConfig()
	p := &Phase{cfg: cfg, pool: &testutil.FakeExecutor{}}

	var nodes []config.NodeSpec
	for _, n := range cfg.AllNodes() {
		if n.IP != "" && n.IP != cfg.Nodes.Jumpstart.IP {
			nodes = append(nodes, n)
		}
	}
	var started []string
	fake := p.pool.(*testutil.FakeExecutor)
	fake.RunFunc = func(_ context.Context, host, cmd string) (string, string, int, error) {
		if strings.Contains(cmd, "puppet agent -t") {
			started = append(started, host)
		}
		return "", "", 0, nil
	}

	if err := p.runFirstCatalog(context.Background(), nodes); err != nil {
		t.Fatalf("runFirstCatalog() = %v", err)
	}

	// Frontends are held until storage converges, so with a single worker they
	// run after the other nodes even though their priority rank is second.
	ordered := p.orderCatalogNodes(nodes)
	frontendIPs := map[string]bool{}
	for _, frontend := range cfg.Nodes.CMSFrontends {
		frontendIPs[frontend.IP] = true
	}
	var want []config.NodeSpec
	for _, spec := range ordered {
		if !frontendIPs[spec.IP] {
			want = append(want, spec)
		}
	}
	for _, spec := range ordered {
		if frontendIPs[spec.IP] {
			want = append(want, spec)
		}
	}
	if len(started) != len(want) {
		t.Fatalf("catalog ran on %d nodes, want %d: %v", len(started), len(want), started)
	}
	for i := range want {
		if started[i] != want[i].IP {
			t.Errorf("catalog start order[%d] = %s, want %s", i, started[i], want[i].IP)
		}
	}
}

func TestRunFirstCatalogWaitsForStorageBeforeFrontends(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "6")
	cfg := puppetTestConfig()
	cfg.Nodes.CMSFrontends = append(cfg.Nodes.CMSFrontends, config.NodeDetail{
		Name: "web2", IP: "10.20.0.102", FQDN: "web2.lab.main",
	})
	storageIP := cfg.Nodes.Storage.IP
	frontendIPs := map[string]bool{}
	nodes := []config.NodeSpec{
		{Name: "monitor", IP: cfg.Nodes.Monitor.IP, FQDN: cfg.Nodes.Monitor.FQDN},
		{Name: cfg.Nodes.Storage.Name, IP: storageIP, FQDN: cfg.Nodes.Storage.FQDN},
	}
	for _, frontend := range cfg.Nodes.CMSFrontends {
		frontendIPs[frontend.IP] = true
		nodes = append(nodes, config.NodeSpec{Name: frontend.Name, IP: frontend.IP, FQDN: frontend.FQDN})
	}

	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}
	storageStarted := make(chan struct{})
	releaseStorage := make(chan struct{})
	monitorDone := make(chan struct{})
	fake := &testutil.FakeExecutor{}
	fake.RunFunc = func(ctx context.Context, host, cmd string) (string, string, int, error) {
		if !strings.Contains(cmd, "puppet agent -t") {
			return "", "", 0, nil
		}
		switch {
		case host == storageIP:
			record("start|" + host)
			close(storageStarted)
			select {
			case <-releaseStorage:
			case <-ctx.Done():
				return "", "", -1, ctx.Err()
			}
			record("finish|" + host)
			return "", "", 0, nil
		case frontendIPs[host]:
			record("start|" + host)
			return "", "", 0, nil
		case host == cfg.Nodes.Monitor.IP:
			record("start|" + host)
			close(monitorDone)
			return "", "", 0, nil
		default:
			record("start|" + host)
			return "", "", 0, nil
		}
	}
	p := &Phase{cfg: cfg, pool: fake}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- p.runFirstCatalog(ctx, nodes) }()

	select {
	case <-storageStarted:
	case <-ctx.Done():
		t.Fatal("storage catalog never started")
	}
	select {
	case <-monitorDone:
	case <-ctx.Done():
		t.Fatal("non-dependent catalog never ran while storage was pending")
	}
	mu.Lock()
	for _, event := range events {
		for host := range frontendIPs {
			if event == "start|"+host {
				t.Errorf("frontend %s started before storage converged: %v", host, events)
			}
		}
	}
	mu.Unlock()

	close(releaseStorage)
	if err := <-errCh; err != nil {
		t.Fatalf("runFirstCatalog() = %v", err)
	}

	storageFinished := -1
	frontendsStarted := 0
	mu.Lock()
	for i, event := range events {
		if event == "finish|"+storageIP {
			storageFinished = i
		}
		if strings.HasPrefix(event, "start|") {
			host := strings.TrimPrefix(event, "start|")
			if frontendIPs[host] {
				frontendsStarted++
				if storageFinished < 0 || storageFinished > i {
					t.Errorf("frontend %s started before storage finished: %v", host, events)
				}
			}
		}
	}
	mu.Unlock()
	if frontendsStarted != len(frontendIPs) {
		t.Fatalf("frontends started = %d, want %d: %v", frontendsStarted, len(frontendIPs), events)
	}
}

func TestRunFirstCatalogSelfHealUsesFreshContextsAndFallbackCertname(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "1")
	prevCatalog, prevReset := firstCatalogTimeout, puppetSSLResetTimeout
	firstCatalogTimeout = 80 * time.Millisecond
	puppetSSLResetTimeout = 80 * time.Millisecond
	t.Cleanup(func() {
		firstCatalogTimeout = prevCatalog
		puppetSSLResetTimeout = prevReset
	})

	cfg := puppetTestConfig()
	node := config.NodeSpec{Name: "cp1", IP: cfg.Nodes.Masters[0].IP}

	var agentCalls atomic.Int32
	var cleanCmd string
	var resetExpired, retryExpired atomic.Bool
	fake := &testutil.FakeExecutor{}
	fake.RunFunc = func(ctx context.Context, host, cmd string) (string, string, int, error) {
		switch {
		case strings.Contains(cmd, "puppet agent -t"):
			if agentCalls.Add(1) == 1 {
				<-ctx.Done()
				// A catalog that consumed its deadline can still print an SSL
				// marker, which used to send self-healing into an expired
				// shared context.
				return "", "certificate verify failed", 1, nil
			}
			if ctx.Err() != nil {
				retryExpired.Store(true)
				return "", "", -1, ctx.Err()
			}
			return "", "", 0, nil
		case strings.Contains(cmd, "puppetserver ca clean"):
			if ctx.Err() != nil {
				resetExpired.Store(true)
			}
			cleanCmd = cmd
			return "", "", 0, nil
		case strings.Contains(cmd, "rm -rf /etc/puppetlabs/puppet/ssl"):
			if ctx.Err() != nil {
				resetExpired.Store(true)
			}
			return "", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}
	p := &Phase{cfg: cfg, pool: fake}
	if err := p.runFirstCatalog(context.Background(), []config.NodeSpec{node}); err != nil {
		t.Fatalf("runFirstCatalog() = %v, want self-healing retry to succeed", err)
	}
	if resetExpired.Load() {
		t.Error("self-healing reset ran with an already-expired context")
	}
	if retryExpired.Load() {
		t.Error("catalog retry ran with an already-expired context")
	}
	if got := agentCalls.Load(); got != 2 {
		t.Fatalf("catalog attempts = %d, want 2 (initial + retry)", got)
	}
	if !strings.Contains(cleanCmd, "--certname 'cp1'") {
		t.Errorf("clean command = %q, want the fallback certname 'cp1'", cleanCmd)
	}
}

func TestRunFirstCatalogSkipsFrontendsWhenStorageFails(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "4")
	cfg := puppetTestConfig()
	frontend := cfg.Nodes.CMSFrontends[0]
	nodes := []config.NodeSpec{
		{Name: frontend.Name, IP: frontend.IP, FQDN: frontend.FQDN},
		{Name: cfg.Nodes.Monitor.Name, IP: cfg.Nodes.Monitor.IP, FQDN: cfg.Nodes.Monitor.FQDN},
		{Name: cfg.Nodes.Storage.Name, IP: cfg.Nodes.Storage.IP, FQDN: cfg.Nodes.Storage.FQDN},
	}
	var mu sync.Mutex
	var ran []string
	fake := &testutil.FakeExecutor{}
	fake.RunFunc = func(_ context.Context, host, cmd string) (string, string, int, error) {
		if strings.Contains(cmd, "puppet agent -t") {
			mu.Lock()
			ran = append(ran, host)
			mu.Unlock()
		}
		if host == cfg.Nodes.Storage.IP {
			return "", "nfs export failed", 1, nil
		}
		return "", "", 0, nil
	}
	p := &Phase{cfg: cfg, pool: fake}
	err := p.runFirstCatalog(context.Background(), nodes)
	if err == nil {
		t.Fatal("runFirstCatalog() = nil, want storage failure")
	}
	for _, want := range []string{
		cfg.Nodes.Storage.Name,
		"nfs export failed",
		"skipped CMS frontend",
		frontend.Name,
		"did not converge",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	}
	if !slices.Contains(ran, cfg.Nodes.Storage.IP) || !slices.Contains(ran, cfg.Nodes.Monitor.IP) {
		t.Errorf("storage and independent nodes must still run, got %v", ran)
	}
	if slices.Contains(ran, frontend.IP) {
		t.Errorf("frontend ran despite storage failure: %v", ran)
	}
}

func TestRunFirstCatalogRunsFrontendsWithoutStorageNode(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "2")
	cfg := puppetTestConfig()
	frontend := cfg.Nodes.CMSFrontends[0]
	nodes := []config.NodeSpec{{Name: frontend.Name, IP: frontend.IP, FQDN: frontend.FQDN}}
	fake := &testutil.FakeExecutor{}
	p := &Phase{cfg: cfg, pool: fake}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.runFirstCatalog(ctx, nodes); err != nil {
		t.Fatalf("runFirstCatalog() = %v", err)
	}
}

// TestInstallServerBeforeBoundedAgents verifies that Puppet server installs
// before client agents and that agent installs respect catalogConcurrency().
// Overlapping all 13 APT installs over the single-vCPU router saved no time in
// hosted runs while increasing APT contention.
func TestInstallServerBeforeBoundedAgents(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "2")
	var serverDone atomic.Bool
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	fake := &testutil.FakeExecutor{}
	fake.RunFunc = func(_ context.Context, _, cmd string) (string, string, int, error) {
		switch {
		case strings.Contains(cmd, "puppetserver"):
			time.Sleep(15 * time.Millisecond)
			serverDone.Store(true)
		case strings.Contains(cmd, "certname ="):
			if !serverDone.Load() {
				return "", "agent install started before server install finished", 1, nil
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
		}
		return "", "", 0, nil
	}

	p := &Phase{cfg: puppetTestConfig(), pool: fake}
	nodes := []config.NodeSpec{
		{Name: "web1", IP: "10.20.0.101", FQDN: "web1.lab.main"},
		{Name: "web2", IP: "10.20.0.102", FQDN: "web2.lab.main"},
		{Name: "lb1", IP: "10.20.0.103", FQDN: "lb1.lab.main"},
		{Name: "lb2", IP: "10.20.0.104", FQDN: "lb2.lab.main"},
	}
	if err := p.installServerAndAgents(context.Background(), "10.10.0.10", nodes); err != nil {
		t.Fatalf("installServerAndAgents() = %v", err)
	}
	if !serverDone.Load() {
		t.Fatal("server install never ran")
	}
	if got := maxInFlight.Load(); got > 2 {
		t.Fatalf("max concurrent agent installs = %d, want <= 2", got)
	}
}

func TestInstallPuppetServerUsesAptResilienceAndReportsOutput(t *testing.T) {
	prevInterval := aptRetryInterval
	aptRetryInterval = time.Millisecond
	t.Cleanup(func() { aptRetryInterval = prevInterval })

	var capturedCmd string
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _, cmd string) (string, string, int, error) {
			capturedCmd = cmd
			return "Reading package lists...\n", "E: Unable to acquire the dpkg frontend lock", 100, nil
		},
	}
	p := &Phase{cfg: puppetTestConfig(), pool: fake}
	err := p.installPuppetServer(context.Background(), "10.10.0.10")
	if err == nil {
		t.Fatal("installPuppetServer() = nil, want error")
	}
	for _, want := range []string{
		"exit 100",
		"Unable to acquire the dpkg frontend lock",
		"Reading package lists...",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	}
	for _, want := range []string{
		"DPkg::Lock::Timeout=120",
		"Acquire::Retries=3",
		"Acquire::http::Timeout=30",
		"Acquire::https::Timeout=30",
		"puppet-agent puppetserver",
	} {
		if !strings.Contains(capturedCmd, want) {
			t.Errorf("installPuppetServer script missing %q", want)
		}
	}
	if strings.Contains(capturedCmd, "dpkg -i /tmp/puppet8-release-noble.deb || true") {
		t.Error("installPuppetServer must not swallow dpkg -i errors with || true")
	}
}

func TestInstallPuppetServerRetriesTransientAptExit100(t *testing.T) {
	prevInterval := aptRetryInterval
	aptRetryInterval = time.Millisecond
	t.Cleanup(func() { aptRetryInterval = prevInterval })

	t.Run("recovers after transient exit 100", func(t *testing.T) {
		var attempts atomic.Int32
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, _, _ string) (string, string, int, error) {
				if attempts.Add(1) == 1 {
					return "", "E: Could not get lock /var/lib/dpkg/lock-frontend", 100, nil
				}
				return "", "", 0, nil
			},
		}
		p := &Phase{cfg: puppetTestConfig(), pool: fake}
		if err := p.installPuppetServer(context.Background(), "10.10.0.10"); err != nil {
			t.Fatalf("installPuppetServer() = %v, want recovery on retry", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("does not retry non-transient exit code", func(t *testing.T) {
		var attempts atomic.Int32
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, _, _ string) (string, string, int, error) {
				attempts.Add(1)
				return "", "puppetserver ca failed", 2, nil
			},
		}
		p := &Phase{cfg: puppetTestConfig(), pool: fake}
		if err := p.installPuppetServer(context.Background(), "10.10.0.10"); err == nil {
			t.Fatal("installPuppetServer() = nil, want error")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 (no retry on exit 2)", got)
		}
	})
}

func TestInstallAgentsRetriesTransientAptExit100AndUsesAptOpts(t *testing.T) {
	prevInterval := aptRetryInterval
	aptRetryInterval = time.Millisecond
	t.Cleanup(func() { aptRetryInterval = prevInterval })

	var attempts atomic.Int32
	var capturedCmd string
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _, cmd string) (string, string, int, error) {
			capturedCmd = cmd
			if attempts.Add(1) == 1 {
				return "", "E: Temporary failure resolving 'apt.puppet.com'", 100, nil
			}
			return "", "", 0, nil
		},
	}
	p := &Phase{cfg: puppetTestConfig(), pool: fake}
	nodes := []config.NodeSpec{{Name: "web1", IP: "10.20.0.101", FQDN: "web1.lab.main"}}
	if err := p.installAgents(context.Background(), nodes); err != nil {
		t.Fatalf("installAgents() = %v, want recovery on retry", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	for _, want := range []string{
		"DPkg::Lock::Timeout=120",
		"Acquire::Retries=3",
		"Acquire::http::Timeout=30",
		"Acquire::https::Timeout=30",
	} {
		if !strings.Contains(capturedCmd, want) {
			t.Errorf("installAgents script missing %q", want)
		}
	}
	if strings.Contains(capturedCmd, "dpkg -i /tmp/puppet8-release-noble.deb || true") {
		t.Error("installAgents must not swallow dpkg -i errors with || true")
	}
}

func TestCatalogConcurrencyResolution(t *testing.T) {
	t.Setenv("PUPPET_CONCURRENCY", "")
	p := &Phase{cfg: &config.Config{Deploy: config.DeployConfig{PuppetConcurrency: 6}}}
	if got, source := p.catalogConcurrency(); got != 6 || source != "config" {
		t.Fatalf("config concurrency = (%d, %q), want (6, config)", got, source)
	}

	t.Setenv("PUPPET_CONCURRENCY", "7")
	if got, source := p.catalogConcurrency(); got != 7 || source != "PUPPET_CONCURRENCY" {
		t.Fatalf("env concurrency = (%d, %q), want (7, PUPPET_CONCURRENCY)", got, source)
	}

	// An invalid override falls through to config/auto instead of failing.
	t.Setenv("PUPPET_CONCURRENCY", "many")
	if got, source := p.catalogConcurrency(); got != 6 || source != "config" {
		t.Fatalf("invalid env concurrency = (%d, %q), want (6, config)", got, source)
	}

	p.cfg.Deploy.PuppetConcurrency = 0
	got, source := p.catalogConcurrency()
	if source != "auto" {
		t.Fatalf("auto source = %q, want auto", source)
	}
	if got < 4 || got > 8 {
		t.Fatalf("auto concurrency = %d, want 4..8", got)
	}
}

func TestAutosignPolicyIsExact(t *testing.T) {
	policy := autosignPolicy("jumpstart.internal.local", []config.NodeSpec{
		{FQDN: "internal-master1.internal.local"},
		{FQDN: "main-lb1.main.local"},
		{FQDN: "internal-master1.internal.local"}, // duplicate
		{Name: "no-fqdn"},                         // falls back to the short name
		{FQDN: ""},                                // skipped: no FQDN and no name
	})
	if strings.Contains(policy, "*") {
		t.Fatalf("autosign policy must not contain a wildcard: %q", policy)
	}
	want := "internal-master1.internal.local\njumpstart.internal.local\nmain-lb1.main.local\nno-fqdn\n"
	if policy != want {
		t.Fatalf("autosign policy = %q, want %q", policy, want)
	}
}

func TestJumpstartServerNameUsesConfiguredFQDN(t *testing.T) {
	p := &Phase{cfg: &config.Config{Nodes: config.NodesConfig{Jumpstart: config.NodeDetail{FQDN: "puppet.lab.example"}}}}
	if got := p.jumpstartServerName(); got != "puppet.lab.example" {
		t.Fatalf("jumpstartServerName() = %q, want configured FQDN", got)
	}
	p.cfg.Nodes.Jumpstart.FQDN = "  "
	if got := p.jumpstartServerName(); got != defaultJumpstartFQDN {
		t.Fatalf("jumpstartServerName() = %q, want fallback %q", got, defaultJumpstartFQDN)
	}
}

func TestFirstCatalogCommandUsesConfiguredServerAndKeepsDaemonRunning(t *testing.T) {
	cmd := firstCatalogCommand("puppet.lab.example")
	for _, want := range []string{
		"--server 'puppet.lab.example'",
		"systemctl stop puppet",
		"systemctl start puppet",
		"systemctl is-active --quiet puppet",
		"exit $code",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("firstCatalogCommand() is missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "jumpstart.internal.local") {
		t.Error("firstCatalogCommand() still hardcodes the default jumpstart name")
	}
}

func TestIsPuppetSSLResetError(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		stderr string
		want   bool
	}{
		{"private key mismatch", "", "The certificate does not match its private key", true},
		{"signature failure", "", "Error: certificate signature failure", true},
		{"verify failure", "SSL_connect returned=1 errno=0 state=error: certificate verify failed", "", true},
		{"ordinary compile error", "", "Error: Could not find class role::missing", false},
		{"empty", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPuppetSSLResetError(tc.stdout, tc.stderr); got != tc.want {
				t.Fatalf("isPuppetSSLResetError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDatabaseHostsUsesConfiguredMastersAndPort(t *testing.T) {
	p := &Phase{cfg: &config.Config{
		Database: config.DatabaseConfig{Port: 3307},
		Nodes: config.NodesConfig{Masters: []config.NodeDetail{
			{IP: "10.0.0.11"},
			{IP: "10.0.0.12"},
			{IP: "10.0.0.13"},
		}},
	}}
	if got, want := p.databaseHosts(), "10.0.0.11:3307,10.0.0.12:3307"; got != want {
		t.Fatalf("databaseHosts() = %q, want %q", got, want)
	}
	p.cfg.Database.Port = 0
	if got, want := p.databaseHosts(), "10.0.0.11:30306,10.0.0.12:30306"; got != want {
		t.Fatalf("databaseHosts() default port = %q, want %q", got, want)
	}
}

func puppetTestConfig() *config.Config {
	return &config.Config{
		SSH: config.SSHConfig{User: "deploy"},
		PKI: config.PKIConfig{Domain: "ca.lab.internal"},
		Network: config.NetworkConfig{
			Internal: config.NetworkDetail{CIDR: "10.10.0.0/24", Domain: "lab.internal"},
			Main:     config.NetworkDetail{CIDR: "10.20.0.0/24", Domain: "lab.main", VIP: "10.20.0.100"},
		},
		Nodes: config.NodesConfig{
			Router:    config.NodeDetail{Name: "gw1", IP: "10.10.0.1", FQDN: "gw1.lab.internal"},
			Jumpstart: config.NodeDetail{Name: "provisioner", IP: "10.10.0.10", IPMain: "10.20.0.10", FQDN: "provisioner.lab.internal"},
			Masters: []config.NodeDetail{
				{Name: "cp1", IP: "10.10.0.11", FQDN: "cp1.lab.internal"},
				{Name: "cp2", IP: "10.10.0.12", FQDN: "cp2.lab.internal"},
				{Name: "cp3", IP: "10.10.0.13", FQDN: "cp3.lab.internal"},
			},
			Workers: []config.NodeDetail{{Name: "wk1", IP: "10.10.0.14", FQDN: "wk1.lab.internal"}},
			Storage: config.NodeDetail{Name: "store1", IP: "10.10.0.15", FQDN: "store1.lab.internal"},
			Monitor: config.NodeDetail{Name: "obs1", IP: "10.10.0.16", FQDN: "obs1.lab.internal"},
			LBs: []config.NodeDetail{
				{Name: "edge1", IP: "10.20.0.103", FQDN: "edge1.lab.main"},
				{Name: "edge2", IP: "10.20.0.104", FQDN: "edge2.lab.main"},
			},
			CMSFrontends: []config.NodeDetail{{Name: "web1", IP: "10.20.0.101", FQDN: "web1.lab.main"}},
			Hotdesks:     config.HotdesksConf{Count: 1, BaseIPOctet: 201},
		},
	}
}

func TestGeneratedSitePPClassifiesConfiguredNodesByName(t *testing.T) {
	p := &Phase{cfg: puppetTestConfig()}
	out, err := p.generatedSitePP()
	if err != nil {
		t.Fatalf("generatedSitePP: %v", err)
	}
	site := string(out)
	for _, want := range []string{
		"node 'provisioner.lab.internal'",
		"include role::jumpstart",
		"node 'gw1.lab.internal'",
		"include role::router",
		"node 'cp1.lab.internal'",
		"include role::k3s_master",
		"node 'wk1.lab.internal'",
		"include role::k3s_worker",
		"node 'store1.lab.internal'",
		"include role::storage",
		"node 'obs1.lab.internal'",
		"include role::monitor",
		"node 'web1.lab.main'",
		"include role::cms_frontend",
		"node 'main-hotdesk1.lab.main'",
		"include role::hotdesk",
		"node default",
	} {
		if !strings.Contains(site, want) {
			t.Errorf("generated site.pp is missing %q:\n%s", want, site)
		}
	}
	// The committed classifier matches hostname regexes; the generated one must
	// not depend on the default names.
	for _, unwanted := range []string{"node /^", "ufw-router", "internal-master", "main.local"} {
		if strings.Contains(site, unwanted) {
			t.Errorf("generated site.pp still contains %q:\n%s", unwanted, site)
		}
	}

	// The first configured LB is the keepalived master regardless of its name.
	first := strings.Index(site, "node 'edge1.lab.main'")
	second := strings.Index(site, "node 'edge2.lab.main'")
	if first < 0 || second < 0 {
		t.Fatalf("generated site.pp is missing a load balancer:\n%s", site)
	}
	firstBlock := site[first:second]
	secondBlock := site[second:]
	// is_master must be a Boolean literal: role::loadbalancer types it as
	// Boolean, and a quoted 'true' is a String that fails the catalog.
	for _, want := range []string{"is_master => true,", "master_ip => '10.20.0.103'", "backup_ip => '10.20.0.104'", "vip => '10.20.0.100'"} {
		if !strings.Contains(firstBlock, want) {
			t.Errorf("first LB block is missing %q:\n%s", want, firstBlock)
		}
	}
	if !strings.Contains(secondBlock, "is_master => false,") {
		t.Errorf("second LB is not the backup:\n%s", secondBlock)
	}
	if strings.Contains(site, "is_master => '") {
		t.Errorf("generated site.pp quotes is_master, which Puppet rejects for a Boolean parameter:\n%s", site)
	}
}

func TestGeneratedHostsAndClassifierFallBackToNodeNameWithoutFQDN(t *testing.T) {
	cfg := puppetTestConfig()
	cfg.Nodes.Masters[0].FQDN = ""
	p := &Phase{cfg: cfg}

	hosts := p.hostsContent()
	for _, want := range []string{
		"10.10.0.11\tcp1\n",
	} {
		if !strings.Contains(hosts, want) {
			t.Errorf("generated hosts content is missing %q:\n%s", want, hosts)
		}
	}
	site, err := p.generatedSitePP()
	if err != nil {
		t.Fatalf("generatedSitePP: %v", err)
	}
	if !strings.Contains(string(site), "node 'cp1'") {
		t.Errorf("generated site.pp did not fall back to the node name:\n%s", site)
	}
}

func TestGeneratedHieraDataUsesTheConfiguredTopology(t *testing.T) {
	p := &Phase{cfg: puppetTestConfig()}
	out, err := p.generatedHieraData()
	if err != nil {
		t.Fatalf("generatedHieraData: %v", err)
	}
	var data map[string]any
	if err := yaml.Unmarshal(out, &data); err != nil {
		t.Fatalf("generated Hiera data is not valid YAML: %v\n%s", err, out)
	}
	for key, want := range map[string]string{
		"cms_ha::deploy_user":       "deploy",
		"cms_ha::jumpstart_ip":      "10.10.0.10",
		"cms_ha::jumpstart_ip_main": "10.20.0.10",
		"cms_ha::internal_cidr":     "10.10.0.0/24",
		"cms_ha::main_cidr":         "10.20.0.0/24",
		"cms_ha::main_vip":          "10.20.0.100",
		"cms_ha::monitor_ip":        "10.10.0.16",
		"cms_ha::storage_ip":        "10.10.0.15",
	} {
		if data[key] != want {
			t.Errorf("%s = %q, want %q", key, data[key], want)
		}
	}
	hosts, ok := data["cms_ha::hosts_content"].(string)
	if !ok {
		t.Fatalf("hosts_content must remain a string, got %T", data["cms_ha::hosts_content"])
	}
	for _, want := range []string{
		"10.10.0.1\tgw1.lab.internal gw1",
		"10.10.0.10\tprovisioner.lab.internal provisioner puppet ca.lab.internal ca",
		"10.20.0.100\tmain-lb.lab.main main-lb",
	} {
		if !strings.Contains(hosts, want) {
			t.Errorf("generated hosts content is missing %q:\n%s", want, hosts)
		}
	}
}

func TestGeneratedPrometheusConfigUsesTheConfiguredTopology(t *testing.T) {
	p := &Phase{cfg: puppetTestConfig()}
	out, err := p.generatedPrometheusConfig()
	if err != nil {
		t.Fatalf("generatedPrometheusConfig: %v", err)
	}
	if strings.Contains(string(out), "192.168.") {
		t.Errorf("generated prometheus.yml still contains a default lab address:\n%s", out)
	}

	var doc struct {
		Global        map[string]string `yaml:"global"`
		RuleFiles     []string          `yaml:"rule_files"`
		ScrapeConfigs []struct {
			JobName       string `yaml:"job_name"`
			StaticConfigs []struct {
				Targets []string `yaml:"targets"`
			} `yaml:"static_configs"`
		} `yaml:"scrape_configs"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("generated prometheus.yml is not valid YAML: %v\n%s", err, out)
	}
	if doc.Global["scrape_interval"] != "15s" {
		t.Errorf("scrape_interval = %q, want 15s", doc.Global["scrape_interval"])
	}
	if len(doc.RuleFiles) != 1 || doc.RuleFiles[0] != "/etc/prometheus/alert-rules.yml" {
		t.Errorf("rule_files = %v, want the alert rules file", doc.RuleFiles)
	}

	jobs := make(map[string][]string, len(doc.ScrapeConfigs))
	for _, job := range doc.ScrapeConfigs {
		var targets []string
		for _, group := range job.StaticConfigs {
			targets = append(targets, group.Targets...)
		}
		jobs[job.JobName] = targets
	}

	for job, want := range map[string][]string{
		"node_exporter": {
			"10.10.0.1:9100", "10.10.0.10:9100", "10.10.0.11:9100", "10.10.0.12:9100", "10.10.0.13:9100",
			"10.10.0.14:9100", "10.10.0.15:9100", "10.10.0.16:9100", "10.20.0.103:9100", "10.20.0.104:9100", "10.20.0.101:9100",
		},
		"nginx":              {"10.20.0.103:9113", "10.20.0.104:9113"},
		"apache":             {"10.20.0.101:9117"},
		"mysql":              {"10.10.0.11:9104", "10.10.0.12:9104", "10.10.0.13:9104"},
		"k3s_kubelet":        {"10.10.0.11:10250", "10.10.0.12:10250", "10.10.0.13:10250", "10.10.0.14:10250"},
		"kube-apiserver":     {"10.10.0.11:6443", "10.10.0.12:6443", "10.10.0.13:6443"},
		"etcd":               {"10.10.0.11:2381", "10.10.0.12:2381", "10.10.0.13:2381"},
		"blackbox":           {"https://10.20.0.100/"},
		"blackbox-frontends": {"10.20.0.101:80"},
	} {
		if got := jobs[job]; !slices.Equal(got, want) {
			t.Errorf("%s targets = %v, want %v", job, got, want)
		}
	}
}

func TestGeneratedPrometheusConfigOmitsEmptyRoles(t *testing.T) {
	cfg := puppetTestConfig()
	cfg.Nodes.LBs = nil
	cfg.Nodes.CMSFrontends = nil
	cfg.Network.Main.VIP = ""
	out, err := (&Phase{cfg: cfg}).generatedPrometheusConfig()
	if err != nil {
		t.Fatalf("generatedPrometheusConfig: %v", err)
	}
	for _, unwanted := range []string{"job_name: nginx", "job_name: apache", "job_name: blackbox"} {
		if strings.Contains(string(out), unwanted) {
			t.Errorf("prometheus.yml contains %q without the matching role:\n%s", unwanted, out)
		}
	}
}

func TestUploadPuppetCodeWritesTheGeneratedPrometheusConfig(t *testing.T) {
	t.Chdir("../../..")
	fake := &testutil.FakeExecutor{}
	p := &Phase{cfg: puppetTestConfig(), pool: fake}
	if err := p.uploadPuppetCode(context.Background(), "192.168.10.10"); err != nil {
		t.Fatalf("uploadPuppetCode() = %v", err)
	}
	const remote = "/etc/puppetlabs/code/environments/production/modules/role/files/prometheus/prometheus.yml"
	content, ok := fake.Files["192.168.10.10"][remote]
	if !ok {
		t.Fatalf("uploadPuppetCode() did not write %s", remote)
	}
	if !strings.Contains(string(content), "10.10.0.11:9100") {
		t.Errorf("uploaded prometheus.yml does not use the configured topology:\n%s", content)
	}
}

func TestGeneratedHieraFrontendIPsExcludeOtherRoles(t *testing.T) {
	cfg := puppetTestConfig()
	cfg.Nodes.CMSFrontends = []config.NodeDetail{
		{Name: "renamed-web", IP: "10.20.0.121", FQDN: "renamed-web.lab.main"},
		{Name: "main-hotdesk-looking-name", IP: "10.20.0.122", FQDN: "other-web.lab.main"},
		{Name: "duplicate", IP: "10.20.0.121", FQDN: "duplicate.lab.main"},
	}
	out, err := (&Phase{cfg: cfg}).generatedHieraData()
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		FrontendIPs []string `yaml:"cms_ha::cms_frontend_ips"`
	}
	if err := yaml.Unmarshal(out, &data); err != nil {
		t.Fatalf("frontend IPs must be a YAML sequence of strings: %v", err)
	}
	want := []string{"10.20.0.121", "10.20.0.122"}
	if !slices.Equal(data.FrontendIPs, want) {
		t.Fatalf("cms_frontend_ips = %v, want only configured frontends %v (no hotdesks, LBs or other roles)", data.FrontendIPs, want)
	}
}

func TestGeneratedHieraRejectsMissingOrUnsafeFrontendIPs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frontends []config.NodeDetail
	}{
		{"nil", nil},
		{"empty", []config.NodeDetail{}},
		{"missing IP", []config.NodeDetail{{Name: "web"}}},
		{"CIDR", []config.NodeDetail{{IP: "10.20.0.0/24"}}},
		{"wildcard", []config.NodeDetail{{IP: "*"}}},
		{"hostname", []config.NodeDetail{{IP: "main-cms1.lab.main"}}},
		{"invalid IP", []config.NodeDetail{{IP: "10.20.0.999"}}},
		{"shell argument", []config.NodeDetail{{IP: "10.20.0.121; true"}}},
		{"partial list", []config.NodeDetail{{IP: "10.20.0.121"}, {IP: ""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := puppetTestConfig()
			cfg.Nodes.CMSFrontends = tc.frontends
			out, err := (&Phase{cfg: cfg}).generatedHieraData()
			if err == nil || !strings.Contains(err.Error(), "nodes.cms_frontends") || len(out) != 0 {
				t.Fatalf("expected explicit frontend validation error and no Hiera, got %q, %v", out, err)
			}
		})
	}
}

// Compile storage against the real generated Hiera without applying any
// resources. Stub only role::base to avoid unrelated mount/cron module needs.
func TestStorageCatalogUsesGeneratedFrontendIPs(t *testing.T) {
	if _, err := exec.LookPath("ruby"); err != nil {
		t.Skip("Ruby is not installed")
	}
	if out, err := exec.CommandContext(t.Context(), "ruby", "-rpuppet", "-e", "puts Puppet.version").CombinedOutput(); err != nil {
		t.Skipf("Puppet Ruby library is unavailable: %s", out)
	}
	cfg := puppetTestConfig()
	cfg.Nodes.CMSFrontends = append(cfg.Nodes.CMSFrontends, config.NodeDetail{Name: "web2", IP: "10.20.0.122"})
	raw, err := (&Phase{cfg: cfg}).generatedHieraData()
	if err != nil {
		t.Fatal(err)
	}
	var generated map[string]any
	if err := yaml.Unmarshal(raw, &generated); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join("..", "..", "..", "puppet", "modules", "role", "manifests", "storage.pp"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ips  any
		fail bool
	}{
		{"generated", generated["cms_ha::cms_frontend_ips"], false},
		{"empty", []string{}, true},
		{"missing", nil, true},
		{"wildcard", []string{"*"}, true},
		{"subnet", []string{"10.20.0.0/24"}, true},
		{"invalid IP", []string{"10.20.0.999"}, true},
		{"empty element", []string{""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manifests := filepath.Join(dir, "modules", "role", "manifests")
			for _, path := range []string{manifests, filepath.Join(dir, "data")} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			data := make(map[string]any, len(generated))
			for key, value := range generated {
				data[key] = value
			}
			if tc.ips == nil {
				delete(data, "cms_ha::cms_frontend_ips")
			} else {
				data["cms_ha::cms_frontend_ips"] = tc.ips
			}
			hiera, err := yaml.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			for path, contents := range map[string][]byte{
				filepath.Join(manifests, "storage.pp"): manifest,
				filepath.Join(manifests, "base.pp"): []byte(`class role::base {
  exec { 'ufw-enable': command => '/bin/true' }
}`),
				filepath.Join(dir, "data", "common.yaml"): hiera,
				filepath.Join(dir, "hiera.yaml"):          []byte("version: 5\ndefaults:\n  datadir: data\n  data_hash: yaml_data\nhierarchy:\n  - name: Common\n    path: common.yaml\n"),
				filepath.Join(dir, "catalog.rb"): []byte(`require 'puppet'
require 'json'
root = ARGV.fetch(0)
Puppet.initialize_settings([
  '--confdir', File.join(root, 'conf'), '--vardir', File.join(root, 'var'),
  '--logdir', File.join(root, 'log'), '--rundir', File.join(root, 'run'),
  '--modulepath', File.join(root, 'modules'),
  '--hiera_config', File.join(root, 'hiera.yaml'), '--code', 'include role::storage'
])
begin
  catalog = Puppet::Parser::Compiler.compile(Puppet::Node.new('nfs-isolation'))
  rules = catalog.resources.select { |r| r.type == 'Exec' }.to_h { |r| [r.title, { 'command' => r[:command], 'require' => Array(r[:require]).map(&:to_s) }] }
  puts JSON.generate({ 'exports' => catalog.resource('File', '/etc/exports')[:content], 'rules' => rules })
rescue => error
  warn error.message
  exit 1
end
`),
			} {
				if err := os.WriteFile(path, contents, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := exec.CommandContext(t.Context(), "ruby", filepath.Join(dir, "catalog.rb"), dir).CombinedOutput()
			if tc.fail {
				if err == nil || !strings.Contains(string(out), "cms_ha::cms_frontend_ips") {
					t.Fatalf("unsafe/missing allowlist must fail explicitly, got %v: %s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("storage catalog: %v\n%s", err, out)
			}
			var catalog struct {
				Exports string `json:"exports"`
				Rules   map[string]struct {
					Command string   `json:"command"`
					Require []string `json:"require"`
				} `json:"rules"`
			}
			if err := json.Unmarshal(out, &catalog); err != nil {
				t.Fatalf("invalid catalog output: %v\n%s", err, out)
			}
			options := "(rw,sync,no_subtree_check,all_squash,anonuid=33,anongid=33)"
			want := "/srv/nfs/wp-uploads 10.20.0.101" + options + " 10.20.0.122" + options + "\n"
			if catalog.Exports != want {
				t.Errorf("exports = %q, want frontend-only %q", catalog.Exports, want)
			}
			if strings.Contains(catalog.Exports, "10.20.0.201") || strings.Contains(catalog.Exports, "/24") {
				t.Error("exports must not authorize hotdesks or the Main subnet")
			}
			for _, ip := range []string{"10.20.0.101", "10.20.0.122"} {
				rule := catalog.Rules["ufw-storage-nfs-"+ip]
				if !strings.Contains(rule.Command, "allow from "+ip+" to any port 2049 proto tcp") {
					t.Errorf("missing frontend NFSv4 grant for %s: %q", ip, rule.Command)
				}
			}
			for name, rule := range catalog.Rules {
				if strings.Contains(rule.Command, "ufw allow from ") &&
					!strings.Contains(rule.Command, "from 10.20.0.101 to ") && !strings.Contains(rule.Command, "from 10.20.0.122 to ") {
					t.Errorf("unexpected NFS grant %s: %s", name, rule.Command)
				}
			}
			for port, arguments := range map[string]string{"2049": "2049", "2049/tcp": "2049 proto tcp", "111": "111"} {
				rule := catalog.Rules["ufw-storage-remove-legacy-"+port]
				if rule.Command != "/usr/sbin/ufw --force delete allow from 10.20.0.0/24 to any port "+arguments {
					t.Errorf("legacy %s migration missing: %q", port, rule.Command)
				}
				for _, ip := range []string{"10.20.0.101", "10.20.0.122"} {
					if !slices.Contains(rule.Require, "Exec[ufw-storage-nfs-"+ip+"]") {
						t.Errorf("legacy %s deletion must wait for frontend %s grant: %v", port, ip, rule.Require)
					}
				}
			}
		})
	}
}

func TestManifestsOnlyLookUpHieraKeysThePhaseGenerates(t *testing.T) {
	// A manifest that looks up a key the phase never writes would fail the
	// catalog on the first agent run (or, with a default, silently keep the
	// default lab). Keep the lookup set and the generated data in lockstep.
	p := &Phase{cfg: puppetTestConfig()}
	raw, err := p.generatedHieraData()
	if err != nil {
		t.Fatalf("generatedHieraData: %v", err)
	}
	var generated map[string]any
	if err := yaml.Unmarshal(raw, &generated); err != nil {
		t.Fatalf("generated Hiera data: %v", err)
	}

	pattern := regexp.MustCompile(`lookup\('(cms_ha::[a-z0-9_]+)'`)
	manifests, err := filepath.Glob(filepath.Join("..", "..", "..", "puppet", "modules", "role", "manifests", "*.pp"))
	if err != nil {
		t.Fatalf("glob manifests: %v", err)
	}
	if len(manifests) == 0 {
		t.Fatal("no Puppet manifests found")
	}
	seen := 0
	for _, path := range manifests {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, match := range pattern.FindAllStringSubmatch(string(data), -1) {
			seen++
			if _, ok := generated[match[1]]; !ok {
				t.Errorf("%s looks up %s, which generatedHieraData does not write", filepath.Base(path), match[1])
			}
		}
	}
	if seen == 0 {
		t.Fatal("no Hiera lookups found in the role manifests")
	}
}

func TestUploadPuppetCodeClearsStaleCodeAndChecksPermissions(t *testing.T) {
	t.Chdir("../../..")
	fake := &testutil.FakeExecutor{}
	p := &Phase{cfg: puppetTestConfig(), pool: fake}
	if err := p.uploadPuppetCode(context.Background(), "192.168.10.10"); err != nil {
		t.Fatalf("uploadPuppetCode() = %v", err)
	}
	for _, want := range []string{
		"mkdir -p /etc/puppetlabs/code/environments/production",
		"find /etc/puppetlabs/code/environments/production -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +",
		"chown -R puppet:puppet",
		"test -f /etc/puppetlabs/code/environments/production/manifests/site.pp",
	} {
		found := false
		for _, command := range fake.Commands {
			if strings.Contains(command.Cmd, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("uploadPuppetCode() did not run %q", want)
		}
	}
}

func TestUploadPuppetCodeFailsWhenRemoteSetupFails(t *testing.T) {
	t.Chdir("../../..")
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{"mkdir", "mkdir -p", "create remote code directory"},
		{"clear", "find /etc/puppetlabs", "clear remote code directory"},
		{"chown", "chown -R puppet:puppet", "secure/verify remote code"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &testutil.FakeExecutor{RunFunc: func(_ context.Context, _, cmd string) (string, string, int, error) {
				if strings.Contains(cmd, tc.cmd) {
					return "", "failed", 1, nil
				}
				return "", "", 0, nil
			}}
			p := &Phase{cfg: puppetTestConfig(), pool: fake}
			if err := p.uploadPuppetCode(context.Background(), "192.168.10.10"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("uploadPuppetCode() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
