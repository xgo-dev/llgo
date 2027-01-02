package rtcontract

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// TargetFamily classifies the runtime execution substrate of a target.Spec.
type TargetFamily uint8

const (
	TargetFamilyHosted   TargetFamily = iota // Native hosted OS (Linux, Darwin, Windows, etc.)
	TargetFamilyWasm                         // WebAssembly (wasip1/wasm, js/wasm)
	TargetFamilyEmbedded                     // Bare-metal embedded MCUs (GOOS=none, baremetal, Cortex-M, RISC-V, ESP32, AVR)
)

func (f TargetFamily) String() string {
	switch f {
	case TargetFamilyHosted:
		return "hosted"
	case TargetFamilyWasm:
		return "wasm"
	case TargetFamilyEmbedded:
		return "embedded"
	default:
		return fmt.Sprintf("TargetFamily(%d)", uint8(f))
	}
}

// TargetFamilyFor classifies spec into its runtime substrate family.
// A nil spec defaults to TargetFamilyHosted.
func TargetFamilyFor(spec *target.Spec) TargetFamily {
	if spec == nil {
		return TargetFamilyHosted
	}
	if spec.IsBareMetal() {
		return TargetFamilyEmbedded
	}
	if spec.IsWasm() {
		return TargetFamilyWasm
	}
	return TargetFamilyHosted
}

// SchedMode selects the runtime goroutine scheduler model.
type SchedMode uint8

const (
	SchedMultiM      SchedMode = iota // Multi-M stackless scheduler (hosted native; sched.go + sched_maxp_multi.go)
	SchedCooperative                  // Cooperative stackless scheduler (Wasm, embedded cooperative; sched.go)
	SchedNone                         // Minimal single-goroutine bare-metal substrate (sched_baremetal.go; no coro split)
)

func (m SchedMode) String() string {
	switch m {
	case SchedMultiM:
		return "stackless"
	case SchedCooperative:
		return "cooperative"
	case SchedNone:
		return "none"
	default:
		return fmt.Sprintf("SchedMode(%d)", uint8(m))
	}
}

// NeedsCoroSplit reports whether compiler lowering must run stackless
// coroutine splitting for m.
func (m SchedMode) NeedsCoroSplit() bool {
	return m != SchedNone
}

// OverlayTag returns the runtime overlay build tag corresponding to m.
func (m SchedMode) OverlayTag() string {
	switch m {
	case SchedMultiM:
		return "sched_m"
	case SchedCooperative:
		return "sched_coop"
	case SchedNone:
		return "sched_none"
	default:
		return ""
	}
}

// RuntimeCapability is the single-authority contract derived from a target
// family, GC profile, and scheduler mode. Both compiler lowering (GC caps and
// coroutine splitting) and runtime overlay tag evaluation consume this struct
// directly so compiler codegen and runtime source selection can never drift.
type RuntimeCapability struct {
	Family           TargetFamily
	GCProfile        gc.Profile
	GCName           string        // Canonical GC profile name: "precise", "linear", "tiny", "nogc"
	GCCaps           gc.GCModeCaps // Authoritative lowering capability bits
	SchedMode        SchedMode     // Authoritative scheduler model
	SchedName        string        // Canonical scheduler name: "stackless", "cooperative", "none"
	NeedsCoroSplit   bool          // True when stackless coroutine splitting is required
	OverlayNoGC      bool          // Drives runtime overlay tag "gc_nogc" (alloc_bump.go vs gc_mark.go)
	OverlaySchedNone bool          // Drives runtime overlay tag "sched_none" (sched_baremetal.go vs sched.go)
	OverlaySchedTag  string        // "sched_none" | "sched_coop" | "sched_m"
}

func targetLabel(spec *target.Spec) string {
	if spec == nil {
		return "hosted"
	}
	if name := strings.TrimSpace(spec.Name); name != "" {
		return name
	}
	if spec.GOOS != "" || spec.GOARCH != "" {
		return spec.GOOS + "/" + spec.GOARCH
	}
	if triple := strings.TrimSpace(spec.Triple); triple != "" {
		return triple
	}
	return TargetFamilyFor(spec).String()
}

func parseRawGCProfile(raw string) (gc.Profile, string, bool, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	switch name {
	case "":
		return gc.ProfilePrecise, "", false, nil
	case "precise":
		return gc.ProfilePrecise, "precise", true, nil
	case "linear":
		return gc.ProfileLinear, "linear", true, nil
	case "tiny", "compact", "conservative":
		return gc.ProfileTiny, "tiny", true, nil
	case "nogc", "none", "bump", "leaking":
		return gc.ProfileNoGC, "nogc", true, nil
	case "bdwgc", "arena":
		return gc.ProfilePrecise, "", false, fmt.Errorf("GC profile %q is not yet implemented by the runtime (supported: precise, linear, tiny, nogc)", name)
	default:
		return gc.ProfilePrecise, "", false, fmt.Errorf("unsupported GC profile %q", name)
	}
}

