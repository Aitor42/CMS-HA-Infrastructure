package verify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func TestPhase04AcceptsConfiguredNodesAndTheMariaDBPod(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "m1", IP: "192.168.10.11"}},
			Workers: []config.NodeDetail{{Name: "w1", IP: "192.168.10.13"}},
		},
	}
	var gotCmd string
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "---CMS_DELIM---") {
				gotCmd = cmd
				return "m1 Ready control-plane,etcd\nw1 Ready worker\nstale Ready worker\n" +
					"---CMS_DELIM---\nRunning True\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase04(t.Context())
	if !res.Pass {
		t.Fatalf("phase04() = %+v, want a pass despite the stale node object", res)
	}
	// One listing must carry both the readiness and the etcd membership: a
	// second selector call starved the retry budget once (run 42496928670).
	if strings.Count(gotCmd, "get nodes") != 1 {
		t.Errorf("phase04 command = %q, want exactly one kubectl get nodes call", gotCmd)
	}
	if strings.Contains(gotCmd, "node-role.kubernetes.io/etcd") {
		t.Errorf("phase04 command = %q, want no dedicated etcd selector call", gotCmd)
	}
}

func TestPhase04RetriesATransientSSHFailure(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "m1", IP: "192.168.10.11"}},
			Workers: []config.NodeDetail{{Name: "w1", IP: "192.168.10.13"}},
		},
	}
	attempts := 0
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			attempts++
			if attempts == 1 {
				// What a CPU-starved master looks like from the SSH layer.
				return "", "", 0, errors.New("ssh: context deadline exceeded")
			}
			if strings.Contains(cmd, "---CMS_DELIM---") {
				return "m1 Ready control-plane,etcd\nw1 Ready worker\n---CMS_DELIM---\nRunning True\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase04(t.Context())
	if !res.Pass {
		t.Fatalf("phase04() = %+v, want a pass after the transient SSH failure", res)
	}
	if attempts < 2 {
		t.Errorf("RunCommand attempts = %d, want the transient failure to be retried", attempts)
	}
}

func TestReadyNodeNames(t *testing.T) {
	got := readyNodeNames("m1 Ready control-plane\nm2 NotReady control-plane\nm3 Ready,SchedulingDisabled worker\n")
	if !got["m1"] || got["m2"] || !got["m3"] {
		t.Fatalf("readyNodeNames() = %v", got)
	}
}

func TestEtcdMemberNames(t *testing.T) {
	got := etcdMemberNames("m1 Ready control-plane,etcd\n" +
		"m2 NotReady control-plane,etcd\n" +
		"stale Ready control-plane,etcd\n" +
		"w1 Ready worker\n")
	if !got["m1"] || !got["m2"] || !got["stale"] || got["w1"] || len(got) != 3 {
		t.Fatalf("etcdMemberNames() = %v, want the etcd-labeled nodes regardless of Ready and no workers", got)
	}
}

func TestCountReadyNodes(t *testing.T) {
	tests := []struct {
		name     string
		nodesOut string
		want     int
	}{
		{
			name:     "all ready",
			nodesOut: "NAME   STATUS   ROLES\nm1     Ready    control-plane\nm2     Ready    control-plane\nm3     Ready    worker\n",
			want:     3,
		},
		{
			name:     "notready is never counted",
			nodesOut: "NAME   STATUS     ROLES\nm1     Ready      control-plane\nm2     NotReady   control-plane\nm3     Ready      worker\n",
			want:     2,
		},
		{
			name:     "all notready counts zero",
			nodesOut: "NAME   STATUS     ROLES\nm1     NotReady   control-plane\nm2     NotReady   control-plane\n",
			want:     0,
		},
		{
			name:     "empty output",
			nodesOut: "",
			want:     0,
		},
		{
			name:     "header only",
			nodesOut: "NAME   STATUS   ROLES   AGE   VERSION\n",
			want:     0,
		},
		{
			name:     "cordoned node still counts as ready",
			nodesOut: "NAME   STATUS                     ROLES\nw1     Ready,SchedulingDisabled   worker\n",
			want:     1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := countReadyNodes(tt.nodesOut); got != tt.want {
				t.Errorf("countReadyNodes(%q) = %d, want %d", tt.nodesOut, got, tt.want)
			}
		})
	}
}

