package rtcontract

import (
	"fmt"
	"regexp"
	"strings"
)

// LowerBoundKind identifies a critical semantic barrier that LLVM optimization
// (-O2/-O3) must never eliminate from lowered IR.
type LowerBoundKind uint8

const (
	LowerBoundCustom LowerBoundKind = iota
	// LowerBoundPreemptPoll requires a cooperative preemption safepoint poll
	// (e.g. preemptPoll / preemptCheck call or rtPreemptFlag atomic poll).
	LowerBoundPreemptPoll
	// LowerBoundAtomicOrdering requires surviving LLVM atomic memory ordering
	// (fence seq_cst/acq_rel, atomic load/store/rmw/cmpxchg with seq_cst,
	// acq_rel, acquire, or release).
	LowerBoundAtomicOrdering
	// LowerBoundCFence requires an asymmetric C-call fence ($cfence wrapper
	// or __llgo_cfence_safe_token seq_cst load) when C callbacks exist.
	LowerBoundCFence
	// LowerBoundWriteBarrier requires a surviving GC write-barrier call
	// (gcWriteBarrier / gcWriteBarrierPtr / gcWriteBarrierRange / gcWriteBarrierCheck).
	LowerBoundWriteBarrier
	// LowerBoundParkTransition requires a surviving blocking/parking state
	// transition (rtParkCurrent* / rtPark*Direct / rtMainWaitFlag / gopark* /
	// rtPublishLeafFrame / chan*ParkSlow / chansend / chanrecv / rtSemaAcquire /
	// SemacquireMutex / lockSlow / osFutexWait).
	LowerBoundParkTransition
)

func (k LowerBoundKind) String() string {
	switch k {
	case LowerBoundPreemptPoll:
		return "PreemptPoll"
	case LowerBoundAtomicOrdering:
		return "AtomicOrdering"
	case LowerBoundCFence:
		return "CFence"
	case LowerBoundWriteBarrier:
		return "WriteBarrier"
	case LowerBoundParkTransition:
		return "ParkTransition"
	default:
		return "Custom"
	}
}

// IRLowerBoundSpec defines a bidirectional post-O2 LLVM IR contract for one
// function: mandatory lower-bound barriers that must survive LLVM optimization,
// plus optional forbidden upper-bound patterns that must remain absent.
type IRLowerBoundSpec struct {
	ID             string
	FuncSym        string
	Kind           LowerBoundKind
	RequireAny     []string // At least MinMatches occurrences across these substrings (in addition to Kind defaults when non-empty).
	RequireAll     []string // Every substring must appear at least once in the function body.
	ForbidPatterns []string // Upper-bound counterpart: none of these substrings may appear in the function body.
	MinMatches     int      // Minimum barrier matches required (<= 0 defaults to 1).
}

// LowerBoundViolation describes a single failed lower-bound or upper-bound IR check.
type LowerBoundViolation struct {
	ID      string
	FuncSym string
	Kind    LowerBoundKind
	Detail  string
}

func (v LowerBoundViolation) Error() string {
	return fmt.Sprintf("[%s] %s (%s): %s", v.ID, v.FuncSym, v.Kind, v.Detail)
}

var (
	reIRPreemptPoll = regexp.MustCompile(
		`(?:call|invoke)[^\n]*(?:preemptPoll|preemptCheck)|@"?runtime\.rtPreemptFlag"?`,
	)
	reIRAtomicOrdering = regexp.MustCompile(
		`\bfence\s+(?:syncscope\([^)]*\)\s+)?(?:seq_cst|acq_rel|acquire|release)\b|` +
			`\b(?:load\s+atomic|store\s+atomic|cmpxchg|atomicrmw)\b[^\n]*\b(?:seq_cst|acq_rel|acquire|release)\b`,
	)
	reIRCFence = regexp.MustCompile(
		`\$cfence\b|@"?__llgo_cfence_safe_token"?`,
	)
	reIRWriteBarrier = regexp.MustCompile(
		`(?:call|invoke)[^\n]*(?:gcWriteBarrier(?:Ptr|Range|Check)?|rtGCWriteBarrier(?:Range)?)`,
	)
	reIRParkTransition = regexp.MustCompile(
		`(?:call|invoke)[^\n]*(?:rtPark(?:Current(?:Poll|Forever|Yield)?|WaitFlagDirect|PollDirect|YieldDirect)|rtMainWaitFlag|gopark\w*|rtPublishLeafFrame|chansendParkSlow|chanrecvParkSlow|rtGetLeafChan(?:Send|Recv(?:Go)?)ResumePC|chansend\b|chanrecv\w*|rtSemaAcquire|Semacquire\w*|lockSlow|osFutexWait|gcSTWPark)`,
	)
)

