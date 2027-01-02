package retry

import (
	"context"
	"testing"
	"time"
)

func TestWaitReturnsAsSoonAsPredicatePasses(t *testing.T) {
	calls := 0
	if !Wait(t.Context(), time.Second, time.Millisecond, func() bool {
		calls++
		return calls == 3
	}) {
		t.Fatal("Wait returned false, want true on the third probe")
	}
	if calls != 3 {
		t.Errorf("predicate calls = %d, want 3", calls)
	}
}

func TestWaitTimesOutAfterTheBudget(t *testing.T) {
	calls := 0
	start := time.Now()
	if Wait(t.Context(), 5*time.Millisecond, time.Millisecond, func() bool {
		calls++
		return false
	}) {
		t.Fatal("Wait returned true for a predicate that never passes")
	}
	if calls < 2 {
		t.Errorf("predicate calls = %d, want more than one probe", calls)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Millisecond {
		t.Errorf("Wait returned after %s, before the 5ms budget", elapsed)
	}
}

func TestWaitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if Wait(ctx, time.Hour, time.Millisecond, func() bool { return false }) {
		t.Fatal("Wait returned true for a cancelled context")
	}
}

func TestWaitEnforcesWallClockTimeoutWithSlowPredicate(t *testing.T) {
	calls := 0
	start := time.Now()
	if Wait(t.Context(), 50*time.Millisecond, 5*time.Millisecond, func() bool {
		calls++
		time.Sleep(35 * time.Millisecond)
		return false
	}) {
		t.Fatal("Wait returned true for failing predicate")
	}
	elapsed := time.Since(start)
	// Without Config.Timeout, 12 attempts * 40ms would take ~480ms.
	if elapsed > 200*time.Millisecond {
		t.Fatalf("Wait took %s (calls=%d), exceeded 50ms wall-clock budget by >4x", elapsed, calls)
	}
}

func TestWaitZeroTimeoutProbesOnce(t *testing.T) {
	calls := 0
	Wait(t.Context(), 0, 50*time.Millisecond, func() bool {
		calls++
		return false
	})
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 when timeout <= 0", calls)
	}
}
