//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host-build tests for the PCNT surface: validation/state machine, error
// vocabulary and the honest-stub contract.
package pcnt

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func resetState() { s_unitInit = [MaxUnits]bool{} }

type fakePCNT struct {
	initUnit          int32
	high, low         int32
	filter            uint32
	cfgUnit, cfgCh    int32
	edgePin, levelPin int32
	pos, neg, hi, lo  int32
	invEdge, invLevel int32
	virtEdge, virtLvl int32
	unitArg           int32
	countVal          int32
	initRet           int32
	cfgRet            int32
	opRet             int32
	countRet          int32
	calls             int
}

func installFake(t *testing.T, f *fakePCNT) {
	t.Helper()
	oi, oc := init_, configChannel_
	os, ot, ocl, oco, od := start_, stop_, clear_, count_, deinit_
	t.Cleanup(func() {
		init_, configChannel_ = oi, oc
		start_, stop_, clear_, count_, deinit_ = os, ot, ocl, oco, od
	})
	init_ = func(unit int32, highLimit int32, lowLimit int32, filter uint32) int32 {
		f.calls++
		f.initUnit, f.high, f.low, f.filter = unit, highLimit, lowLimit, filter
		return f.initRet
	}
	configChannel_ = func(unit int32, ch int32,
		edgePin int32, levelPin int32,
		pos, neg, high, low int32,
		invEdge, invLevel int32,
		virtEdge, virtLevel int32) int32 {
		f.calls++
		f.cfgUnit, f.cfgCh = unit, ch
		f.edgePin, f.levelPin = edgePin, levelPin
		f.pos, f.neg, f.hi, f.lo = pos, neg, high, low
		f.invEdge, f.invLevel = invEdge, invLevel
		f.virtEdge, f.virtLvl = virtEdge, virtLevel
		return f.cfgRet
	}
	start_ = func(unit int32) int32 { f.calls++; f.unitArg = unit; return f.opRet }
	stop_ = func(unit int32) int32 { f.calls++; f.unitArg = unit; return f.opRet }
	clear_ = func(unit int32) int32 { f.calls++; f.unitArg = unit; return f.opRet }
	count_ = func(unit int32, out *int32) int32 {
		f.calls++
		f.unitArg = unit
		if f.countRet == 0 {
			*out = f.countVal
		}
		return f.countRet
	}
	deinit_ = func(unit int32) int32 { f.calls++; f.unitArg = unit; return f.opRet }
}

func TestDefaultStubBindings(t *testing.T) {
	var v int32
	if init_(0, 1, -1, 0) != errUnsupported {
		t.Error("init_ default body")
	}
	if configChannel_(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0) != errUnsupported {
		t.Error("configChannel_ default body")
	}
	if start_(0) != errUnsupported || stop_(0) != errUnsupported ||
		clear_(0) != errUnsupported || deinit_(0) != errUnsupported {
		t.Error("op default body")
	}
	if count_(0, &v) != errUnsupported {
		t.Error("count_ default body")
	}
}

func TestDefaults(t *testing.T) {
	c := DefaultConfig()
	if c.HighLimit != 32767 || c.LowLimit != -32768 || c.FilterCycles != 0 {
		t.Fatalf("DefaultConfig = %+v", c)
	}
	if PinNone != -1 {
		t.Fatalf("PinNone = %d", PinNone)
	}
	if Unit0 != 0 || Unit7 != 7 || MaxUnits != 8 || Channel1 != 1 {
		t.Fatal("constants drifted")
	}
}

