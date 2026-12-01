package verify

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/retry"
)

// These tests cover the settle window that opens between the deploy and the
// verification snapshot: a cluster that restarted k3s near the end of the
// deploy answers 500 (or refuses the connection) for a few dozen seconds
// before the CMS serves again. Verification must wait for that blip instead of
// failing every DB-dependent check on it, and must still give up when the
// stack never answers.

func fastStackReadyRetry(t *testing.T) {
	t.Helper()
	orig := stackReadyRetry
	stackReadyRetry = retry.Config{MaxAttempts: 5, Interval: time.Millisecond}
	t.Cleanup(func() { stackReadyRetry = orig })
}

func settleVerifier(t *testing.T, vip string) *Verifier {
	t.Helper()
	return &Verifier{cfg: &config.Config{
		Network: config.NetworkConfig{
			Main: config.NetworkDetail{VIP: vip},
		},
	}}
}

// TestWaitForStackReadyRetriesUntilTheCMSAnswers replays the 2026-11-30
// nightly: the first probes hit WordPress while MariaDB is still reconnecting
// and get HTTP 500, then the frontend serves normally.
func TestWaitForStackReadyRetriesUntilTheCMSAnswers(t *testing.T) {
	fastStackReadyRetry(t)

	var calls atomic.Int32
	srv := newTestServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			http.Error(w, "Error establishing a database connection", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, wpMarkup)
	}))
	v := settleVerifier(t, strings.TrimPrefix(srv.URL, "https://"))

	v.waitForStackReady(context.Background())

	if got := calls.Load(); got != 3 {
		t.Errorf("probed the CMS %d time(s), want 3 (two 500s, then success)", got)
	}
}

// TestWaitForStackReadyGivesUpAndLetsTheChecksReport makes sure the wait is a
// bounded grace period, not a hang: when the CMS never answers the function
// returns and the normal checks run and report the real failure.
func TestWaitForStackReadyGivesUpAndLetsTheChecksReport(t *testing.T) {
	fastStackReadyRetry(t)

	var calls atomic.Int32
	srv := newTestServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "Error establishing a database connection", http.StatusInternalServerError)
	}))
	v := settleVerifier(t, strings.TrimPrefix(srv.URL, "https://"))

	done := make(chan struct{})
	go func() {
		defer close(done)
		v.waitForStackReady(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waitForStackReady did not return within the shrunk budget")
	}
	if got := calls.Load(); got < 2 {
		t.Errorf("probed the CMS %d time(s), want the failure to be retried", got)
	}
}

// TestWaitForStackReadySkipsWhenNoVIPIsConfigured keeps standalone verifiers
// (and the tests that build a bare Verifier) working without a VIP.
func TestWaitForStackReadySkipsWhenNoVIPIsConfigured(t *testing.T) {
	fastStackReadyRetry(t)
	v := settleVerifier(t, "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		v.waitForStackReady(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waitForStackReady waited although no VIP is configured")
	}
}
