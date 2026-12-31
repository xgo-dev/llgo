package dag

import (
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/compiler"
)

func TestCodegenTraceUsesWorkerTiming(t *testing.T) {
	trace := newTraceRecorderWithLanes(true, 1)
	start := trace.origin
	ipa := trace.recordSpan("ipa", "stage3", 0, start, start.Add(time.Millisecond), nil)
	state := newBuildTraceState(trace, ipa, nil)
	before := len(trace.events)
	// Simulate 10ms of setup before the worker starts and 4ms of
	// response transport after lowering.
	result := &compiler.CodegenResult{
		MidStart: start.Add(10 * time.Millisecond),
		MidEnd:   3 * time.Millisecond, Lower: 5 * time.Millisecond,
	}
	got := recordLoweringTime(trace, state, "p", 1, start, start.Add(22*time.Millisecond), result)
	if got.overhead != 14*time.Millisecond || got.midEnd != result.MidEnd || got.lower != result.Lower {
		t.Fatalf("inconsistent lowering time: %+v", got)
	}
	events := trace.events[before:]
	if len(events) != 7 {
		t.Fatalf("want three spans and two flow pairs, got %+v", events)
	}
	for i, want := range []struct {
		name            string
		start, duration int64
	}{
		{"lower-package:p", 0, 22000},
		{"midend:p", 10000, 3000},
		{"lower:p", 13000, 5000},
	} {
		e := events[i]
		if e.Ph != "X" || e.TID != 1 || e.Name != want.name || e.TS != want.start || e.Dur != want.duration {
			t.Fatalf("span %d: %+v, want %+v", i, e, want)
		}
	}
	for i, want := range []string{"ipa -> midend:p", "midend:p -> lower:p"} {
		from, to := events[3+i*2], events[4+i*2]
		if from.Name != want || to.Name != want || from.Ph != "s" || to.Ph != "f" || from.ID != to.ID {
			t.Fatalf("flow %d: %+v -> %+v, want %s", i, from, to, want)
		}
	}
	if got := state.lowerSpans["p"]; got.name != "lower:p" || !got.end.Equal(start.Add(18*time.Millisecond)) {
		t.Fatalf("missing or mistimed lowering predecessor for code generation: %+v", got)
	}
}
