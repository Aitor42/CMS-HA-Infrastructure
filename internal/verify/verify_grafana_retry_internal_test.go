package verify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/retry"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

// fastGrafanaReadyRetry keeps the startup-retry tests fast while exercising the
// same retry budget shape as a real verification run.
func fastGrafanaReadyRetry(t *testing.T) {
	t.Helper()
	orig := grafanaReadyRetry
	grafanaReadyRetry = retry.Config{MaxAttempts: 3, Interval: time.Millisecond}
	t.Cleanup(func() { grafanaReadyRetry = orig })
}

// routeGrafanaGETToTestServer points the package's default HTTP client at a
// local server, so grafanaGET still exercises its real URL-building and
// authentication code without a hard-coded port 3000 listener.
func routeGrafanaGETToTestServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	orig := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: rewriteTransport{target: target}}
	t.Cleanup(func() { http.DefaultClient = orig })
}

type rewriteTransport struct{ target *url.URL }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = rt.target.Scheme
	req.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// TestGrafanaGETRetriesATransientDatabaseLock replays the nightly
// 48074019267 failure: /api/datasources answered 500 while Grafana's own
// dashboard provisioning still held the SQLite database, then recovered.
func TestGrafanaGETRetriesATransientDatabaseLock(t *testing.T) {
	fastGrafanaReadyRetry(t)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"InternalError","messageId":"sqlstore.max-retries-reached"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	routeGrafanaGETToTestServer(t, srv)

	status, body, err := grafanaGET(context.Background(), "192.168.10.20", "/api/datasources", "secret")
	if err != nil {
		t.Fatalf("grafanaGET() error = %v, want the retried request to succeed", err)
	}
	if status != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("grafanaGET() = HTTP %d %q, want HTTP 200 []", status, body)
	}
	if calls != 2 {
		t.Errorf("grafanaGET issued %d request(s), want 2 (transient 500, then success)", calls)
	}
}

// TestGrafanaGETDoesNotRetryUnauthorized keeps a wrong credential a fast,
// explicit failure: retrying an auth error would waste the budget and hide it.
func TestGrafanaGETDoesNotRetryUnauthorized(t *testing.T) {
	fastGrafanaReadyRetry(t)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	routeGrafanaGETToTestServer(t, srv)

	status, _, err := grafanaGET(context.Background(), "192.168.10.20", "/api/datasources", "wrong")
	if err != nil {
		t.Fatalf("grafanaGET() error = %v, want the 401 surfaced to the caller", err)
	}
	if status != http.StatusUnauthorized {
		t.Errorf("grafanaGET() = HTTP %d, want 401", status)
	}
	if calls != 1 {
		t.Errorf("grafanaGET issued %d request(s), want no retry for 401", calls)
	}
}

// TestGrafanaGETStopsAfterTheRetryBudget keeps a permanently broken Grafana
// from turning verification into a hang.
func TestGrafanaGETStopsAfterTheRetryBudget(t *testing.T) {
	fastGrafanaReadyRetry(t)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"InternalError","messageId":"sqlstore.max-retries-reached"}`))
	}))
	defer srv.Close()
	routeGrafanaGETToTestServer(t, srv)

	status, _, err := grafanaGET(context.Background(), "192.168.10.20", "/api/datasources", "secret")
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("grafanaGET() error = %v, want the last 500 surfaced", err)
	}
	if status != http.StatusInternalServerError {
		t.Errorf("grafanaGET() = HTTP %d, want the last 500 status", status)
	}
	if calls != grafanaReadyRetry.MaxAttempts {
		t.Errorf("grafanaGET issued %d request(s), want the %d-attempt budget", calls, grafanaReadyRetry.MaxAttempts)
	}
}

// TestPhase05RetriesWhileGrafanaSettles replays the same nightly: the
// readiness command failed once because the health endpoint returned 500 while
// the database was locked, then passed on the next attempt.
func TestPhase05RetriesWhileGrafanaSettles(t *testing.T) {
	fastGrafanaReadyRetry(t)

	cfg := &config.Config{Nodes: config.NodesConfig{
		Monitor: config.NodeDetail{Name: "internal-monitor", IP: "192.168.10.20"},
	}}
	calls := 0
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _ string, _ string) (string, string, int, error) {
			calls++
			if calls == 1 {
				return "active\nactive\nactive\n", "curl: (22) The requested URL returned error: 500", 22, errors.New("exit status 22")
			}
			return "active\nactive\nactive\n", "", 0, nil
		},
	}
	v := &Verifier{cfg: cfg, ssh: fake}

	res := v.phase05(context.Background())
	if !res.Pass {
		t.Fatalf("phase05() = %+v, want a pass after the transient 500", res)
	}
	if calls != 2 {
		t.Errorf("phase05 ran the readiness command %d time(s), want 2", calls)
	}
}