type parsedSchedKind uint8

const (
	schedUnspecified parsedSchedKind = iota
	schedStackless
	schedNone
)

func parseRawSchedKind(raw string) (parsedSchedKind, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	switch name {
	case "":
		return schedUnspecified, nil
	case "stackless", "cooperative", "tasks", "cores":
		return schedStackless, nil
	case "none", "single":
		return schedNone, nil
	case "stackful", "pthread":
		return schedUnspecified, fmt.Errorf("coroutine mode %q is not yet implemented by the runtime (supported: stackless, none)", name)
	default:
		return schedUnspecified, fmt.Errorf("unsupported coro mode %q", name)
	}
}

// ValidateRuntimeModeSyntax validates GC profile and scheduler/coro strings
// when no concrete target.Spec is available yet (rejecting unknown or
// universally unimplemented modes such as bdwgc, arena, stackful, and pthread).
func ValidateRuntimeModeSyntax(explicitGC, explicitSched string) error {
	if _, _, _, err := parseRawGCProfile(explicitGC); err != nil {
		return err
	}
	if _, err := parseRawSchedKind(explicitSched); err != nil {
		return err
	}
	return nil
}

func validateGCForFamily(family TargetFamily, spec *target.Spec, prof gc.Profile, gcName string) error {
	switch family {
	case TargetFamilyHosted:
		switch prof {
		case gc.ProfilePrecise:
			return nil
		case gc.ProfileNoGC:
			return fmt.Errorf("GC profile %q is not supported on hosted target %s (bump/nogc allocator is only implemented for embedded targets; supported: precise)", gcName, targetLabel(spec))
		default:
			return fmt.Errorf("GC profile %q is not supported on hosted target %s (concurrent native GC requires write barriers; supported: precise)", gcName, targetLabel(spec))
		}
	case TargetFamilyWasm:
		switch prof {
		case gc.ProfilePrecise, gc.ProfileLinear, gc.ProfileTiny:
			return nil
		default:
			return fmt.Errorf("GC profile %q is not supported on wasm target %s (bump/nogc allocator is only implemented for embedded targets; supported: precise, linear, tiny)", gcName, targetLabel(spec))
		}
	case TargetFamilyEmbedded:
		switch prof {
		case gc.ProfileNoGC, gc.ProfileTiny, gc.ProfilePrecise:
			return nil
		default:
			return fmt.Errorf("GC profile %q is not supported on embedded target %s (supported: nogc, tiny, precise)", gcName, targetLabel(spec))
		}
	default:
		return fmt.Errorf("unsupported target family %v", family)
	}
}

// ResolveGCProfile resolves and validates the GC profile for spec (with
// explicitGC taking precedence over spec.GC and target-family defaults).
func ResolveGCProfile(spec *target.Spec, explicitGC string) (gc.Profile, string, error) {
	rawGC := strings.TrimSpace(explicitGC)
	if rawGC == "" && spec != nil {
		rawGC = strings.TrimSpace(spec.GC)
	}
	prof, gcName, hasExplicit, err := parseRawGCProfile(rawGC)
	if err != nil {
		return gc.ProfilePrecise, "", err
	}
	family := TargetFamilyFor(spec)
	if !hasExplicit {
		switch family {
		case TargetFamilyEmbedded:
			return gc.ProfileNoGC, "nogc", nil
		case TargetFamilyWasm:
			return gc.ProfileLinear, "linear", nil
		default:
			return gc.ProfilePrecise, "precise", nil
		}
	}
	if spec != nil && !spec.IsEmpty() {
		if err := validateGCForFamily(family, spec, prof, gcName); err != nil {
			return gc.ProfilePrecise, "", err
		}
	}
	return prof, gcName, nil
}