// ExtractIRFuncBody locates the LLVM IR definition for funcSym in moduleIR
// (matching both quoted @"funcSym"( and unquoted @funcSym() and returns its
// header line and full function text through the closing brace.
func ExtractIRFuncBody(moduleIR, funcSym string) (header, body string, ok bool) {
	if moduleIR == "" || funcSym == "" {
		return "", "", false
	}
	quoted := `@"` + funcSym + `"(`
	bare := `@` + funcSym + `(`

	offset := 0
	for offset < len(moduleIR) {
		nl := strings.IndexByte(moduleIR[offset:], '\n')
		var line string
		var nextOff int
		if nl < 0 {
			line = moduleIR[offset:]
			nextOff = len(moduleIR)
		} else {
			line = moduleIR[offset : offset+nl]
			nextOff = offset + nl + 1
		}
		if strings.HasPrefix(line, "define ") && (strings.Contains(line, quoted) || strings.Contains(line, bare)) {
			start := offset
			end := nextOff
			for end < len(moduleIR) {
				enl := strings.IndexByte(moduleIR[end:], '\n')
				var eline string
				var enext int
				if enl < 0 {
					eline = moduleIR[end:]
					enext = len(moduleIR)
				} else {
					eline = moduleIR[end : end+enl]
					enext = end + enl + 1
				}
				if strings.TrimSpace(eline) == "}" {
					return line, moduleIR[start:enext], true
				}
				end = enext
			}
			return line, moduleIR[start:], true
		}
		offset = nextOff
	}
	return "", "", false
}

// AuditLLVMIRLowerBounds verifies every IRLowerBoundSpec against moduleIR and
// returns all violations in spec order. Missing functions fail closed.
func AuditLLVMIRLowerBounds(moduleIR string, specs []IRLowerBoundSpec) []LowerBoundViolation {
	var violations []LowerBoundViolation
	for _, sp := range specs {
		_, body, ok := ExtractIRFuncBody(moduleIR, sp.FuncSym)
		if !ok {
			violations = append(violations, LowerBoundViolation{
				ID:      sp.ID,
				FuncSym: sp.FuncSym,
				Kind:    sp.Kind,
				Detail:  "function definition missing from post-O2 LLVM IR module",
			})
			continue
		}
		minNeed := sp.MinMatches
		if minNeed <= 0 {
			minNeed = 1
		}

		// 1. Default kind-specific lower-bound barrier regex check.
		if re := kindBarrierRegex(sp.Kind); re != nil {
			hits := len(re.FindAllStringIndex(body, -1))
			if hits < minNeed {
				violations = append(violations, LowerBoundViolation{
					ID:      sp.ID,
					FuncSym: sp.FuncSym,
					Kind:    sp.Kind,
					Detail:  fmt.Sprintf("lower-bound %s barrier missing or eliminated (found %d, want >= %d)", sp.Kind, hits, minNeed),
				})
			}
		}

		// 2. Explicit RequireAny substring lower bound.
		if len(sp.RequireAny) > 0 {
			total := 0
			for _, pat := range sp.RequireAny {
				if pat != "" {
					total += strings.Count(body, pat)
				}
			}
			if total < minNeed {
				violations = append(violations, LowerBoundViolation{
					ID:      sp.ID,
					FuncSym: sp.FuncSym,
					Kind:    sp.Kind,
					Detail:  fmt.Sprintf("lower-bound RequireAny(%v) found %d, want >= %d", sp.RequireAny, total, minNeed),
				})
			}
		}

		// 3. Explicit RequireAll mandatory substrings.
		for _, pat := range sp.RequireAll {
			if pat != "" && !strings.Contains(body, pat) {
				violations = append(violations, LowerBoundViolation{
					ID:      sp.ID,
					FuncSym: sp.FuncSym,
					Kind:    sp.Kind,
					Detail:  fmt.Sprintf("mandatory post-O2 pattern %q eliminated from function body", pat),
				})
			}
		}

		// 4. Bidirectional upper-bound forbidden patterns.
		for _, forbid := range sp.ForbidPatterns {
			if forbid != "" && strings.Contains(body, forbid) {
				violations = append(violations, LowerBoundViolation{
					ID:      sp.ID,
					FuncSym: sp.FuncSym,
					Kind:    sp.Kind,
					Detail:  fmt.Sprintf("forbidden upper-bound pattern %q leaked into function body", forbid),
				})
			}
		}
	}
	return violations
}

