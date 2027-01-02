//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host tests for the work-slot protocol and the runner park/wake sequence.
// The volatile word accesses are real atomics here; on the target they are the
// C glue's volatile accessors.
package core1

import (
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// hostSlot backs the slot's word accesses with real atomics, the closest a
// single-process test can get to the target's volatile C accesses.
func hostSlot() *slot {
	return newSlot(
		func(p *uint32) uint32 { return atomic.LoadUint32(p) },
		func(p *uint32, v uint32) { atomic.StoreUint32(p, v) },
		func() {},
	)
}

func TestPostRunNextRoundTrip(t *testing.T) {
	s := hostSlot()
	if !s.idle() {
		t.Fatal("fresh slot reports busy")
	}
	calls := 0
	if !s.post(func() { calls++ }) {
		t.Fatal("post of an idle slot was refused")
	}
	if s.idle() {
		t.Fatal("slot reports idle with a job in flight")
	}
	if s.wait(0) {
		t.Fatal("wait(0) reported an unrun job done")
	}
	// wait(4) polls a few times; the job is still unrun, so it times out.
	if s.wait(4) {
		t.Fatal("wait did not time out on an unrun job")
	}
	s.runNext()
	if calls != 1 {
		t.Fatalf("job ran %d times, want 1", calls)
	}
	if !s.wait(4) {
		t.Fatal("wait did not report done after the runner acknowledged")
	}
	if !s.post(func() { calls += 2 }) || s.idle() {
		t.Fatal("second post failed or left the slot idle")
	}
	s.runNext()
	if calls != 3 {
		t.Fatalf("after second job calls = %d, want 3", calls)
	}
}

func TestPostRejectsBusySlot(t *testing.T) {
	s := hostSlot()
	first, second := 0, 0
	if !s.post(func() { first++ }) {
		t.Fatal("first post refused")
	}
	if s.post(func() { second++ }) {
		t.Fatal("post accepted while a job was in flight")
	}
	s.runNext()
	if first != 1 || second != 0 {
		t.Fatalf("ran first=%d second=%d, want 1 and 0", first, second)
	}
	if !s.post(func() { second++ }) || s.wait(0) {
		t.Fatal("post after the slot drained failed")
	}
	s.runNext()
	if second != 1 {
		t.Fatalf("second job did not run (%d)", second)
	}
	if !s.wait(0) {
		t.Fatal("slot not idle after the second job completed")
	}
}

func TestPostRejectsNil(t *testing.T) {
	s := hostSlot()
	if s.post(nil) {
		t.Fatal("nil job accepted")
	}
	if !s.idle() {
		t.Fatal("nil post left the slot busy")
	}
}

func TestWaitTimesOutWithoutConsumingTheJob(t *testing.T) {
	s := hostSlot()
	if !s.wait(8) {
		t.Fatal("idle slot did not report done")
	}
	ran := false
	if !s.post(func() { ran = true }) {
		t.Fatal("post refused")
	}
	if s.wait(0) {
		t.Fatal("wait(0) claimed a job in flight was done")
	}
	if s.wait(16) {
		t.Fatal("wait(16) did not time out")
	}
	if s.idle() {
		t.Fatal("timed-out wait marked the job done")
	}
	s.runNext()
	if !ran {
		t.Fatal("the job did not survive the timed-out wait")
	}
	if !s.wait(0) {
		t.Fatal("wait(0) after completion did not report done")
	}
}

func TestCountersWrap(t *testing.T) {
	s := hostSlot()
	// Both counters sit at the last uint32 value: the next post wraps seq to
	// 0 and the acknowledgement wraps done to 0 as well.
	s.seq, s.done = ^uint32(0), ^uint32(0)
	for round := 0; round < 3; round++ {
		if !s.idle() {
			t.Fatalf("round %d: slot busy before post", round)
		}
		n := 0
		if !s.post(func() { n++ }) {
			t.Fatalf("round %d: post refused across the wrap", round)
		}
		if s.idle() {
			t.Fatalf("round %d: slot idle right after post", round)
		}
		if s.wait(4) {
			t.Fatalf("round %d: wait returned true before the runner ran", round)
		}
		s.runNext()
		if n != 1 {
			t.Fatalf("round %d: job ran %d times, want 1", round, n)
		}
		if !s.wait(4) {
			t.Fatalf("round %d: wait did not report done after runNext", round)
		}
	}
}

func TestTryRunNonBlocking(t *testing.T) {
	s := hostSlot()
	if s.tryRun() {
		t.Fatal("tryRun on an empty slot reported a job")
	}
	ran := 0
	if !s.post(func() { ran++ }) {
		t.Fatal("post refused")
	}
	if !s.tryRun() {
		t.Fatal("tryRun did not run the posted job")
	}
	if ran != 1 || !s.idle() {
		t.Fatalf("tryRun ran %d times, idle = %v", ran, s.idle())
	}
	if s.tryRun() {
		t.Fatal("tryRun reran an acknowledged job")
	}
}

// parkHarness drives the runner state machine with host stand-ins for the
// rv32 park primitives, and replays a post at a chosen step of the park to
// check the wakeup handover does not lose it.
type parkHarness struct {
	slot     *slot
	log      []string
	latched  bool // the wake latch the poster sets and the park clears
	onClear  func(*parkHarness)
	onWait   func(*parkHarness)
	waitSeen bool
}

func newParkHarness(postAt func(h *parkHarness)) *parkHarness {
	h := &parkHarness{slot: hostSlot()}
	h.onClear = postAt
	return h
}

func (h *parkHarness) post() {
	h.latched = true
	if !h.slot.post(func() {}) {
		panic("post refused in harness")
	}
}

func (h *parkHarness) runner() *runner {
	return &runner{
		slot:    h.slot,
		disable: func() { h.log = append(h.log, "disable") },
		clearWake: func() {
			h.log = append(h.log, "clear")
			h.latched = false
			if h.onClear != nil {
				h.onClear(h)
			}
		},
		enable: func() { h.log = append(h.log, "enable") },
		wait: func() {
			h.log = append(h.log, "wait")
			h.waitSeen = true
			if h.onWait != nil {
				h.onWait(h)
			}
		},
	}
}

func TestRunnerRunsPostedJob(t *testing.T) {
	h := newParkHarness(nil)
	ran := false
	if !h.slot.post(func() { ran = true }) {
		t.Fatal("post refused")
	}
	h.runner().step()
	if !ran {
		t.Fatal("runner with a posted job did not run it")
	}
	if len(h.log) != 0 || h.waitSeen {
		t.Fatalf("runner touched the park path with a job waiting: %v", h.log)
	}
}

func TestRunnerParksAndWakesOnPost(t *testing.T) {
	h := newParkHarness(nil)
	h.onWait = func(h *parkHarness) {
		// The poster wakes the parked hart: publish the slot and latch the IPI.
		h.latched = true
		if !h.slot.post(func() {}) {
			t.Fatal("post refused while parked")
		}
	}
	r := h.runner()
	r.step()
	if !h.waitSeen {
		t.Fatal("runner never reached the wait on an idle slot")
	}
	want := []string{"disable", "clear", "wait", "clear", "enable"}
	if !slices.Equal(h.log, want) {
		t.Fatalf("park sequence = %v, want %v", h.log, want)
	}
	if h.latched {
		t.Fatal("wake latch survived the post-wait clear")
	}
	if h.slot.idle() {
		t.Fatal("job posted from the wait was not pending")
	}
	h.log = nil
	r.step()
	if !h.slot.idle() || len(h.log) != 0 {
		t.Fatalf("runner did not consume the woken job: idle=%v log=%v", h.slot.idle(), h.log)
	}
}

func TestRunnerRechecksSlotAfterClearingWake(t *testing.T) {
	h := newParkHarness(nil)
	h.onClear = func(h *parkHarness) {
		// A post that lands right after the clear is visible to the re-check,
		// so the runner must not go to WFI at all.
		h.post()
	}
	r := h.runner()
	r.step()
	if h.waitSeen {
		t.Fatal("runner parked although the re-check saw a job")
	}
	want := []string{"disable", "clear", "enable"}
	if !slices.Equal(h.log, want) {
		t.Fatalf("recheck sequence = %v, want %v", h.log, want)
	}
	if h.slot.idle() {
		t.Fatal("job posted after the clear is not pending")
	}
}

func TestRunnerClearsStaleWakeBeforeParking(t *testing.T) {
	h := newParkHarness(nil)
	h.latched = true // a wake from an earlier post that is already consumed
	h.runner().step()
	if !h.waitSeen {
		t.Fatal("runner never reached the wait on an idle slot")
	}
	if h.latched {
		t.Fatal("stale wake latch survived the pre-wait clear")
	}
	want := []string{"disable", "clear", "wait", "clear", "enable"}
	if !slices.Equal(h.log, want) {
		t.Fatalf("park sequence = %v, want %v", h.log, want)
	}
}

// TestS31Core1ParksInC guards the GC shadow-frame invariant: the S31 core-1
// runner must park in C and keep its Go entries free of a parked shadow
// frame.  A Go runner loop parked in WFI left its gTLS.gcFrame frame in core
// 0's chain and made a later GC walk into a reused core-0 stack slot.
func TestS31Core1ParksInC(t *testing.T) {
	cSrc, err := os.ReadFile("core1_esp32s31.c")
	if err != nil {
		t.Fatal(err)
	}
	goSrc, err := os.ReadFile("core1_esp32s31.go")
	if err != nil {
		t.Fatal(err)
	}
	c := string(cSrc)
	for _, want := range []string{
		`call llgo_core1_loop`,
		`llgoCore1Pending`,
		`llgoCore1RunOnce`,
		`llgoCore1Ack`,
	} {
		if !strings.Contains(c, want) {
			t.Errorf("core1_esp32s31.c missing %q; core-1 must park in C", want)
		}
	}
	if strings.Contains(c, `call llgoCore1Main`) {
		t.Error("core1_esp32s31.c still calls the old Go runner loop")
	}
	g := string(goSrc)
	if strings.Contains(g, `//export llgoCore1Main`) {
		t.Error("core1_esp32s31.go still exports the Go runner loop")
	}
	for _, want := range []string{
		`//export llgoCore1Pending`,
		`//export llgoCore1RunOnce`,
		`//export llgoCore1Ack`,
	} {
		if !strings.Contains(g, want) {
			t.Errorf("core1_esp32s31.go missing %q", want)
		}
	}
}