// ResolveSchedMode resolves and validates the scheduler mode for spec (with
// explicitSched taking precedence over spec.Scheduler and target-family defaults).
func ResolveSchedMode(spec *target.Spec, explicitSched string) (SchedMode, error) {
	rawSched := strings.TrimSpace(explicitSched)
	if rawSched == "" && spec != nil {
		rawSched = strings.TrimSpace(spec.Scheduler)
	}
	kind, err := parseRawSchedKind(rawSched)
	if err != nil {
		return SchedMultiM, err
	}
	if spec == nil || spec.IsEmpty() {
		if kind == schedNone {
			return SchedNone, nil
		}
		return SchedMultiM, nil
	}
	family := TargetFamilyFor(spec)
	switch family {
	case TargetFamilyHosted:
		if kind == schedNone {
			return SchedMultiM, fmt.Errorf("scheduler mode %q is not supported on hosted target %s (sched_none is only implemented for embedded targets; supported: stackless, cooperative)", strings.ToLower(rawSched), targetLabel(spec))
		}
		return SchedMultiM, nil
	case TargetFamilyWasm:
		if kind == schedNone {
			return SchedCooperative, fmt.Errorf("scheduler mode %q is not supported on wasm target %s (sched_none is only implemented for embedded targets; supported: stackless, cooperative)", strings.ToLower(rawSched), targetLabel(spec))
		}
		return SchedCooperative, nil
	case TargetFamilyEmbedded:
		switch kind {
		case schedNone:
			return SchedNone, nil
		case schedStackless:
			return SchedCooperative, nil
		default:
			// Bare-metal targets with an explicit tracing GC (such as k210 or
			// riscv64) and an omitted scheduler default to cooperative; targets
			// with nogc/omitted GC default to sched_none.
			if gcProf, _, gcErr := ResolveGCProfile(spec, ""); gcErr == nil && gcProf != gc.ProfileNoGC {
				return SchedCooperative, nil
			}
			return SchedNone, nil
		}
	default:
		return SchedMultiM, fmt.Errorf("unsupported target family %v", family)
	}
}

// ResolveRuntimeCapability resolves and validates the joint
// (target family, GC profile, scheduler mode) capability contract.
//
// Precedence: explicitGC/explicitSched override spec.GC/spec.Scheduler, which
// override target-family defaults. Any unsupported or mismatched combination
// returns an explicit configuration error rather than silently diverging
// between lowering and the runtime overlay.
func ResolveRuntimeCapability(spec *target.Spec, explicitGC, explicitSched string) (RuntimeCapability, error) {
	family := TargetFamilyFor(spec)

	rawGC := strings.TrimSpace(explicitGC)
	if rawGC == "" && spec != nil {
		rawGC = strings.TrimSpace(spec.GC)
	}
	gcProf, gcName, hasGC, err := parseRawGCProfile(rawGC)
	if err != nil {
		return RuntimeCapability{}, err
	}
	if !hasGC {
		switch family {
		case TargetFamilyEmbedded:
			gcProf, gcName = gc.ProfileNoGC, "nogc"
		case TargetFamilyWasm:
			gcProf, gcName = gc.ProfileLinear, "linear"
		default:
			gcProf, gcName = gc.ProfilePrecise, "precise"
		}
	}
	if err := validateGCForFamily(family, spec, gcProf, gcName); err != nil {
		return RuntimeCapability{}, err
	}

	rawSched := strings.TrimSpace(explicitSched)
	if rawSched == "" && spec != nil {
		rawSched = strings.TrimSpace(spec.Scheduler)
	}
	schedKind, err := parseRawSchedKind(rawSched)
	if err != nil {
		return RuntimeCapability{}, err
	}

	var schedMode SchedMode
	switch family {
	case TargetFamilyHosted:
		if schedKind == schedNone {
			return RuntimeCapability{}, fmt.Errorf("scheduler mode %q is not supported on hosted target %s (sched_none is only implemented for embedded targets; supported: stackless, cooperative)", strings.ToLower(rawSched), targetLabel(spec))
		}
		schedMode = SchedMultiM
	case TargetFamilyWasm:
		if schedKind == schedNone {
			return RuntimeCapability{}, fmt.Errorf("scheduler mode %q is not supported on wasm target %s (sched_none is only implemented for embedded targets; supported: stackless, cooperative)", strings.ToLower(rawSched), targetLabel(spec))
		}
		schedMode = SchedCooperative
	case TargetFamilyEmbedded:
		switch schedKind {
		case schedNone:
			schedMode = SchedNone
		case schedStackless:
			schedMode = SchedCooperative
		default:
			if gcProf == gc.ProfileNoGC {
				schedMode = SchedNone
			} else {
				schedMode = SchedCooperative
			}
		}
	default:
		return RuntimeCapability{}, fmt.Errorf("unsupported target family %v", family)
	}

	if family == TargetFamilyEmbedded && gcProf != gc.ProfileNoGC && schedMode == SchedNone {
		return RuntimeCapability{}, fmt.Errorf(
			"GC profile %q cannot be combined with scheduler mode %q on embedded target %s (tracing GC requires cooperative/stackless scheduler; use -scheduler=cooperative or -gc=nogc)",
			gcName, schedMode.String(), targetLabel(spec),
		)
	}

	return RuntimeCapability{
		Family:           family,
		GCProfile:        gcProf,
		GCName:           gcName,
		GCCaps:           gcProf.Caps(),
		SchedMode:        schedMode,
		SchedName:        schedMode.String(),
		NeedsCoroSplit:   schedMode.NeedsCoroSplit(),
		OverlayNoGC:      gcProf == gc.ProfileNoGC,
		OverlaySchedNone: schedMode == SchedNone,
		OverlaySchedTag:  schedMode.OverlayTag(),
	}, nil
}
