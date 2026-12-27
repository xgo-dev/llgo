package gc_test

import (
	"math"
	"testing"
)

// Pure-Go unit tests for the GOMEMLIMIT byte-count parser, GOGC integer parser,
// soft memory-limit pacing math, idle-span warm-budget clamping, and the
// leaky-bucket anti-thrashing GC CPU limiter mirrored from runtime/gc_memlimit.go.

const (
	testMemLimitOff uint64 = ^uint64(0) >> 1

	testMinTargetNative uint64 = 4 << 20
	testMinStepNative   uint64 = 64 << 10
	testSmallSpan64K    uint64 = 64 << 10
	testHeadroomCap     uint64 = 1 << 20
	testHeadroomDiv     uint64 = 20
	testIdleFloor       uint64 = 256 << 10

	testBucketCapNs uint64 = 50_000_000
	testMaxDebtNs   uint64 = 250_000_000
	testMinWaitNs   uint64 = 1_000_000
	testStepInit    uint64 = 256 << 10
	testStepMax     uint64 = 16 << 20
)

func parseNonNegInt64Model(s string) (uint64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
	} else if s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return 0, false
	}
	var v uint64
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if neg && d != 0 {
			return 0, false
		}
		if v > (testMemLimitOff-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

func parseByteCountModel(s string) (int64, bool) {
	n := len(s)
	if n == 0 {
		return 0, false
	}
	last := s[n-1]
	if last >= '0' && last <= '9' {
		v, ok := parseNonNegInt64Model(s)
		if !ok {
			return 0, false
		}
		return int64(v), true
	}
	if last != 'B' || n < 2 {
		return 0, false
	}
	prev := s[n-2]
	if prev >= '0' && prev <= '9' {
		v, ok := parseNonNegInt64Model(s[:n-1])
		if !ok {
			return 0, false
		}
		return int64(v), true
	}
	if prev != 'i' || n < 4 {
		return 0, false
	}
	var shift uint
	switch s[n-3] {
	case 'K':
		shift = 10
	case 'M':
		shift = 20
	case 'G':
		shift = 30
	case 'T':
		shift = 40
	default:
		return 0, false
	}
	v, ok := parseNonNegInt64Model(s[:n-3])
	if !ok || v > testMemLimitOff>>shift {
		return 0, false
	}
	return int64(v << shift), true
}

func parseInt32Model(s string) (int32, bool) {
	if len(s) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
	} else if s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return 0, false
	}
	maxMag := uint64(1<<31 - 1)
	if neg {
		maxMag = uint64(1 << 31)
	}
	var v uint64
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (maxMag-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	if neg {
		return int32(-int64(v)), true
	}
	return int32(v), true
}

func memLimitHeadroomModel(goal uint64) uint64 {
	h := goal / testHeadroomDiv
	floor := goal >> 3
	if floor > testHeadroomCap {
		floor = testHeadroomCap
	}
	if h < floor {
		h = floor
	}
	return h
}

func memLimitGoalModel(live, mapped, idle, limit uint64) uint64 {
	const maxU64 = ^uint64(0)
	if limit >= testMemLimitOff {
		return maxU64
	}
	active := mapped
	if active >= idle {
		active -= idle
	} else {
		active = live
	}
	if active < live {
		active = live
	}
	var nonLive uint64
	if active > live {
		nonLive = active - live
	}
	var overage uint64
	if mapped > limit {
		overage = mapped - limit
	}
	var floor uint64
	if live > maxU64-testMinStepNative {
		floor = maxU64
	} else {
		floor = live + testMinStepNative
	}
	if nonLive >= limit || overage >= limit-nonLive {
		return floor
	}
	goal := limit - (nonLive + overage)
	headroom := memLimitHeadroomModel(goal)
	if goal > headroom {
		goal -= headroom
	} else {
		goal = 0
	}
	if goal < floor {
		return floor
	}
	return goal
}

