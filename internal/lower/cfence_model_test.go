// Formal Verification (Group 5): Exhaustive explicit-state BFS model for
// NewGen's Per-Call-Site 4-Byte CFence Epoch Protocol & Concurrent DSO Loading
// (Proposal 05 §3.2; pairs with verify/lean/CFenceEpoch.lean).
//
// Protocol & 4-byte wraparound / 0-sentinel resolution:
//   - UNINIT = 0 (never used as an active safe or fenced token).
//   - Active safe epochs are odd integers: 1, 3, ..., MAX_ACTIVE_ODD (0xFFFF_FFFD).
//   - Cached fenced token for epoch tok is tok + 1 (always even, strictly in
//     [2, 0xFFFF_FFFE], NEVER equal to UNINIT = 0!).
//   - On saturation (tok == SATURATED = 0xFFFF_FFFF), globalTok NEVER wraps back
//     to 1: fastPath(site, tok) = (tok != SATURATED && site == tok) is false for
//     every site, permanently forcing the safe conservative fenced path.
//   - Mandatory synchronization order proved necessary by the model:
//   - Loader (`dlopen` of unsafe DSO):
//     Step 1: Publish `unsafeVisible = true` (DSO table updated)
//     Step 2: Advance `globalTok = advanceEpoch(globalTok)` (SC atomic)
//   - Caller slow-path probe:
//     Step 1: Read `t0 = load(globalTok)` BEFORE inspecting DSO metadata
//     Step 2: Probe DSO table (`probedSafe = !unsafeVisible`)
//     Step 3: If `t0 != SATURATED`, cache `siteTok = t0` (if safe) or `t0+1` (if fenced)
//     (or skip caching when saturated).
//   - Caller fast-path check:
//     Read `s = load(siteTok)` and `t = load(globalTok)`; take fast path iff
//     `t != SATURATED && s == t`.
//
// Model bounds (scaled 4-byte epoch alphabet preserving exact odd/even/saturation):
//   - `UNINIT = 0`, active odd epochs `{1, 3}`, fenced `{2, 4}`, `SATURATED = 5`.
//   - Target-binding point for in-flight calls: a C call binds its target DSO
//     when it enters the C boundary (in-flight calls that entered before `dlopen`
//     completed target pre-load DSOs and are protected by the pre-load epoch;
//     post-load calls targeting a newly unsafe DSO MUST take the fenced path).
//   - Model 1 (concurrent single-site BFS): 2 concurrent callers + 1 loader
//     (2 unsafe loads reaching saturation).
//   - Model 2 (two-site per-site isolation): `SiteUnsafe` (becomes unsafe after
//     dlopen 1) + unrelated `SiteSafe` (remains safe in the same process), proving
//     that after dlopen 1 `SiteUnsafe` fences while `SiteSafe` keeps using the
//     zero-setjmp fast path, and after saturation BOTH fence!
//
// Verified properties (separating correctness from steady-state performance):
//  1. Safety (Correctness): Every call initiated AFTER `dlopen` has completed
//     (loadDone == true) to an unsafe target MUST take the FENCED path (NEVER fast).
//  2. Steady-State Fast Path (Performance, tested separately): When NO unsafe DSO
//     loads, after 1 probe every subsequent call takes the fast path (0 fences).
//
// Negative mutants (Criterion #2):
//   - Mutant 1: Probe reads `globalTok` AFTER inspecting DSO table -> poisons new
//     epoch with stale pre-dlopen safe classification -> Safety violated!
//   - Mutant 2: Loader bumps `globalTok` BEFORE publishing `unsafeVisible` ->
//     concurrent probe caches safe under the new epoch -> Safety violated!
//   - Mutant 3: Naive wraparound (`3 + 2 -> 1` instead of `SATURATED`) -> stale
//     epoch-1 safe site falsely hits fast path after wrap -> Safety violated!
package lower_test

import (
	"fmt"
	"strings"
	"testing"
)

const (
	cfUninit    uint8 = 0
	cfEpoch1    uint8 = 1
	cfMaxActive uint8 = 3 // scaled representation of 0xFFFF_FFFD
	cfSaturated uint8 = 5 // scaled representation of 0xFFFF_FFFF
)

type cfMutant uint8

const (
	cfMutantNone cfMutant = iota
	cfMutantReadEpochAfterProbe
	cfMutantBumpBeforePublish
	cfMutantNaiveWraparound
)

