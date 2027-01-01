// Package dsim provides the driver, live-object checksum oracle, and replay
// helpers for LLGo's deterministic GMP scheduler and concurrent GC simulator
// (-tags=llgo_dsim, LLGO_DSIM_SEED).
package dsim

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// EnvSeed is the environment variable selecting the deterministic simulation seed.
const EnvSeed = "LLGO_DSIM_SEED"

// EnvTraceSummary enables emitting a deterministic single-line summary on exit.
const EnvTraceSummary = "LLGO_DSIM_TRACE_SUMMARY"

// Config configures one deterministic simulation session.
type Config struct {
	Seed         uint64
	GCEvery      uint32
	PreemptEvery uint32
	MaxSteps     uint64
}

// Stats captures a deterministic snapshot of simulator, GC, and cframe counters.
type Stats struct {
	Seed              uint64
	TraceDigest       uint64
	Steps             uint64
	Switches          uint64
	ClockJumps        uint64
	GCInjected        uint64
	PreemptInjected   uint64
	SysmonTicks       uint64
	OracleChecks      uint64
	VirtualNs         uint64
	Events            uint64
	Violations        uint64
	ConcGCCycles      uint64
	ConcGCMarkedBytes uint64
	CFrameAllocs      uint64
	CFrameFrees       uint64
}

// Enabled reports whether the binary was built with LLGo and -tags=llgo_dsim.
func Enabled() bool {
	return rtDSimEnabled()
}

// SanitizerEnabled reports whether the binary was built with -race / -asan.
func SanitizerEnabled() bool {
	return rtIsSanitizerBuild()
}

// Start activates or resets the deterministic runtime simulator with cfg.
func Start(cfg Config) bool {
	return rtDSimStart(cfg.Seed, cfg.GCEvery, cfg.PreemptEvery, cfg.MaxSteps)
}

// Stop disables the deterministic runtime simulator and wakes all parked Ms.
func Stop() {
	rtDSimStop()
}

// Snapshot reads current simulator, concurrent GC, and cframe pool counters.
func Snapshot() Stats {
	var raw [12]uint64
	rtDSimReadStats(&raw)
	var concCycles, concMarked, cAllocs, cFrees uint64
	rtReadConcAndCFrame(&concCycles, &concMarked, &cAllocs, &cFrees)
	return Stats{
		Seed:              raw[0],
		TraceDigest:       raw[1],
		Steps:             raw[2],
		Switches:          raw[3],
		ClockJumps:        raw[4],
		GCInjected:        raw[5],
		PreemptInjected:   raw[6],
		SysmonTicks:       raw[7],
		OracleChecks:      raw[8],
		VirtualNs:         raw[9],
		Events:            raw[10],
		Violations:        raw[11],
		ConcGCCycles:      concCycles,
		ConcGCMarkedBytes: concMarked,
		CFrameAllocs:      cAllocs,
		CFrameFrees:       cFrees,
	}
}

// CheckNow executes the runtime invariant oracle immediately. When quiescent
// is true, it also verifies bounded zero-leak cframe and workbuf invariants.
func CheckNow(quiescent bool) uint32 {
	return rtDSimCheckNow(quiescent)
}

// TriggerOracleSelfTest triggers one non-fatal diagnostic violation dump to
// verify failure formatting and seed reporting.
func TriggerOracleSelfTest(code uint32) uint32 {
	return rtDSimTriggerOracleSelfTest(code)
}

// SeedFromEnv reads LLGO_DSIM_SEED (decimal or 0x hex) if set, otherwise
// returns defaultSeed with explicit == false.
func SeedFromEnv(defaultSeed uint64) (seed uint64, explicit bool, err error) {
	raw := strings.TrimSpace(os.Getenv(EnvSeed))
	if raw == "" {
		return defaultSeed, false, nil
	}
	v, perr := strconv.ParseUint(raw, 0, 64)
	if perr != nil {
		return 0, false, fmt.Errorf("invalid %s=%q: %w", EnvSeed, raw, perr)
	}
	return v, true, nil
}

// ParseSummaryLine extracts a Stats record from an LLGO_DSIM_SUMMARY line in
// subprocess stderr output.
func ParseSummaryLine(output string) (Stats, bool) {
	var st Stats
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "LLGO_DSIM_SUMMARY ") {
			continue
		}
		fields := strings.Fields(line[len("LLGO_DSIM_SUMMARY "):])
		for _, f := range fields {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				continue
			}
			u, err := strconv.ParseUint(v, 0, 64)
			if err != nil {
				continue
			}
			switch k {
			case "seed":
				st.Seed = u
			case "digest":
				st.TraceDigest = u
			case "steps":
				st.Steps = u
			case "switches":
				st.Switches = u
			case "clock_jumps":
				st.ClockJumps = u
			case "gc_inj":
				st.GCInjected = u
			case "preempt_inj":
				st.PreemptInjected = u
			case "sysmon":
				st.SysmonTicks = u
			case "oracle":
				st.OracleChecks = u
			case "vns":
				st.VirtualNs = u
			case "events":
				st.Events = u
			}
		}
		return st, true
	}
	return st, false
}

// FormatSummary formats key simulation telemetry for diagnostic logging.
func (s Stats) FormatSummary() string {
	return fmt.Sprintf("seed=%d digest=0x%016x steps=%d switches=%d clock_jumps=%d gc_inj=%d conc_gc=%d preempt=%d sysmon=%d oracle=%d vns=%d",
		s.Seed, s.TraceDigest, s.Steps, s.Switches, s.ClockJumps,
		s.GCInjected, s.ConcGCCycles, s.PreemptInjected, s.SysmonTicks, s.OracleChecks, s.VirtualNs)
}