func memLimitIdleCapModel(live, mapped, deadBytes, idle, limit uint64) uint64 {
	if limit >= testMemLimitOff {
		return ^uint64(0)
	}
	if live == 0 {
		return 0
	}
	effMapped := uint64(0)
	if mapped >= deadBytes {
		effMapped = mapped - deadBytes
	}
	active := effMapped
	if active >= idle {
		active -= idle
	} else {
		active = live
	}
	if active < live {
		active = live
	}
	headroom := memLimitHeadroomModel(limit)
	var capBytes uint64
	if limit > headroom && active < limit-headroom {
		capBytes = limit - headroom - active
	}
	var floor uint64
	if limit >= testSmallSpan64K*2 {
		if active >= limit {
			floor = testSmallSpan64K
		} else {
			floor = headroom >> 2
			if floor > testIdleFloor {
				floor = testIdleFloor
			}
			if floor < testSmallSpan64K {
				floor = testSmallSpan64K
			}
		}
	}
	if capBytes < floor {
		capBytes = floor
	}
	return capBytes
}

type cpuLimiterModel struct {
	fillNs        uint64
	lastEndNs     int64
	deferStep     uint64
	active        bool
	nextAllowedNs int64
	lastCycle     uint64
}

func deferCeilingModel(live, gogcGoal uint64) uint64 {
	const maxU64 = ^uint64(0)
	fallbackGrowth := live >> 1
	if fallbackGrowth < testMinTargetNative {
		fallbackGrowth = testMinTargetNative
	}
	ceiling := maxU64
	if live <= maxU64-fallbackGrowth {
		ceiling = live + fallbackGrowth
	}
	if gogcGoal < ceiling {
		ceiling = gogcGoal
	}
	return ceiling
}

func (l *cpuLimiterModel) record(startNs, endNs int64, cycle uint64, fromExplicit, limitEnabled bool) {
	if startNs <= 0 || endNs <= 0 {
		return
	}
	if endNs < startNs {
		endNs = startNs
	}
	var mutDur uint64
	if l.lastEndNs > 0 && startNs > l.lastEndNs {
		mutDur = uint64(startNs - l.lastEndNs)
	}
	l.lastEndNs = endNs
	if mutDur >= l.fillNs {
		l.fillNs = 0
	} else {
		l.fillNs -= mutDur
	}
	if fromExplicit || !limitEnabled {
		if l.fillNs < testBucketCapNs {
			l.active = false
			l.nextAllowedNs = 0
			l.deferStep = testStepInit
		}
		return
	}
	gcDur := uint64(endNs - startNs)
	maxFill := testBucketCapNs + testMaxDebtNs
	if gcDur >= maxFill-l.fillNs {
		l.fillNs = maxFill
	} else {
		l.fillNs += gcDur
	}
	if l.fillNs >= testBucketCapNs {
		l.active = true
		l.lastCycle = cycle
		excess := l.fillNs - testBucketCapNs
		waitNs := gcDur
		if waitNs < testMinWaitNs {
			waitNs = testMinWaitNs
		}
		waitNs += excess
		nextNs := uint64(endNs)
		if waitNs > testMemLimitOff-nextNs {
			nextNs = testMemLimitOff
		} else {
			nextNs += waitNs
		}
		l.nextAllowedNs = int64(nextNs)
		l.deferStep = testStepInit
		return
	}
	l.active = false
	l.nextAllowedNs = 0
	l.deferStep = testStepInit
}

func (l *cpuLimiterModel) shouldDefer(memLimited bool, live, add, ceiling uint64, now int64, curTarget *uint64) bool {
	if !memLimited || !l.active {
		return false
	}
	const maxU64 = ^uint64(0)
	after := maxU64
	if live <= maxU64-add {
		after = live + add
	}
	if ceiling != maxU64 && after >= ceiling {
		return false
	}
	if l.nextAllowedNs <= 0 || now <= 0 || now >= l.nextAllowedNs {
		return false
	}
	step := l.deferStep
	if step < testStepInit {
		step = testStepInit
	}
	bumped := maxU64
	if after <= maxU64-step {
		bumped = after + step
	}
	if ceiling != maxU64 && bumped > ceiling {
		bumped = ceiling
	}
	if bumped > *curTarget {
		*curTarget = bumped
	}
	if step < testStepMax {
		nextStep := step << 1
		if nextStep > testStepMax {
			nextStep = testStepMax
		}
		l.deferStep = nextStep
	}
	return true
}