func TestOutputHasIPv4IsExact(t *testing.T) {
	out := "2: enp1s0    inet 192.168.20.100/24 brd 192.168.20.255 scope global enp1s0\n"
	if !outputHasIPv4(out, "192.168.20.100") {
		t.Error("outputHasIPv4 did not find the exact address")
	}
	if outputHasIPv4(out, "192.168.20.10") {
		t.Error("outputHasIPv4 matched a prefix of a longer address")
	}
	if outputHasIPv4(out, "") {
		t.Error("outputHasIPv4 matched an empty address")
	}
}

func phase03Config() *config.Config {
	return &config.Config{
		PKI: config.PKIConfig{
			CAName:           "CMS Local CA",
			CertDNSNames:     []string{"cms.internal.local"},
			CertMinValidDays: 30,
		},
		Network: config.NetworkConfig{
			Main: config.NetworkDetail{VIP: "192.168.20.100"},
		},
		Nodes: config.NodesConfig{
			LBs:          []config.NodeDetail{{Name: "lb1", IP: "192.168.20.103"}},
			CMSFrontends: []config.NodeDetail{{Name: "cms1", IP: "192.168.20.101"}},
		},
	}
}

func TestPhase03VerifiesTheChainAndEverySAN(t *testing.T) {
	cfg := phase03Config()
	var lbCmd string
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "openssl x509") {
				lbCmd = cmd
				return "issuer=CN = CMS Local CA\n", "", 0, nil
			}
			if strings.Contains(cmd, "ip -4 -o addr show") {
				if host == "192.168.20.103" {
					return "2: enp1s0    inet 192.168.20.100/24 brd 192.168.20.255 scope global enp1s0\n", "", 0, nil
				}
				return "", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase03(t.Context())
	if !res.Pass {
		t.Fatalf("phase03() = %+v, want a pass", res)
	}
	if lbCmd == "" {
		t.Fatal("phase03 did not run the certificate check")
	}
	for _, want := range []string{
		"openssl verify -CAfile '/usr/local/share/ca-certificates/cms_root_ca.crt' -untrusted /etc/nginx/ssl/cms.crt -verify_hostname 'cms.internal.local'",
		"openssl verify -CAfile '/usr/local/share/ca-certificates/cms_root_ca.crt' -untrusted /etc/nginx/ssl/cms.crt -verify_ip '192.168.20.100'",
		"openssl verify -CAfile '/usr/local/share/ca-certificates/cms_root_ca.crt' -untrusted /etc/nginx/ssl/cms.crt -verify_ip '192.168.20.103'",
	} {
		if !strings.Contains(lbCmd, want) {
			t.Errorf("certificate check is missing %q:\n%s", want, lbCmd)
		}
	}
}

func TestPhase03FailsWhenTheChainVerificationFails(t *testing.T) {
	cfg := phase03Config()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "openssl x509") {
				return "error 20 at 0 depth lookup: unable to get local issuer certificate\n", "", 1, nil
			}
			if strings.Contains(cmd, "ip -4 -o addr show") && host == "192.168.20.103" {
				return "2: enp1s0    inet 192.168.20.100/24 brd 192.168.20.255 scope global enp1s0\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase03(t.Context())
	if res.Pass {
		t.Fatalf("phase03() = %+v, want a failure when the chain does not verify", res)
	}
	if !strings.Contains(res.Details, "certificate check failed") {
		t.Errorf("phase03() details = %q, want the certificate failure", res.Details)
	}
}

func TestPhase05ChecksHTTPReadinessAndLoadedRules(t *testing.T) {
	cfg := &config.Config{Nodes: config.NodesConfig{
		Monitor: config.NodeDetail{Name: "internal-monitor", IP: "192.168.10.20"},
	}}
	var gotCmd string
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, cmd string) (string, string, int, error) {
			gotCmd = cmd
			return "active\nactive\nactive\n", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase05(t.Context())
	if !res.Pass {
		t.Fatalf("phase05() = %+v, want a pass", res)
	}
	for _, want := range []string{
		"prometheus-alertmanager",
		"http://127.0.0.1:3000/api/health",
		"http://127.0.0.1:9090/-/ready",
		"http://127.0.0.1:9093/-/ready",
		`"infrastructure"`,
	} {
		if !strings.Contains(gotCmd, want) {
			t.Errorf("phase05 command is missing %q:\n%s", want, gotCmd)
		}
	}
	if !strings.Contains(res.Details, "alert rules loaded") {
		t.Errorf("phase05() details = %q, want the loaded-rules detail", res.Details)
	}
}

