package wallclock

import (
	"testing"
	"time"
)

func TestUnsetClockReportsInvalid(t *testing.T) {
	reset()
	if Valid() {
		t.Fatal("fresh clock reports Valid() = true")
	}
	sec, ok := Now()
	if ok || sec != 0 {
		t.Fatalf("Now() = %d, %v; want 0, false", sec, ok)
	}
	ns, ok := NowUnixNano()
	if ok || ns != 0 {
		t.Fatalf("NowUnixNano() = %d, %v; want 0, false", ns, ok)
	}
}

func TestSetAnchorsAndAdvances(t *testing.T) {
	reset()
	defer reset()
	const anchor = int64(1700000000)
	Set(anchor)
	if !Valid() {
		t.Fatal("Valid() = false after Set")
	}
	sec, ok := Now()
	if !ok {
		t.Fatal("Now() ok = false after Set")
	}
	if sec < anchor || sec > anchor+1 {
		t.Fatalf("Now() = %d, want %d (or +1 after a long pause)", sec, anchor)
	}

	// A second Set moves the anchor (forward and backward).
	Set(anchor + 3600)
	if got, _ := Now(); got < anchor+3600 || got > anchor+3601 {
		t.Fatalf("Now() after re-anchor = %d, want ~%d", got, anchor+3600)
	}
	Set(0)
	if !Valid() {
		t.Fatal("Valid() = false after anchoring to epoch zero")
	}
	if got, ok := Now(); !ok || got > 1 {
		t.Fatalf("Now() at epoch anchor = %d, %v; want 0..1, true", got, ok)
	}
}

func TestSetUnixNanoKeepsSubsecondAnchor(t *testing.T) {
	reset()
	defer reset()
	const want = int64(1700000000)*int64(time.Second) + 250_000_000
	SetUnixNano(want)
	got, ok := NowUnixNano()
	if !ok {
		t.Fatal("NowUnixNano() ok = false after SetUnixNano")
	}
	if got < want || got > want+int64(2*time.Second) {
		t.Fatalf("NowUnixNano() = %d, want %d (or shortly after)", got, want)
	}
	if sec, ok := Now(); !ok || sec < 1700000000 || sec > 1700000002 {
		t.Fatalf("Now() = %d, %v, want ~1700000000, true", sec, ok)
	}
}

func TestUnixAtUsesMonotonicDelta(t *testing.T) {
	baseMono := time.Now()
	cases := []struct {
		elapsed time.Duration
		want    int64
	}{
		{0, 1000},
		{999 * time.Millisecond, 1000},
		{time.Second, 1001},
		{5*time.Second + 999*time.Millisecond, 1005},
		{2 * time.Hour, 1000 + 7200},
	}
	for _, c := range cases {
		got := unixAt(1000*int64(time.Second), baseMono, baseMono.Add(c.elapsed))
		if got != c.want {
			t.Errorf("unixAt(elapsed=%v) = %d, want %d", c.elapsed, got, c.want)
		}
	}
	// Backwards elapsed is a negative offset, matching the wall-jump
	// contract (monotonic never goes backwards, but the arithmetic does
	// not clamp).
	if got := unixAt(1000*int64(time.Second), baseMono, baseMono.Add(-2*time.Second)); got != 998 {
		t.Errorf("unixAt(-2s) = %d, want 998", got)
	}
}

func TestSetWallTimeMirrorsRuntime(t *testing.T) {
	// Host builds: setRuntime is a no-op compiled in the host file. The
	// test exercises the call path through Set so the host hook stays
	// covered.
	reset()
	defer reset()
	Set(42)
	setRuntime(42 * int64(time.Second))
	if !Valid() {
		t.Fatal("Valid() = false after Set")
	}
}