func TestStateMachine(t *testing.T) {
	resetState()
	f := &fakePCNT{countVal: -1234}
	installFake(t, f)

	// Init validation.
	if err := Init(Unit(MaxUnits), DefaultConfig()); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("bad unit = %v", err)
	}
	for _, bad := range []Config{
		{HighLimit: 0, LowLimit: -1},
		{HighLimit: 32768, LowLimit: -1},
		{HighLimit: 1, LowLimit: 0},
		{HighLimit: 1, LowLimit: -32769},
		{HighLimit: 1, LowLimit: -1, FilterCycles: 1024},
	} {
		if err := Init(Unit0, bad); !errors.Is(err, ErrBadConfig) {
			t.Fatalf("Init(%+v) = %v, want ErrBadConfig", bad, err)
		}
	}
	if f.calls != 0 {
		t.Fatal("validation reached backend")
	}
	cfg := Config{HighLimit: 1000, LowLimit: -500, FilterCycles: 32}
	if err := Init(Unit5, cfg); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if f.initUnit != 5 || f.high != 1000 || f.low != -500 || f.filter != 32 {
		t.Fatalf("init args = %d/%d/%d/%d", f.initUnit, f.high, f.low, f.filter)
	}
	if !s_unitInit[Unit5] {
		t.Fatal("state not recorded")
	}
	if err := Init(Unit5, cfg); !errors.Is(err, ErrAlreadyInit) {
		t.Fatalf("double Init = %v, want ErrAlreadyInit", err)
	}

	// ConfigChannel validation.
	if err := ConfigChannel(Unit(MaxUnits), Channel0, ChannelConfig{}); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("bad unit = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel(2), ChannelConfig{}); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel = %v", err)
	}
	if err := ConfigChannel(Unit0, Channel0, ChannelConfig{}); !errors.Is(err, ErrNotInit) {
		t.Fatalf("not init = %v", err)
	}
	good := ChannelConfig{EdgePin: 4, LevelPin: PinNone, PosEdge: EdgeIncrement}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{EdgePin: -2}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("edge pin -2 = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{EdgePin: 64}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("edge pin 64 = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{LevelPin: -2}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("level pin -2 = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{LevelPin: 64}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("level pin 64 = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{PosEdge: EdgeAction(3)}); !errors.Is(err, ErrBadAction) {
		t.Fatalf("bad pos action = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{NegEdge: EdgeAction(3)}); !errors.Is(err, ErrBadAction) {
		t.Fatalf("bad neg action = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{HighLevel: LevelAction(3)}); !errors.Is(err, ErrBadAction) {
		t.Fatalf("bad high action = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel0, ChannelConfig{LowLevel: LevelAction(3)}); !errors.Is(err, ErrBadAction) {
		t.Fatalf("bad low action = %v", err)
	}
	if err := ConfigChannel(Unit5, Channel1, good); err != nil {
		t.Fatalf("ConfigChannel = %v", err)
	}
	if f.cfgUnit != 5 || f.cfgCh != 1 || f.edgePin != 4 || f.levelPin != -1 ||
		f.pos != 1 || f.neg != 0 || f.hi != 0 || f.lo != 0 {
		t.Fatalf("cfg args = %+v", f)
	}
	// bool flags reach the backend as 0/1.
	cfg2 := ChannelConfig{EdgePin: PinNone, LevelPin: 7,
		PosEdge: EdgeIncrement, NegEdge: EdgeDecrement,
		HighLevel: LevelInvert, LowLevel: LevelInhibit,
		InvertEdge: true, InvertLevel: true, VirtEdgeHigh: true, VirtLevelHigh: true}
	if err := ConfigChannel(Unit5, Channel0, cfg2); err != nil {
		t.Fatalf("ConfigChannel = %v", err)
	}
	if f.invEdge != 1 || f.invLevel != 1 || f.virtEdge != 1 || f.virtLvl != 1 {
		t.Fatalf("bool args = %d/%d/%d/%d", f.invEdge, f.invLevel, f.virtEdge, f.virtLvl)
	}
	if f.hi != 1 || f.lo != 2 || f.neg != 2 {
		t.Fatalf("action args = %d/%d/%d", f.hi, f.lo, f.neg)
	}

	// Start/Stop/Clear/Count validation and calls.
	for _, fn := range []func(Unit) error{Start, Stop, Clear} {
		if err := fn(Unit(MaxUnits)); !errors.Is(err, ErrBadUnit) {
			t.Fatalf("op bad unit = %v", err)
		}
		if err := fn(Unit0); !errors.Is(err, ErrNotInit) {
			t.Fatalf("op not init = %v", err)
		}
		if err := fn(Unit5); err != nil || f.unitArg != 5 {
			t.Fatalf("op = %v unit=%d", err, f.unitArg)
		}
	}
	if _, err := Count(Unit(MaxUnits)); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("count bad unit = %v", err)
	}
	if _, err := Count(Unit0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("count not init = %v", err)
	}
	if v, err := Count(Unit5); err != nil || v != -1234 || f.unitArg != 5 {
		t.Fatalf("Count = %d, %v", v, err)
	}

	// Deinit.
	if err := Deinit(Unit(MaxUnits)); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("deinit bad unit = %v", err)
	}
	if err := Deinit(Unit0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("deinit not init = %v", err)
	}
	if err := Deinit(Unit5); err != nil || s_unitInit[Unit5] {
		t.Fatalf("Deinit = %v state=%v", err, s_unitInit[Unit5])
	}
	if err := Deinit(Unit5); !errors.Is(err, ErrNotInit) {
		t.Fatalf("second Deinit = %v", err)
	}
}

func TestBackendErrors(t *testing.T) {
	resetState()
	f := &fakePCNT{initRet: 0x102}
	installFake(t, f)
	if err := Init(Unit0, DefaultConfig()); err == nil || err.Error() != "ESP_ERR_INVALID_ARG (258)" {
		t.Fatalf("forwarded code = %v", err)
	}
	if s_unitInit[Unit0] {
		t.Fatal("failed Init recorded state")
	}
	f.initRet = errBadConfig
	if err := Init(Unit0, DefaultConfig()); !errors.Is(err, ErrBadConfig) {
		t.Fatalf("backend sentinel = %v", err)
	}
	f.initRet = 0x999
	if err := Init(Unit0, DefaultConfig()); err == nil || err.Error() != "esp error 2457" {
		t.Fatalf("unknown code = %v", err)
	}
	f.initRet = 0
	if err := Init(Unit0, DefaultConfig()); err != nil {
		t.Fatalf("Init = %v", err)
	}
	f.cfgRet = 0x103
	if err := ConfigChannel(Unit0, Channel0, ChannelConfig{EdgePin: 1}); err == nil || err.Error() != "ESP_ERR_INVALID_STATE (259)" {
		t.Fatalf("cfg err = %v", err)
	}
	f.opRet = 0x107
	if err := Start(Unit0); !errors.Is(err, &esperr.Error{Code: 0x107}) {
		t.Fatalf("Start err = %v", err)
	}
	f.countRet = 0x102
	if _, err := Count(Unit0); err == nil {
		t.Fatal("Count error swallowed")
	}
	f.opRet = errBadUnit
	if err := Clear(Unit0); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("Clear err = %v", err)
	}
}