func TestPhase05FailsWhenAListenerIsNotReady(t *testing.T) {
	fastGrafanaReadyRetry(t)

	cfg := &config.Config{Nodes: config.NodesConfig{
		Monitor: config.NodeDetail{Name: "internal-monitor", IP: "192.168.10.20"},
	}}
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, _ string) (string, string, int, error) {
			return "active\nactive\nactive\n", "", 7, errors.New("exit status 7")
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase05(t.Context())
	if res.Pass {
		t.Fatalf("phase05() = %+v, want a failure when a listener is not ready", res)
	}
	if !strings.Contains(res.Details, "readiness check failed") || !strings.Contains(res.Details, "exit status 7") {
		t.Errorf("phase05() details = %q, want the failed probes preserved", res.Details)
	}
}

func TestPhase05FailsWhenAUnitIsInactive(t *testing.T) {
	fastGrafanaReadyRetry(t)

	cfg := &config.Config{Nodes: config.NodesConfig{
		Monitor: config.NodeDetail{Name: "internal-monitor", IP: "192.168.10.20"},
	}}
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, _ string) (string, string, int, error) {
			return "active\ninactive\nactive\n", "", 3, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	if res := v.phase05(t.Context()); res.Pass {
		t.Fatalf("phase05() = %+v, want a failure when a unit is inactive", res)
	}
}

func TestPhase04RejectsRunningButNotReadyMariaDB(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "m1", IP: "192.168.10.11"}},
			Workers: []config.NodeDetail{{Name: "w1", IP: "192.168.10.13"}},
		},
	}
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, _ string) (string, string, int, error) {
			return "m1 Ready control-plane,etcd\nw1 Ready worker\n---CMS_DELIM---\nRunning False\n", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if res := v.phase04(ctx); res.Pass {
		t.Fatalf("phase04() = %+v, want failure when mariadb-0 is Running but Ready=False", res)
	}
}

func TestPhase07RequiresHealthyPrimarySecondarySyncedPair(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{
				{Name: "m1", IP: "192.168.10.11"},
				{Name: "m2", IP: "192.168.10.12"},
				{Name: "m3", IP: "192.168.10.13"},
			},
		},
	}

	t.Run("rejects split-brain two primaries", func(t *testing.T) {
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, _ string, _ string) (string, string, int, error) {
				return "Primary/Unknown\nUpToDate/DUnknown\nStandAlone\n", "", 0, nil
			},
		}
		v := &Verifier{cfg: cfg, ssh: fake}
		if res := v.phase07(t.Context()); res.Pass {
			t.Fatalf("phase07 passed on split-brain: %+v", res)
		}
	})

	t.Run("rejects disconnected or diskless secondary", func(t *testing.T) {
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, host, _ string) (string, string, int, error) {
				if host == "192.168.10.11" {
					return "Primary/Secondary\nUpToDate/Diskless\nConnected\n", "", 0, nil
				}
				return "Secondary/Primary\nDiskless/UpToDate\nConnected\n", "", 0, nil
			},
		}
		v := &Verifier{cfg: cfg, ssh: fake}
		if res := v.phase07(t.Context()); res.Pass {
			t.Fatalf("phase07 passed with Diskless peer: %+v", res)
		}
	})

	t.Run("passes healthy Primary/Secondary UpToDate/UpToDate Connected", func(t *testing.T) {
		fake := &testutil.FakeExecutor{
			RunFunc: func(_ context.Context, host, _ string) (string, string, int, error) {
				if host == "192.168.10.11" {
					return "Primary/Secondary\nUpToDate/UpToDate\nConnected\n", "", 0, nil
				}
				return "Secondary/Primary\nUpToDate/UpToDate\nConnected\n", "", 0, nil
			},
		}
		v := &Verifier{cfg: cfg, ssh: fake}
		if res := v.phase07(t.Context()); !res.Pass {
			t.Fatalf("phase07 failed on healthy pair: %+v", res)
		}
	})
}

func TestCheckCMSBurstEarlyAbortFailsAfter57Successes(t *testing.T) {
	reqs := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqs++
		// Request 1 is initial probe; next 57 are burst successes; then total outage (502).
		if reqs <= 58 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><link href='/wp-content/theme.css'></html>"))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	oldClient := cmsHTTPClient
	cmsHTTPClient = srv.Client()
	t.Cleanup(func() { cmsHTTPClient = oldClient })

	host := strings.TrimPrefix(srv.URL, "https://")
	cfg := &config.Config{
		Network: config.NetworkConfig{Main: config.NetworkDetail{VIP: host}},
	}
	v := &Verifier{cfg: cfg}
	out := v.checkCMS(t.Context(), host)
	if out.pass {
		t.Fatalf("checkCMS passed despite 3 consecutive hard failures after 57 successes: %+v", out)
	}
}