func cfAdvanceEpoch(tok uint8, mut cfMutant) uint8 {
	if tok < cfMaxActive {
		return tok + 2
	}
	if mut == cfMutantNaiveWraparound {
		return cfEpoch1 // BUG: wraps around to 1, aliasing stale cached epoch-1 sites!
	}
	return cfSaturated
}

func cfTakeFastPath(site, tok uint8, mut cfMutant) bool {
	if mut != cfMutantNaiveWraparound && tok == cfSaturated {
		return false
	}
	return site == tok
}

type callerPC uint8

const (
	cIdle callerPC = iota
	cReadTokBeforeProbe
	cProbed
	cFastCheckLoadedSite
	cDoneFast
	cDoneFenced
)

type loaderPC uint8

const (
	lIdle loaderPC = iota
	lPublishedOrBumped
	lDone1
	lDone2 // second unsafe load triggers saturation (or naive wraparound!)
)

type cfState struct {
	globalTok     uint8
	siteTok       uint8
	unsafeVisible bool
	load1Done     bool
	load2Done     bool

	// Caller 0: runs concurrently with loader (starts before or during dlopen)
	c0PC               callerPC
	c0SavedTok         uint8
	c0ProbedSafe       bool
	c0PostLoad         bool // true if C0's call started AFTER unsafe load1Done
	c0StartedSaturated bool // true if globalTok was already SATURATED when C0 began

	// Caller 1: strictly post-load caller (invoked only after load1Done or load2Done)
	c1PC               callerPC
	c1SavedTok         uint8
	c1PostLoad         bool
	c1StartedSaturated bool

	loaderPC loaderPC
}

func (s cfState) checkSafety() string {
	// Safety invariant 1: ANY call started AFTER an unsafe load completed MUST NOT
	// execute on the safe fast path!
	if s.c0PostLoad && s.c0PC == cDoneFast {
		return fmt.Sprintf("Safety violation: post-load Caller 0 took SAFE fast path (siteTok=%d, globalTok=%d, unsafeVisible=%v)",
			s.siteTok, s.globalTok, s.unsafeVisible)
	}
	if s.c1PostLoad && s.c1PC == cDoneFast {
		return fmt.Sprintf("Safety violation: post-load Caller 1 took SAFE fast path (siteTok=%d, globalTok=%d, unsafeVisible=%v)",
			s.siteTok, s.globalTok, s.unsafeVisible)
	}
	// Safety invariant 2: ANY call initiated under SATURATED epoch MUST execute
	// fenced (NEVER fast path, even if the target itself appears safe)!
	if s.c0StartedSaturated && s.c0PC == cDoneFast {
		return fmt.Sprintf("Safety violation: saturated Caller 0 took SAFE fast path (siteTok=%d, globalTok=%d)", s.siteTok, s.globalTok)
	}
	if s.c1StartedSaturated && s.c1PC == cDoneFast {
		return fmt.Sprintf("Safety violation: saturated Caller 1 took SAFE fast path (siteTok=%d, globalTok=%d)", s.siteTok, s.globalTok)
	}
	return ""
}

type cfEdge struct {
	label string
	next  cfState
}