func TestMemLimitParseByteCount(t *testing.T) {
	validCases := []struct {
		in   string
		want int64
	}{
		{"0", 0}, {"-0", 0}, {"+0", 0}, {"1", 1}, {"+1024", 1024},
		{"012345", 12345}, {"98765432100", 98765432100}, {"9223372036854775807", math.MaxInt64},
		{"0B", 0}, {"-0B", 0}, {"1B", 1}, {"1024B", 1024},
		{"012345B", 12345}, {"9223372036854775807B", math.MaxInt64},
		{"0KiB", 0}, {"0MiB", 0}, {"0GiB", 0}, {"0TiB", 0},
		{"1KiB", 1 << 10}, {"05KiB", 5 << 10}, {"64MiB", 64 << 20},
		{"2GiB", 2 << 30}, {"1TiB", 1 << 40}, {"99TiB", 99 << 40},
		{"9007199254740991KiB", 9007199254740991 << 10},
		{"8796093022207MiB", 8796093022207 << 20},
		{"8589934591GiB", 8589934591 << 30},
		{"8388607TiB", 8388607 << 40},
	}
	for _, tc := range validCases {
		if got, ok := parseByteCountModel(tc.in); !ok || got != tc.want {
			t.Errorf("parseByteCount(%q) = (%d, %v), want (%d, true)", tc.in, got, ok, tc.want)
		}
	}

	// Overflow boundaries (+1 over max), invalid syntax, signs, SI suffixes, unsupported units.
	badInputs := []string{
		"9223372036854775808", "9223372036854775808B", "18446744073709551615", "9999999999999999999999",
		"9007199254740992KiB", "8796093022208MiB", "8589934592GiB", "8388608TiB",
		"", "-", "+", "off", "-1", "-1B", "-120KiB", "-891MiB", "-9223372036854775808",
		"a12345", "12345x", "0x12345", "B", "iB", "KiB", "MiB", "GiB", "TiB",
		"1Ki", "10Mi", "100Gi", "99Ti", "22iB", "555EiB", "1PiB",
		"1KB", "1MB", "10MB", "1GB", "1TB", "1K", "10M", "100G", "99T",
		"1mib", "1gib", " 10MiB", "10MiB ",
	}
	for _, in := range badInputs {
		if got, ok := parseByteCountModel(in); got != 0 || ok {
			t.Errorf("parseByteCount(%q) = (%d, %v), want (0, false)", in, got, ok)
		}
	}
}

