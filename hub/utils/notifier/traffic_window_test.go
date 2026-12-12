package notifier

import (
	"testing"
	"time"
)

func TestTrafficWindowRollingSumsAndGlitchGuard(t *testing.T) {
	tr := NewTrafficWindowTracker()
	base := time.Date(2026, 12, 13, 10, 0, 10, 0, time.UTC)

	// Initial sample sets baseline without adding delta.
	tr.Observe("n1", base, 100<<30, 10<<30, 0, 0)
	// Duplicate or older timestamp must be ignored.
	tr.Observe("n1", base, 105<<30, 10<<30, 0, 0)
	tr.Observe("n1", base.Add(-time.Second), 105<<30, 10<<30, 0, 0)

	st := tr.Stats("n1", base)
	if !st.Initialized || st.Up10m != 0 || st.Up1h != 0 {
		t.Fatalf("unexpected initial stats: %+v", st)
	}

	// Impossible 1-second 500 GiB counter jump (> 2 GiB/s) must be rejected.
	tr.Observe("n1", base.Add(2*time.Second), (100+500)<<30, 10<<30, 0, 0)
	st = tr.Stats("n1", base.Add(2*time.Second))
	if st.Up10m != 0 {
		t.Fatalf("expected glitch jump to be ignored, got Up10m=%d", st.Up10m)
	}

	// Real 25 GiB upload over 30 minutes (5 GiB every 6 minutes) + counter reset halfway.
	curUp := uint64((100 + 500) << 30)
	ts := base.Add(2 * time.Second)
	for i := 0; i < 3; i++ {
		ts = ts.Add(6 * time.Minute)
		curUp += 5 << 30
		tr.Observe("n1", ts, int64(curUp), 10<<30, 20<<20, 1<<20)
	}
	// Counter reset to 5 GiB (new counter < previous, within reset delta).
	ts = ts.Add(6 * time.Minute)
	tr.Observe("n1", ts, 5<<30, 1<<30, 20<<20, 1<<20)
	ts = ts.Add(6 * time.Minute)
	tr.Observe("n1", ts, 10<<30, 1<<30, 20<<20, 1<<20)

	st = tr.Stats("n1", ts)
	// 10m covers the last reset+5GiB (10 GiB total in last 10m if ts-6m and ts both fall in 10m).
	if st.Up1h != 25<<30 {
		t.Fatalf("expected Up1h=25GiB, got %d (%.2f GiB)", st.Up1h, float64(st.Up1h)/gibBytes)
	}
	if st.Up24h != 25<<30 {
		t.Fatalf("expected Up24h=25GiB, got %d", st.Up24h)
	}
	if st.CurrentUpRate != 20<<20 {
		t.Fatalf("expected CurrentUpRate=20MiB/s, got %d", st.CurrentUpRate)
	}

	// Advance 2 hours later: 1h should expire, 24h should retain 25 GiB.
	later := ts.Add(2 * time.Hour)
	stLater := tr.Stats("n1", later)
	if stLater.Up1h != 0 || stLater.Up24h != 25<<30 {
		t.Fatalf("expected Up1h=0 and Up24h=25GiB, got Up1h=%d Up24h=%d", stLater.Up1h, stLater.Up24h)
	}
}

func TestTrafficWindowSustainedExceedsMinuteBoundaryAndBurstRejection(t *testing.T) {
	tr := NewTrafficWindowTracker()
	start := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// Seed 5 consecutive minutes at 30 MiB/s upload (threshold 25 MiB/s, 5m).
	for m := 0; m < 5; m++ {
		tr.SeedBucket("n1", start.Add(time.Duration(m)*time.Minute), time.Minute, (30<<20)*60, 0)
	}

	// At 12:05:02 (2 seconds into minute 12:05), curMin only has 0 bytes so far,
	// but the 5 completed minutes [12:00..12:04] must still trigger SustainedExceeds!
	checkAtBoundary := start.Add(5*time.Minute + 2*time.Second)
	ok, rate := tr.SustainedExceeds("n1", checkAtBoundary, "up", 25<<20, 5)
	if !ok || rate < 25<<20 {
		t.Fatalf("expected SustainedExceeds=true at :02 boundary, got ok=%v rate=%d", ok, rate)
	}

	// A single massive 1-minute spike must NOT trigger 5-minute sustained breach.
	tr.SeedBucket("burst", start.Add(4*time.Minute), time.Minute, (200<<20)*60, 0)
	okBurst, _ := tr.SustainedExceeds("burst", start.Add(4*time.Minute+30*time.Second), "up", 25<<20, 5)
	if okBurst {
		t.Fatal("single-minute spike should not spoof 5-minute sustained rate")
	}
}
