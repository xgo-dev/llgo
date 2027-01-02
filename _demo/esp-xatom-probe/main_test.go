package main

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/axp2101"
	"github.com/xgo-dev/llgo/pkg/esp/rmt"
)

func TestHex2(t *testing.T) {
	for v, want := range map[uint8]string{0: "00", 0x4a: "4a", 0xff: "ff", 0x05: "05"} {
		if got := hex2(v); got != want {
			t.Fatalf("hex2(%#x) = %q, want %q", v, got, want)
		}
	}
}

func TestFlowAndPhaseNames(t *testing.T) {
	if flowName(axp2101.FlowStandby) != "standby" ||
		flowName(axp2101.FlowCharging) != "charging" ||
		flowName(axp2101.FlowDischarging) != "discharging" ||
		flowName(axp2101.ChargeFlow(3)) != "reserved" {
		t.Fatal("flow names")
	}
	if phaseName(axp2101.PhaseTrickle) != "trickle" ||
		phaseName(axp2101.PhasePrecharge) != "precharge" ||
		phaseName(axp2101.PhaseCC) != "CC" ||
		phaseName(axp2101.PhaseCV) != "CV" ||
		phaseName(axp2101.PhaseDone) != "done" ||
		phaseName(axp2101.PhaseStop) != "stop" ||
		phaseName(axp2101.ChargePhase(7)) != "reserved" {
		t.Fatal("phase names")
	}
}

func TestLedSymbols(t *testing.T) {
	syms := ledSymbols(0, 0, 8) // GRB bytes: 00 00 08
	if syms[0] != ledBit0 || syms[20] != ledBit1 || syms[21] != ledBit0 {
		t.Fatalf("unexpected symbols: %+v", syms)
	}
	for i, s := range syms {
		if s.Dur0+s.Dur1 != 12 {
			t.Fatalf("symbol %d duration = %d, want 12", i, s.Dur0+s.Dur1)
		}
	}
	var _ [24]rmt.Symbol = syms
}