func TestGOGCParseInt32(t *testing.T) {
	validCases := []struct {
		in   string
		want int32
	}{
		{"0", 0}, {"-0", 0}, {"50", 50}, {"100", 100}, {"-1", -1}, {"+200", 200},
		{"2147483647", math.MaxInt32}, {"-2147483648", math.MinInt32},
	}
	for _, tc := range validCases {
		if got, ok := parseInt32Model(tc.in); !ok || got != tc.want {
			t.Errorf("parseInt32(%q) = (%d, %v), want (%d, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, in := range []string{"2147483648", "-2147483649", "", "-", "+", "off", "100%"} {
		if got, ok := parseInt32Model(in); got != 0 || ok {
			t.Errorf("parseInt32(%q) = (%d, %v), want (0, false)", in, got, ok)
		}
	}
}

func TestMemLimitPacingGoalAndIdleCap(t *testing.T) {
	const maxU64 = ^uint64(0)

	// 1. Disabled limit yields maxU64 and unbounded idle cap.
	if g := memLimitGoalModel(4<<20, 8<<20, 2<<20, testMemLimitOff); g != maxU64 {
		t.Fatalf("disabled limit goal = %d, want maxU64", g)
	}
	if capB := memLimitIdleCapModel(4<<20, 8<<20, 0, 2<<20, testMemLimitOff); capB != maxU64 {
		t.Fatalf("disabled limit idle cap = %d, want maxU64", capB)
	}

	// 2. GOGC=off + 16 MiB limit with 1 MiB live, 4 MiB mapped (2 MiB idle => 1 MiB nonLive).
	// Expected: goal = 16 MiB - 1 MiB = 15 MiB; headroom = 1 MiB => 14 MiB.
	g := memLimitGoalModel(1<<20, 4<<20, 2<<20, 16<<20)
	if g != 14<<20 {
		t.Fatalf("16MiB limit goal = %d, want %d", g, uint64(14<<20))
	}

	// 3. Large 100 MiB limit uses 5% headroom (5 MiB) -> 95 MiB.
	g = memLimitGoalModel(10<<20, 10<<20, 0, 100<<20)
	if g != 95<<20 {
		t.Fatalf("100MiB limit goal = %d, want %d", g, uint64(95<<20))
	}

	// 4. Small 2 MiB limit stays strictly below 2 MiB (headroom = 2 MiB / 8 = 256 KiB -> 1.75 MiB).
	g = memLimitGoalModel(256<<10, 256<<10, 0, 2<<20)
	if g >= 2<<20 || g <= 256<<10 {
		t.Fatalf("2MiB limit goal = %d, want in (256KiB, 2MiB)", g)
	}

	// 5. Live heap exceeding limit clamps cleanly to live + 64 KiB floor (never underflows).
	g = memLimitGoalModel(20<<20, 24<<20, 0, 4<<20)
	if g != (20<<20)+testMinStepNative {
		t.Fatalf("over-limit goal = %d, want %d", g, (20<<20)+testMinStepNative)
	}

	// 6. Zero limit clamps cleanly to live + 64 KiB without underflow.
	g = memLimitGoalModel(1<<20, 2<<20, 0, 0)
	if g != (1<<20)+testMinStepNative {
		t.Fatalf("zero-limit goal = %d, want %d", g, (1<<20)+testMinStepNative)
	}

	// 7. Overage reduces goal when mapped exceeds limit.
	gNoOver := memLimitGoalModel(2<<20, 8<<20, 6<<20, 16<<20)
	gOver := memLimitGoalModel(2<<20, 20<<20, 18<<20, 16<<20)
	if gOver >= gNoOver {
		t.Fatalf("overage did not tighten goal: over=%d >= noOver=%d", gOver, gNoOver)
	}

	// 8. Idle cap: zero for live==0 or limit==0; retains small warm floor
	// near/at limit to prevent per-cycle mmap/munmap churn; excludes pending
	// dead spans queued in the current sweep.
	if capB := memLimitIdleCapModel(0, 8<<20, 0, 8<<20, 16<<20); capB != 0 {
		t.Fatalf("idle cap with live==0 = %d, want 0", capB)
	}
	if capB := memLimitIdleCapModel(1<<20, 1<<20, 0, 0, 0); capB != 0 {
		t.Fatalf("idle cap with limit==0 = %d, want 0", capB)
	}
	if capB := memLimitIdleCapModel(16<<20, 16<<20, 0, 0, 16<<20); capB != testSmallSpan64K {
		t.Fatalf("idle cap at limit = %d, want single-span floor %d", capB, testSmallSpan64K)
	}
	if capB := memLimitIdleCapModel(15<<20+512<<10, 15<<20+512<<10, 0, 0, 16<<20); capB != testIdleFloor {
		t.Fatalf("idle cap in headroom band = %d, want %d", capB, testIdleFloor)
	}
	if capB := memLimitIdleCapModel(2<<20, 22<<20, 20<<20, 0, 16<<20); capB != 13<<20 {
		t.Fatalf("idle cap with 20MiB pending dead spans = %d, want %d", capB, uint64(13<<20))
	}
}

func TestMemLimitCPULimiterAntiThrashing(t *testing.T) {
	t.Run("normal_reclaimable_never_throttles", func(t *testing.T) {
		var l cpuLimiterModel
		now := int64(1_000_000_000)
		for cycle := uint64(1); cycle <= 200; cycle++ {
			now += 4_000_000 // 4 ms mutator
			start := now
			now += 500_000 // 0.5 ms GC
			l.record(start, now, cycle, false, true)
			if l.active {
				t.Fatalf("cycle %d: limiter falsely activated on 11%% GC CPU", cycle)
			}
		}
		if l.lastCycle != 0 {
			t.Fatalf("lastCycle = %d, want 0", l.lastCycle)
		}
	})

	t.Run("sustained_thrash_capped_at_50_percent", func(t *testing.T) {
		var l cpuLimiterModel
		now := int64(1_000_000_000)
		var postMut, postGC int64
		saturatedAt := uint64(0)
		for cycle := uint64(1); cycle <= 250; cycle++ {
			mut := int64(20_000) // 20 us tight-loop alloc
			if l.active && l.nextAllowedNs > now+mut {
				mut = l.nextAllowedNs - now
			}
			now += mut
			start := now
			gcDur := int64(5_000_000) // 5 ms STW scan
			now += gcDur
			if saturatedAt > 0 {
				postMut += mut
				postGC += gcDur
			}
			l.record(start, now, cycle, false, true)
			if saturatedAt == 0 && l.active {
				saturatedAt = cycle
			}
		}
		if saturatedAt == 0 || saturatedAt > 15 {
			t.Fatalf("expected limiter activation near 50ms burst (<=15 cycles), got cycle %d", saturatedAt)
		}
		gcPct := float64(postGC) / float64(postGC+postMut) * 100.0
		if gcPct > 51.5 {
			t.Fatalf("sustained GC CPU = %.2f%%, want <= 51.5%% (postGC=%d postMut=%d)", gcPct, postGC, postMut)
		}
	})

	t.Run("growing_gc_duration_stays_bounded", func(t *testing.T) {
		var l cpuLimiterModel
		now := int64(1_000_000_000)
		var postMut, postGC int64
		saturated := false
		for cycle := uint64(1); cycle <= 160; cycle++ {
			mut := int64(50_000)
			if l.active && l.nextAllowedNs > now+mut {
				mut = l.nextAllowedNs - now
			}
			now += mut
			start := now
			gcDur := int64(2_000_000 + (cycle%20)*400_000)
			now += gcDur
			if saturated {
				postMut += mut
				postGC += gcDur
			}
			l.record(start, now, cycle, false, true)
			if !saturated && l.active {
				saturated = true
			}
		}
		if !saturated {
			t.Fatal("expected limiter to activate under growing GC duration")
		}
		gcPct := float64(postGC) / float64(postGC+postMut) * 100.0
		if gcPct > 52.0 {
			t.Fatalf("growing-pause GC CPU = %.2f%%, want <= 52.0%%", gcPct)
		}
	})

	t.Run("tiny_gc_duration_uses_min_wait", func(t *testing.T) {
		var l cpuLimiterModel
		now := int64(1_000_000_000)
		var postMut, postGC int64
		saturated := false
		for cycle := uint64(1); cycle <= 3000; cycle++ {
			mut := int64(5_000) // 5 us
			if l.active && l.nextAllowedNs > now+mut {
				mut = l.nextAllowedNs - now
			}
			now += mut
			start := now
			gcDur := int64(40_000) // 40 us
			now += gcDur
			if saturated {
				postMut += mut
				postGC += gcDur
			}
			l.record(start, now, cycle, false, true)
			if !saturated && l.active {
				saturated = true
			}
		}
		if !saturated {
			t.Fatal("expected limiter activation on high-frequency tiny GCs")
		}
		gcPct := float64(postGC) / float64(postGC+postMut) * 100.0
		if gcPct > 52.0 {
			t.Fatalf("tiny-pause GC CPU = %.2f%%, want <= 52.0%%", gcPct)
		}
	})

	t.Run("recovery_and_explicit_gc_and_defer_backoff", func(t *testing.T) {
		var l cpuLimiterModel
		now := int64(1_000_000_000)

		// Normal GOGC cycles while GOMEMLIMIT=off must not pre-fill the bucket.
		for cycle := uint64(1); cycle <= 5; cycle++ {
			now += 10_000
			start := now
			now += 30_000_000
			l.record(start, now, cycle, false, false)
		}
		if l.active || l.fillNs != 0 {
			t.Fatalf("GOMEMLIMIT=off must not fill limiter bucket: active=%v fill=%d", l.active, l.fillNs)
		}

		for cycle := uint64(6); cycle <= 17; cycle++ {
			now += 10_000
			start := now
			now += 5_000_000
			l.record(start, now, cycle, false, true)
		}
		if !l.active {
			t.Fatal("expected limiter active after 60ms of GC")
		}

		// Verify exponential backoff deferral and deferral ceiling.
		live := uint64(20 << 20)
		target := live + testMinStepNative
		ceiling := deferCeilingModel(live, ^uint64(0)) // GOGC=off => 30 MiB
		if ceiling != 30<<20 {
			t.Fatalf("deferCeiling(20MiB, off) = %d, want %d", ceiling, uint64(30<<20))
		}
		if !l.shouldDefer(true, live, 64<<10, ceiling, now+100_000, &target) {
			t.Fatal("expected deferral inside mandatory mutator window")
		}
		if target <= live+64<<10 {
			t.Fatalf("expected bumped target > live+64KiB, got %d", target)
		}
		// Reaching deferCeiling bypasses memory-limit deferral even with GOGC=off.
		if l.shouldDefer(true, ceiling, 64<<10, ceiling, now+100_000, &target) {
			t.Fatal("expected deferral ceiling to force GC even with GOGC=off")
		}
		// Past nextAllowedNs allows GC to run.
		if l.shouldDefer(true, live, 64<<10, ceiling, l.nextAllowedNs, &target) {
			t.Fatal("expected GC allowed once nextAllowedNs reached")
		}

		// Long mutator interval drains bucket and disables limiter.
		now += 200_000_000 // 200 ms mutator
		l.record(now, now+500_000, 18, false, true)
		if l.active {
			t.Fatal("expected limiter to turn off after 200ms mutator recovery")
		}

		// Explicit GC does not fill bucket.
		for c := uint64(19); c <= 40; c++ {
			now += 1_000
			start := now
			now += 10_000_000
			l.record(start, now, c, true, true)
		}
		if l.active {
			t.Fatal("explicit runtime.GC() must not activate CPU limiter")
		}

		// Zero clock is a safe no-op.
		l.record(0, 0, 41, false, true)
	})

	t.Run("slow_runner_long_pause_bounds_deferral_under_gogc_off", func(t *testing.T) {
		// Reproduces a slow 2-vCPU runner where a single GC pause (80 ms) right
		// after lowering SetMemoryLimit(2MiB) with 20 MiB live exceeds the 50 ms
		// burst cap and opens a 110 ms deferral window, followed by a fast 24 MiB
		// allocation loop completing in 15 ms with GOGC=off.
		const (
			baseLive  uint64 = 20 << 20
			softLimit uint64 = 2 << 20
			chunk     uint64 = 64 << 10
			totalStep        = (24 << 20) / chunk // 384 x 64 KiB = 24 MiB
		)
		var l cpuLimiterModel
		now := int64(1_000_000_000)

		// Single 80 ms GC pause activates the limiter with a 110 ms deferral window.
		l.record(now, now+80_000_000, 20, false, true)
		now += 80_000_000
		if !l.active {
			t.Fatal("expected 80 ms pause to activate limiter")
		}

		live := baseLive
		target := memLimitGoalModel(live, live, 0, softLimit)
		ceiling := deferCeilingModel(live, ^uint64(0)) // 30 MiB
		cycles := 0
		var peakLive uint64
		for i := uint64(0); i < totalStep; i++ {
			now += 40_000 // ~15 ms total across 384 chunks (< 110 ms deferral window)
			if live+chunk >= target {
				if !l.shouldDefer(true, live, chunk, ceiling, now, &target) {
					cycles++
					start := now
					now += 80_000_000 // slow 80 ms GC reclaims transient allocations
					live = baseLive
					l.record(start, now, uint64(20+cycles), false, true)
					target = memLimitGoalModel(live, live, 0, softLimit)
					ceiling = deferCeilingModel(live, ^uint64(0))
				}
			}
			live += chunk
			if live > peakLive {
				peakLive = live
			}
		}
		if cycles < 2 {
			t.Fatalf("expected GC to fire at deferral ceiling under GOGC=off on slow runner, got cycles=%d (peak=%dMiB)",
				cycles, peakLive>>20)
		}
		if cycles > 8 {
			t.Fatalf("anti-thrashing limiter failed to curb GC frequency: got cycles=%d (unthrottled=384)", cycles)
		}
		if peakLive > ceiling+chunk {
			t.Fatalf("peak heap %dMiB exceeded deferral ceiling %dMiB", peakLive>>20, ceiling>>20)
		}
	})
}