func TestErrors(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		code int32
		want *esperr.Error
	}{
		{errNotInit, ErrNotInit},
		{errBadUnit, ErrBadUnit},
		{errBadChannel, ErrBadChannel},
		{errBadPin, ErrBadPin},
		{errBadAction, ErrBadAction},
		{errBadConfig, ErrBadConfig},
		{errAlreadyInit, ErrAlreadyInit},
	} {
		if err := errOf(tc.code); !errors.Is(err, tc.want) || esperr.Code(err) != tc.code {
			t.Errorf("errOf(0x%X) = %v", tc.code, err)
		}
	}
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	for code, name := range map[int32]string{
		0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x104: "ESP_ERR_INVALID_SIZE",
		0x105: "ESP_ERR_NOT_FOUND", 0x106: "ESP_ERR_NOT_SUPPORTED",
		0x107: "ESP_ERR_TIMEOUT",
	} {
		if espErrName(code) != name {
			t.Errorf("espErrName(0x%X) = %q", code, espErrName(code))
		}
	}
	if espErrName(0x222) != "" {
		t.Error("unknown code got a name")
	}
}

func TestStubReportsUnsupported(t *testing.T) {
	resetState()
	unsupported := &esperr.Error{Code: errUnsupported}
	if err := Init(Unit0, DefaultConfig()); !errors.Is(err, unsupported) {
		t.Fatalf("Init = %v, want errUnsupported", err)
	}
	if s_unitInit[Unit0] {
		t.Fatal("stub failure recorded state")
	}
}