func cfNextStates(s cfState, mut cfMutant) []cfEdge {
	var out []cfEdge
	add := func(l string, ns cfState) { out = append(out, cfEdge{l, ns}) }

	// --- Loader transitions (1st unsafe load -> epoch 3; 2nd unsafe load -> SATURATED or wrap!) ---
	switch s.loaderPC {
	case lIdle:
		if mut == cfMutantBumpBeforePublish {
			// BUG: bumps globalTok BEFORE setting unsafeVisible!
			ns := s
			ns.globalTok = cfAdvanceEpoch(ns.globalTok, mut)
			ns.loaderPC = lPublishedOrBumped
			add("Loader:mutantBumpEpochBeforePublish", ns)
		} else {
			// Reference: publish DSO table update FIRST!
			ns := s
			ns.unsafeVisible = true
			ns.loaderPC = lPublishedOrBumped
			add("Loader:publishUnsafeDSO", ns)
		}
	case lPublishedOrBumped:
		if mut == cfMutantBumpBeforePublish {
			ns := s
			ns.unsafeVisible = true
			ns.load1Done = true
			ns.loaderPC = lDone1
			add("Loader:mutantPublishDSOLate->load1Done", ns)
		} else {
			ns := s
			ns.globalTok = cfAdvanceEpoch(ns.globalTok, mut)
			ns.load1Done = true
			ns.loaderPC = lDone1
			add("Loader:bumpEpoch->load1Done", ns)
		}
	case lDone1:
		// Second unsafe load pushes epoch from 3 -> SATURATED (or wraps 3 -> 1 in Mutant 3!).
		ns := s
		ns.globalTok = cfAdvanceEpoch(ns.globalTok, mut)
		ns.load2Done = true
		ns.loaderPC = lDone2
		add(fmt.Sprintf("Loader:secondUnsafeLoad(tok->%d)", ns.globalTok), ns)
	}

	// --- Caller 0 transitions (probes / caches siteTok concurrently with loader) ---
	switch s.c0PC {
	case cIdle:
		post := s.load1Done
		sat := s.globalTok == cfSaturated
		// Attempt fast-path check first if siteTok != UNINIT
		if s.siteTok != cfUninit {
			ns := s
			ns.c0SavedTok = s.siteTok
			ns.c0PostLoad = post
			ns.c0StartedSaturated = sat
			ns.c0PC = cFastCheckLoadedSite
			add("C0:fastLoadSiteTok", ns)
		}
		// Or enter slow-path probe (when siteTok == 0 or stale):
		if mut == cfMutantReadEpochAfterProbe {
			// BUG: probes DSO metadata BEFORE reading globalTok!
			ns := s
			ns.c0ProbedSafe = !s.unsafeVisible
			ns.c0PostLoad = post
			ns.c0StartedSaturated = sat
			ns.c0PC = cProbed
			add("C0:mutantProbeBeforeReadEpoch", ns)
		} else {
			// Reference: read globalTok BEFORE inspecting DSO metadata!
			ns := s
			ns.c0SavedTok = s.globalTok
			ns.c0PostLoad = post
			ns.c0StartedSaturated = sat
			ns.c0PC = cReadTokBeforeProbe
			add("C0:probeReadEpochFirst", ns)
		}

	case cFastCheckLoadedSite:
		t := s.globalTok
		if cfTakeFastPath(s.c0SavedTok, t, mut) {
			ns := s
			ns.c0PC = cDoneFast
			add("C0:fastPathMatch->DirectCall", ns)
		} else {
			// Stale or fenced: re-probe (or call fenced directly if site == tok+1 or saturated).
			if (s.c0SavedTok == t+1 && t != cfSaturated) || t == cfSaturated {
				ns := s
				ns.c0PC = cDoneFenced
				add("C0:cachedFencedOrSaturated->ColdFenceCall", ns)
			} else {
				ns := s
				ns.c0SavedTok = t
				ns.c0PC = cReadTokBeforeProbe
				add("C0:staleSite->Reprobe", ns)
			}
		}

	case cReadTokBeforeProbe:
		ns := s
		ns.c0ProbedSafe = !s.unsafeVisible
		ns.c0PC = cProbed
		add("C0:inspectDSOTable", ns)

	case cProbed:
		tokToCache := s.c0SavedTok
		if mut == cfMutantReadEpochAfterProbe {
			// BUG: reads globalTok AFTER probing!
			tokToCache = s.globalTok
		}
		ns := s
		if tokToCache != cfSaturated {
			if s.c0ProbedSafe {
				ns.siteTok = tokToCache
			} else {
				ns.siteTok = tokToCache + 1
			}
		}
		// Once SATURATED is observed, NEVER execute the direct fast path — even if
		// the target DSO itself probed safe!
		if tokToCache != cfSaturated && s.c0ProbedSafe {
			ns.c0PC = cDoneFast
			add(fmt.Sprintf("C0:publishSafe(site=%d)->DirectCall", ns.siteTok), ns)
		} else {
			ns.c0PC = cDoneFenced
			add(fmt.Sprintf("C0:publishFencedOrSaturated(site=%d,tok=%d)->ColdFenceCall", ns.siteTok, tokToCache), ns)
		}
	}

	// --- Caller 1 transitions (runs STRICTLY after load1Done or load2Done) ---
	switch s.c1PC {
	case cIdle:
		if s.load1Done {
			ns := s
			ns.c1PostLoad = true
			ns.c1StartedSaturated = s.globalTok == cfSaturated
			ns.c1SavedTok = s.siteTok
			ns.c1PC = cFastCheckLoadedSite
			add("C1:postLoadStartReadSite", ns)
		}
	case cFastCheckLoadedSite:
		t := s.globalTok
		if cfTakeFastPath(s.c1SavedTok, t, mut) {
			ns := s
			ns.c1PC = cDoneFast
			add("C1:postLoadFastMatch->DirectCall", ns)
		} else {
			ns := s
			ns.c1PC = cDoneFenced
			add("C1:postLoadMissOrFenced->ColdFenceCall", ns)
		}
	}

	return out
}