func kindBarrierRegex(kind LowerBoundKind) *regexp.Regexp {
	switch kind {
	case LowerBoundPreemptPoll:
		return reIRPreemptPoll
	case LowerBoundAtomicOrdering:
		return reIRAtomicOrdering
	case LowerBoundCFence:
		return reIRCFence
	case LowerBoundWriteBarrier:
		return reIRWriteBarrier
	case LowerBoundParkTransition:
		return reIRParkTransition
	default:
		return nil
	}
}

// DefaultRuntimeLowerBoundSpecs returns the canonical post-O2 LLVM IR
// lower-bound barrier contracts for core runtime scheduler/STW/parking paths.
func DefaultRuntimeLowerBoundSpecs() []IRLowerBoundSpec {
	return []IRLowerBoundSpec{
		{
			ID:         "runtime_netpoll_release_dekker_fence",
			FuncSym:    "runtime.rtNetpollReleaseOwner",
			Kind:       LowerBoundAtomicOrdering,
			RequireAll: []string{"fence seq_cst"},
		},
		{
			ID:         "runtime_chansend_park_slow_transition",
			FuncSym:    "runtime.chansendParkSlow",
			Kind:       LowerBoundParkTransition,
			RequireAny: []string{"rtParkCurrent", "rtParkWaitFlagDirect", "rtMainWaitFlag", "rtGetLeafChanSendResumePC", "rtPublishLeafFrame", "gopark", "osFutexWait"},
		},
		{
			ID:         "runtime_chanrecv_park_slow_transition",
			FuncSym:    "runtime.chanrecvParkSlow",
			Kind:       LowerBoundParkTransition,
			RequireAny: []string{"rtParkCurrent", "rtParkWaitFlagDirect", "rtMainWaitFlag", "rtGetLeafChanRecvResumePC", "rtPublishLeafFrame", "gopark", "osFutexWait"},
		},
		{
			ID:         "runtime_sema_acquire_park_transition",
			FuncSym:    "runtime.rtSemaAcquire",
			Kind:       LowerBoundParkTransition,
			RequireAny: []string{"rtParkCurrent", "rtParkWaitFlagDirect", "rtMainWaitFlag", "rtPublishLeafFrame", "gopark", "osFutexWait"},
		},
		{
			ID:         "runtime_gc_stw_park_transition",
			FuncSym:    "runtime.gcSTWPark",
			Kind:       LowerBoundAtomicOrdering,
			RequireAny: []string{"osFutexWait", "atomic"},
		},
	}
}

// StripIRBarrierForTest mutates a single function's LLVM IR inside moduleIR by
// stripping all instructions matching kind (or downgrading strong atomic
// orderings to monotonic). Used by negative self-tests to verify the auditor
// catches barrier elimination.
func StripIRBarrierForTest(moduleIR, funcSym string, kind LowerBoundKind) string {
	_, body, ok := ExtractIRFuncBody(moduleIR, funcSym)
	if !ok {
		return moduleIR
	}
	re := kindBarrierRegex(kind)
	if re == nil {
		return moduleIR
	}
	lines := strings.Split(body, "\n")
	var out []string
	for i, line := range lines {
		if i == 0 || strings.TrimSpace(line) == "}" {
			out = append(out, line)
			continue
		}
		if kind == LowerBoundAtomicOrdering {
			if strings.Contains(line, "fence ") {
				continue
			}
			downgraded := strings.NewReplacer(
				"seq_cst", "monotonic",
				"acq_rel", "monotonic",
				"acquire", "monotonic",
				"release", "monotonic",
			).Replace(line)
			out = append(out, downgraded)
			continue
		}
		if re.MatchString(line) {
			continue
		}
		out = append(out, line)
	}
	return strings.Replace(moduleIR, body, strings.Join(out, "\n"), 1)
}