func exploreCFenceModel(mut cfMutant) (states int, viol string, trace []string) {
	init := cfState{globalTok: cfEpoch1, siteTok: cfUninit}
	type pinfo struct {
		prev  cfState
		label string
		has   bool
	}
	visited := map[cfState]pinfo{init: {}}
	queue := []cfState{init}

	traceOf := func(st cfState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if v := cur.checkSafety(); v != "" {
			return len(visited), v, traceOf(cur)
		}
		for _, e := range cfNextStates(cur, mut) {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	return len(visited), "", nil
}

// TestFormalModelGroup5_CFenceEpochAndConcurrentLoad verifies CFence epoch
// safety across concurrent probing, dlopen, and 4-byte saturation, separately
// checks steady-state fast-path performance, and confirms all 3 mutants fail.
func TestFormalModelGroup5_CFenceEpochAndConcurrentLoad(t *testing.T) {
	n, viol, tr := exploreCFenceModel(cfMutantNone)
	if viol != "" {
		t.Fatalf("reference CFence protocol violated safety (%d states): %s\ntrace: %s",
			n, viol, strings.Join(tr, " -> "))
	}
	t.Logf("Group 5 CFence Epoch model PASSED: %d reachable states, 0 post-load fast-path escapes", n)

	// Two-site per-call-site isolation & saturation contract:
	// Explicitly distinguishes `(cacheHit bool, execMode)` (`cfExecDirect` vs
	// `cfExecFenced`) instead of conflating a cache miss with a fenced call:
	//   - SiteUnsafe targets a library that becomes unsafe on dlopen 1 (epoch 1 -> 3).
	//   - SiteSafe targets an unrelated safe library in the SAME process.
	//   - After dlopen 1 (tok = 3, NOT saturated):
	//       * SiteUnsafe misses once, caches 4 (fenced), executes `cfExecFenced`,
	//         and subsequent calls hit cached fenced `(true, cfExecFenced)`.
	//       * Unrelated SiteSafe misses once, caches 3 (safe), executes `cfExecDirect`,
	//         and subsequent calls hit the zero-setjmp fast path `(true, cfExecDirect)`.
	//   - After saturation (tok = SATURATED = 5):
	//       * BOTH SiteUnsafe AND unrelated SiteSafe execute `cfExecFenced`
	//         (NEVER `cfExecDirect` even though SiteSafe's target is safe!).
	t.Run("TwoSiteIsolationAndSaturation", func(t *testing.T) {
		type cfExecMode uint8
		const (
			cfExecDirect cfExecMode = iota
			cfExecFenced
		)

		tok := cfEpoch1
		siteSafe := cfUninit
		siteUnsafe := cfUninit

		callSite := func(site *uint8, isTargetSafe bool) (cacheHit bool, mode cfExecMode) {
			if cfTakeFastPath(*site, tok, cfMutantNone) {
				return true, cfExecDirect
			}
			if tok != cfSaturated && *site == tok+1 {
				return true, cfExecFenced
			}
			// Slow probe: read epoch FIRST, then inspect DSO metadata.
			t0 := tok
			if t0 == cfSaturated {
				// Saturated epoch: NEVER cache and NEVER execute direct!
				return false, cfExecFenced
			}
			if isTargetSafe {
				*site = t0
				return false, cfExecDirect
			}
			*site = t0 + 1
			return false, cfExecFenced
		}

		// Epoch 1 (before unsafe dlopen): 1st call misses & executes direct; 2nd call hits direct!
		if hit, mode := callSite(&siteSafe, true); hit || mode != cfExecDirect {
			t.Fatalf("epoch 1 SiteSafe 1st call = (%v,%v), want (false, direct)", hit, mode)
		}
		if hit, mode := callSite(&siteUnsafe, true); hit || mode != cfExecDirect {
			t.Fatalf("epoch 1 SiteUnsafe 1st call = (%v,%v), want (false, direct)", hit, mode)
		}
		if hit, mode := callSite(&siteSafe, true); !hit || mode != cfExecDirect {
			t.Fatalf("epoch 1 SiteSafe 2nd call = (%v,%v), want (true, direct)", hit, mode)
		}
		if hit, mode := callSite(&siteUnsafe, true); !hit || mode != cfExecDirect {
			t.Fatalf("epoch 1 SiteUnsafe 2nd call = (%v,%v), want (true, direct)", hit, mode)
		}

		// Unsafe dlopen #1: publish unsafe metadata for SiteUnsafe, then advance tok 1 -> 3.
		tok = cfAdvanceEpoch(tok, cfMutantNone) // 3
		if tok != cfMaxActive {
			t.Fatalf("expected tok=%d after first unsafe dlopen, got %d", cfMaxActive, tok)
		}
		// SiteUnsafe misses on stale site=1, probes unsafe -> caches 4, executes FENCED!
		if hit, mode := callSite(&siteUnsafe, false); hit || mode != cfExecFenced {
			t.Fatalf("dlopen#1 SiteUnsafe 1st call = (%v,%v), want (false, fenced)", hit, mode)
		}
		if siteUnsafe != tok+1 {
			t.Fatalf("SiteUnsafe cached %d, want fenced token %d", siteUnsafe, tok+1)
		}
		// Repeated SiteUnsafe calls hit cached fenced token (true, fenced).
		if hit, mode := callSite(&siteUnsafe, false); !hit || mode != cfExecFenced {
			t.Fatalf("dlopen#1 SiteUnsafe 2nd call = (%v,%v), want (true, fenced)", hit, mode)
		}
		// Unrelated SiteSafe misses on stale site=1, re-probes safe -> caches 3, executes DIRECT,
		// and subsequent calls hit the zero-setjmp direct fast path (true, direct)!
		if hit, mode := callSite(&siteSafe, true); hit || mode != cfExecDirect {
			t.Fatalf("dlopen#1 unrelated SiteSafe 1st call = (%v,%v), want (false, direct)", hit, mode)
		}
		if siteSafe != tok {
			t.Fatalf("unrelated SiteSafe cached %d, want safe token %d", siteSafe, tok)
		}
		if hit, mode := callSite(&siteSafe, true); !hit || mode != cfExecDirect {
			t.Fatalf("dlopen#1 unrelated SiteSafe 2nd call = (%v,%v), want (true, direct)", hit, mode)
		}

		// Unsafe dlopen #2 reaches SATURATED (5): BOTH SiteUnsafe AND SiteSafe MUST execute FENCED!
		tok = cfAdvanceEpoch(tok, cfMutantNone) // cfSaturated = 5
		if tok != cfSaturated {
			t.Fatalf("expected SATURATED=%d, got %d", cfSaturated, tok)
		}
		if hit, mode := callSite(&siteUnsafe, false); hit || mode != cfExecFenced {
			t.Fatalf("saturated SiteUnsafe = (%v,%v), want (false, fenced)", hit, mode)
		}
		if hit, mode := callSite(&siteSafe, true); hit || mode != cfExecFenced {
			t.Fatalf("saturated SiteSafe (even though safe target!) = (%v,%v), want (false, fenced)", hit, mode)
		}
		if cfTakeFastPath(siteSafe, tok, cfMutantNone) || cfTakeFastPath(cfSaturated, tok, cfMutantNone) {
			t.Fatal("SATURATED epoch must reject fast path for EVERY site token value")
		}
	})

	for _, tc := range []struct {
		name string
		mut  cfMutant
	}{
		{"Mutant1_ReadEpochAfterProbe", cfMutantReadEpochAfterProbe},
		{"Mutant2_BumpEpochBeforePublishDSO", cfMutantBumpBeforePublish},
		{"Mutant3_Naive4ByteWraparound", cfMutantNaiveWraparound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mn, mviol, mtr := exploreCFenceModel(tc.mut)
			if mviol == "" {
				t.Fatalf("mutant %s unexpectedly passed safety (%d states)", tc.name, mn)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample (%d steps): %s",
				tc.name, mviol, len(mtr), strings.Join(mtr, " -> "))
		})
	}
}
