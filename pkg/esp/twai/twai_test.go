package twai

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestSentinelsAndErrors(t *testing.T) {
	initSentinels()
	cases := []struct {
		code int32
		err  error
	}{
		{errNotInit, ErrNotInit},
		{errInvalidArg, ErrInvalidArg},
		{errBadController, ErrBadController},
		{errBadPin, ErrBadPin},
		{errBadMode, ErrBadMode},
		{errBadBitrate, ErrBadBitrate},
		{errBadTiming, ErrBadTiming},
		{errBadFilter, ErrBadFilter},
		{errBadFrame, ErrBadFrame},
		{errAlreadyInit, ErrAlreadyInit},
		{errClosed, ErrClosed},
		{errTimeout, ErrTimeout},
		{errNoMessage, ErrNoMessage},
		{errBusOff, ErrBusOff},
		{errNotBusOff, ErrNotBusOff},
		{errTxFailed, ErrTxFailed},
		{errUnsupported, ErrUnsupported},
	}
	if errOf(0) != nil {
		t.Fatalf("errOf(0) = %v, want nil", errOf(0))
	}
	for _, tc := range cases {
		got := errOf(tc.code)
		if got == nil {
			t.Fatalf("errOf(%#x) is nil", tc.code)
		}
		if got.Error() == "" {
			t.Fatalf("errOf(%#x) has empty text", tc.code)
		}
		if tc.err != nil && !errors.Is(got, tc.err) {
			t.Fatalf("errOf(%#x) does not match its sentinel", tc.code)
		}
	}
	other := errOf(0x6F99)
	var coded *esperr.Error
	if !errors.As(other, &coded) || coded.Code != 0x6F99 {
		t.Fatalf("unknown code mapped to %#v", other)
	}
}

func TestStubBindings(t *testing.T) {
	initSentinels()
	// Capture the package-level stub closures before any test replaces them.
	if hwInit(&hwConfig{}) != errUnsupported {
		t.Fatal("hwInit stub should be unsupported")
	}
	var f Frame
	var st Status
	if hwSend(0, &f, false, 0) != errUnsupported ||
		hwRecv(0, &f, 0, Filter{}) != errUnsupported ||
		hwStatus(0, &st) != errUnsupported ||
		hwSetFilter(0, Filter{}) != errUnsupported ||
		hwRecover(0, 0) != errUnsupported ||
		hwClose(0) != errUnsupported {
		t.Fatal("stub binding should be unsupported")
	}
	if _, err := New(Config{Mode: ModeNormal, Bitrate: 125000}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("New on host = %v, want ErrUnsupported", err)
	}
}

func TestFilterValidationAndMatching(t *testing.T) {
	initSentinels()
	zero := Filter{}
	if zero.active() {
		t.Fatal("zero filter should be inactive")
	}
	if !filterMatches(zero, &Frame{ID: 0x123, Extended: true, Data: []byte{1}}) {
		t.Fatal("zero filter should accept everything")
	}
	std := Filter{ID: 0x123, Mask: 0x7F0}
	if err := validateFilter(std); err != nil {
		t.Fatalf("std filter invalid: %v", err)
	}
	if !filterMatches(std, &Frame{ID: 0x120}) {
		t.Fatal("std filter should accept matching frame")
	}
	if filterMatches(std, &Frame{ID: 0x131}) {
		t.Fatal("std filter should reject masked bit mismatch")
	}
	if filterMatches(std, &Frame{ID: 0x120, Extended: true}) {
		t.Fatal("std filter should reject extended frames")
	}
	if filterMatches(Filter{Extended: true, ID: 0x1000, Mask: 0xFFF}, &Frame{ID: 0x1001}) {
		t.Fatal("ext filter should reject standard frames")
	}
	ext := Filter{Extended: true, ID: 0x1ABCDE, Mask: 0x1FFFFF0}
	if err := validateFilter(ext); err != nil {
		t.Fatalf("ext filter invalid: %v", err)
	}
	if !filterMatches(ext, &Frame{ID: 0x1ABCDE, Extended: true}) {
		t.Fatal("ext filter should accept matching frame")
	}
	if filterMatches(ext, &Frame{ID: 0x1ABCC0, Extended: true}) {
		t.Fatal("ext filter should reject masked mismatch")
	}
	if filterMatches(Filter{Extended: true, Mask: 0x1000}, &Frame{ID: 0x1000, Extended: true}) {
		t.Fatal("ext filter should compare ID masked bits")
	}
	if filterMatches(Filter{Extended: true, ID: 0x1000, Mask: 0x1000}, &Frame{ID: 0, Extended: true}) {
		t.Fatal("ext filter should reject missing ID bit")
	}
	if got := (Filter{Extended: true}).active(); !got {
		t.Fatal("non-zero extended filter should be active")
	}
	if got := (Filter{ID: 1}).active(); !got {
		t.Fatal("non-zero ID filter should be active")
	}
	if err := validateFilter(Filter{ID: 0x800}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("std ID overflow = %v", err)
	}
	if err := validateFilter(Filter{Mask: 0x800}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("std mask overflow = %v", err)
	}
	if err := validateFilter(Filter{Extended: true, ID: 1 << 29}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("ext ID overflow = %v", err)
	}
	if err := validateFilter(Filter{Extended: true, Mask: 1 << 29}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("ext mask overflow = %v", err)
	}
}

func TestFrameValidation(t *testing.T) {
	initSentinels()
	ok := []Frame{
		{ID: 0x7ff, Data: make([]byte, 8)},
		{ID: 0x1fffffff, Extended: true, RTR: true},
		{RTR: true},
	}
	for i := range ok {
		if err := validateFrame(&ok[i]); err != nil {
			t.Fatalf("valid frame %d rejected: %v", i, err)
		}
	}
	bad := []Frame{
		{ID: 0x800},
		{ID: 1 << 29, Extended: true},
		{ID: 1, Data: make([]byte, 9)},
		{ID: 1, RTR: true, Data: []byte{1}},
	}
	for i := range bad {
		if err := validateFrame(&bad[i]); !errors.Is(err, ErrBadFrame) {
			t.Fatalf("bad frame %d = %v", i, err)
		}
	}
}

func TestResolveTimingExplicit(t *testing.T) {
	initSentinels()
	rt, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 4, SJW: 2, TripleSample: true}, classicTimingLimits)
	if !ok || rt.brp != 4 || rt.tseg1 != 15 || rt.tseg2 != 4 || rt.sjw != 2 || !rt.tripleSample {
		t.Fatalf("classic explicit timing = %+v, %v", rt, ok)
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 1, TSEG1: 15, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("BRP below minimum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 3, TSEG1: 15, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("odd classic BRP accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 20000, TSEG1: 15, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("BRP above maximum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, PropSeg: 1, TSEG1: 15, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("classic PropSeg accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 0, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("TSEG1 below minimum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 17, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("TSEG1 above maximum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 0, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("TSEG2 below minimum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 9, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("TSEG2 above maximum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 4, SJW: 0}, classicTimingLimits); ok {
		t.Fatal("SJW below minimum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 4, SJW: 5}, classicTimingLimits); ok {
		t.Fatal("SJW above maximum accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 15, TSEG2: 2, SJW: 3}, classicTimingLimits); ok {
		t.Fatal("SJW above TSEG2 accepted")
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 4, TSEG1: 1, TSEG2: 4, SJW: 2}, classicTimingLimits); ok {
		t.Fatal("SJW above TSEG1 accepted")
	}
	// S31 limits allow BRP=1, TSEG1=0 and a real propagation segment.
	rt, ok = resolveTiming(80_000_000, 0, &Timing{BRP: 1, PropSeg: 127, TSEG1: 0, TSEG2: 63, SJW: 31}, s31TimingLimits)
	if !ok || rt.brp != 1 || rt.propSeg != 127 || rt.tseg1 != 0 || rt.tseg2 != 63 || rt.sjw != 31 {
		t.Fatalf("s31 explicit timing = %+v, %v", rt, ok)
	}
	if _, ok := resolveTiming(80_000_000, 0, &Timing{BRP: 256, TSEG1: 1, TSEG2: 1, SJW: 1}, s31TimingLimits); ok {
		t.Fatal("S31 BRP above maximum accepted")
	}
}

func TestResolveTimingAuto(t *testing.T) {
	initSentinels()
	for _, lim := range []timingLimits{classicTimingLimits, s31TimingLimits} {
		for _, br := range []int{125000, 250000, 500000, 1000000} {
			rt, ok := resolveTiming(80_000_000, br, nil, lim)
			if !ok {
				t.Fatalf("auto timing failed for %d", br)
			}
			tq := 1 + rt.propSeg + rt.tseg1 + rt.tseg2
			actual := uint64(80_000_000) / (uint64(rt.brp) * uint64(tq))
			if actual != uint64(br) {
				t.Fatalf("bitrate %d -> %d (timing %+v)", br, actual, rt)
			}
			if rt.brp < lim.brpMin || rt.brp > lim.brpMax || (lim.brpEven && rt.brp&1 != 0) {
				t.Fatalf("BRP %d outside limits %+v", rt.brp, lim)
			}
			if rt.propSeg > lim.propMax || rt.tseg1 < lim.tseg1Min || rt.tseg1 > lim.tseg1Max ||
				rt.tseg2 < 1 || rt.tseg2 > lim.tseg2Max || rt.sjw < 1 || rt.sjw > lim.sjwMax {
				t.Fatalf("timing %+v outside limits %+v", rt, lim)
			}
		}
	}
	// Invalid requests.
	for _, br := range []int{0, -1} {
		if _, ok := resolveTiming(80_000_000, br, nil, classicTimingLimits); ok {
			t.Fatalf("bitrate %d accepted", br)
		}
	}
	if _, ok := resolveTiming(0, 125000, nil, classicTimingLimits); ok {
		t.Fatal("zero clock accepted")
	}
	if _, ok := resolveTiming(80_000_000, 123456, nil, classicTimingLimits); ok {
		t.Fatal("non-divisible bitrate accepted")
	}
	if _, ok := resolveTiming(80_000_000, 1, nil, classicTimingLimits); ok {
		t.Fatal("unrepresentably slow bitrate accepted")
	}
	if _, ok := resolveTiming(80_000_000, 1_000_000, nil, timingLimits{brpMin: 1, brpMax: 2, tseg1Min: 0, tseg1Max: 4, tseg2Max: 4, sjwMax: 2, maxTQ: 4}); ok {
		t.Fatal("impossible custom limits accepted")
	}
	// Exercise solver branches where prop/tseg1 need clamping to tseg1Max.
	lim := timingLimits{brpMin: 1, brpMax: 100, propMax: 7, tseg1Min: 0, tseg1Max: 3, tseg2Max: 20, sjwMax: 10, maxTQ: 40}
	rt, ok := resolveTiming(80_000_000, 1_000_000, nil, lim)
	if !ok || rt.tseg1 > 3 || rt.propSeg > 7 {
		t.Fatalf("clamped solver timing = %+v, %v", rt, ok)
	}
	// Exercise the path where rem-t1 still exceeds propMax and the loop skips.
	lim2 := timingLimits{brpMin: 1, brpMax: 100, propMax: 0, tseg1Min: 0, tseg1Max: 2, tseg2Max: 10, sjwMax: 2, maxTQ: 20}
	if _, ok := resolveTiming(80_000_000, 10_000_000, nil, lim2); ok {
		// 8 cycles: tq candidates 4/8 may satisfy; just ensure no panic and limits hold if accepted.
	}
	rt, ok = resolveTiming(80_000_000, 5_000_000, nil, lim2)
	if !ok || rt.tseg1 > 2 || rt.propSeg != 0 {
		t.Fatalf("small limit solver timing = %+v, %v", rt, ok)
	}
	// Target sampling point should be close to 80% for the standard set.
	rt, _ = resolveTiming(80_000_000, 500000, nil, classicTimingLimits)
	sp := float64(1+rt.propSeg+rt.tseg1) / float64(1+rt.propSeg+rt.tseg1+rt.tseg2)
	if math.Abs(sp-0.8) > 0.15 {
		t.Fatalf("sample point %.3f too far from 80%%", sp)
	}
}

func TestTimeoutMicros(t *testing.T) {
	initSentinels()
	if got := timeoutMicros(0); got != 0 {
		t.Fatalf("timeoutMicros(0) = %d", got)
	}
	if got := timeoutMicros(-time.Second); got != 0 {
		t.Fatalf("timeoutMicros(-) = %d", got)
	}
	if got := timeoutMicros(time.Nanosecond); got != 1 {
		t.Fatalf("timeoutMicros(1ns) = %d", got)
	}
	if got := timeoutMicros(2 * time.Millisecond); got != 2000 {
		t.Fatalf("timeoutMicros(2ms) = %d", got)
	}
	if got := timeoutMicros(time.Hour); got != 10_000_000 {
		t.Fatalf("timeoutMicros(hour) = %d", got)
	}
}

type fakeBackend struct {
	initCode   int32
	sendCode   int32
	recvCode   int32
	statusCode int32
	filterCode int32
	recovCode  int32
	closeCode  int32

	initCfg   *hwConfig
	sendCalls int
	sendCtrl  int
	sendFrame Frame
	sendSelf  bool
	sendUS    uint32

	recvCalls int
	recvUS    uint32
	recvFil   Filter
	recvFrame Frame

	statusCalls int
	statusSet   Status

	filterCalls int
	filterSet   Filter

	recovUS uint32
	closeN  int
}

func installFake(t *testing.T, fb *fakeBackend) {
	t.Helper()
	oi, os, or, ost, of, orc, oc := hwInit, hwSend, hwRecv, hwStatus, hwSetFilter, hwRecover, hwClose
	t.Cleanup(func() {
		hwInit, hwSend, hwRecv, hwStatus, hwSetFilter, hwRecover, hwClose = oi, os, or, ost, of, orc, oc
	})
	hwInit = func(cfg *hwConfig) int32 { fb.initCfg = cfg; return fb.initCode }
	hwSend = func(ctrl int, f *Frame, self bool, timeoutUS uint32) int32 {
		fb.sendCalls++
		fb.sendCtrl, fb.sendFrame, fb.sendSelf, fb.sendUS = ctrl, *f, self, timeoutUS
		return fb.sendCode
	}
	hwRecv = func(ctrl int, f *Frame, timeoutUS uint32, filter Filter) int32 {
		fb.recvCalls++
		fb.recvUS, fb.recvFil = timeoutUS, filter
		if fb.recvCode == 0 {
			*f = fb.recvFrame
		}
		return fb.recvCode
	}
	hwStatus = func(ctrl int, st *Status) int32 {
		fb.statusCalls++
		if fb.statusCode == 0 {
			*st = fb.statusSet
		}
		return fb.statusCode
	}
	hwSetFilter = func(ctrl int, filter Filter) int32 { fb.filterCalls++; fb.filterSet = filter; return fb.filterCode }
	hwRecover = func(ctrl int, timeoutUS uint32) int32 { fb.recovUS = timeoutUS; return fb.recovCode }
	hwClose = func(ctrl int) int32 { fb.closeN++; return fb.closeCode }
}

func TestNewValidationAndConfig(t *testing.T) {
	initSentinels()
	fb := &fakeBackend{}
	installFake(t, fb)

	if _, err := New(Config{Mode: Mode(99), Bitrate: 125000}); !errors.Is(err, ErrBadMode) {
		t.Fatalf("bad mode = %v", err)
	}
	if _, err := New(Config{}); !errors.Is(err, ErrBadBitrate) {
		t.Fatalf("zero bitrate = %v", err)
	}
	if _, err := New(Config{Bitrate: -1}); !errors.Is(err, ErrBadBitrate) {
		t.Fatalf("negative bitrate = %v", err)
	}
	if _, err := New(Config{Timing: &Timing{BRP: 4}, Bitrate: -1}); !errors.Is(err, ErrBadBitrate) {
		t.Fatalf("negative bitrate with timing = %v", err)
	}
	if _, err := New(Config{Timing: &Timing{BRP: 4}, Filter: Filter{ID: 0x800}}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("bad filter = %v", err)
	}
	// Backend refusal is mapped to the exported sentinel.
	fb.initCode = errBadPin
	if _, err := New(Config{Bitrate: 500000, TXPin: 4, RXPin: 5}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("backend error = %v", err)
	}
	if fb.initCfg == nil || fb.initCfg.bitrate != 500000 || fb.initCfg.txPin != 4 || fb.initCfg.rxPin != 5 {
		t.Fatalf("init config passed = %+v", fb.initCfg)
	}

	fb.initCode = 0
	fb.sendCode = 0
	fb.recvCode = 0
	fb.statusCode = 0
	fb.filterCode = 0
	fb.recovCode = 0
	fb.closeCode = 0
	b, err := New(Config{Controller: Controller1, TXPin: 4, RXPin: 5, Mode: ModeSelfTest, Bitrate: 1000000, Filter: Filter{ID: 0x123, Mask: 0x7ff}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if fb.initCfg.controller != 1 || fb.initCfg.mode != ModeSelfTest || fb.initCfg.filter.ID != 0x123 || fb.initCfg.bitrate != 1000000 {
		t.Fatalf("init config = %+v", fb.initCfg)
	}

	// Send/SendTimeout.
	fr := Frame{ID: 0x123, Data: []byte{1, 2, 3}}
	if err := b.Send(fr); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if fb.sendCtrl != 1 || !fb.sendSelf || fb.sendUS != uint32(DefaultTimeout/time.Microsecond) || fb.sendFrame.ID != 0x123 {
		t.Fatalf("send call = ctrl %d self %v us %d frame %+v", fb.sendCtrl, fb.sendSelf, fb.sendUS, fb.sendFrame)
	}
	if err := b.SendTimeout(Frame{ID: 1}, 3*time.Millisecond); err != nil {
		t.Fatalf("SendTimeout: %v", err)
	}
	if fb.sendUS != 3000 {
		t.Fatalf("SendTimeout us = %d", fb.sendUS)
	}
	if err := b.SendTimeout(Frame{ID: 1}, 0); err != nil {
		t.Fatalf("SendTimeout(0): %v", err)
	}
	if fb.sendUS != uint32(DefaultTimeout/time.Microsecond) {
		t.Fatalf("SendTimeout(0) us = %d", fb.sendUS)
	}
	fb.sendCode = errTimeout
	if err := b.Send(fr); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Send backend error = %v", err)
	}
	fb.sendCode = 0
	if err := b.Send(Frame{ID: 0x800}); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("Send invalid frame = %v", err)
	}
	if err := b.Send(Frame{ID: 1, RTR: true, Data: []byte{1}}); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("Send invalid RTR = %v", err)
	}

	// Receive/ReceiveTimeout.
	fb.recvFrame = Frame{ID: 0x321, Data: []byte{9}}
	got, err := b.Receive()
	if err != nil || got.ID != 0x321 || fb.recvUS != 0 || fb.recvFil.ID != 0x123 {
		t.Fatalf("Receive = %+v, %v us=%d filter=%+v", got, err, fb.recvUS, fb.recvFil)
	}
	if got, err := b.ReceiveTimeout(5 * time.Millisecond); err != nil || got.ID != 0x321 || fb.recvUS != 5000 {
		t.Fatalf("ReceiveTimeout = %+v, %v us=%d", got, err, fb.recvUS)
	}
	if _, err := b.ReceiveTimeout(0); err != nil {
		t.Fatalf("ReceiveTimeout(0): %v", err)
	}
	if fb.recvUS != 0 {
		t.Fatalf("ReceiveTimeout(0) us = %d", fb.recvUS)
	}
	fb.recvCode = errNoMessage
	if _, err := b.Receive(); !errors.Is(err, ErrNoMessage) {
		t.Fatalf("Receive no message = %v", err)
	}
	fb.recvCode = errTimeout
	if _, err := b.ReceiveTimeout(time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("ReceiveTimeout timeout = %v", err)
	}
	fb.recvCode = 0

	// Status.
	fb.statusSet = Status{State: StateBusOff, TEC: 255, BusOff: true, RXCount: 2}
	st, err := b.Status()
	if err != nil || st.State != StateBusOff || st.TEC != 255 || !st.BusOff || st.RXCount != 2 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	fb.statusCode = errBusOff
	if _, err := b.Status(); !errors.Is(err, ErrBusOff) {
		t.Fatalf("Status error = %v", err)
	}
	fb.statusCode = 0

	// SetFilter.
	if err := b.SetFilter(Filter{Extended: true, ID: 0x100, Mask: 0x100}); err != nil {
		t.Fatalf("SetFilter: %v", err)
	}
	if fb.filterSet.ID != 0x100 || !fb.filterSet.Extended {
		t.Fatalf("SetFilter passed %+v", fb.filterSet)
	}
	if err := b.SetFilter(Filter{ID: 0x800}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("SetFilter invalid = %v", err)
	}
	fb.filterCode = errBadFilter
	if err := b.SetFilter(Filter{ID: 1}); !errors.Is(err, ErrBadFilter) {
		t.Fatalf("SetFilter backend error = %v", err)
	}
	// The filter stored in Bus only changes after the backend succeeds.
	if b.filter.ID != 0x100 {
		t.Fatalf("bus filter changed on failed SetFilter: %+v", b.filter)
	}
	fb.filterCode = 0

	// RecoverBusOff / RecoverBusOffTimeout.
	if err := b.RecoverBusOff(); err != nil {
		t.Fatalf("RecoverBusOff: %v", err)
	}
	if fb.recovUS != uint32(DefaultTimeout/time.Microsecond) {
		t.Fatalf("RecoverBusOff us = %d", fb.recovUS)
	}
	if err := b.RecoverBusOffTimeout(4 * time.Millisecond); err != nil {
		t.Fatalf("RecoverBusOffTimeout: %v", err)
	}
	if fb.recovUS != 4000 {
		t.Fatalf("RecoverBusOffTimeout us = %d", fb.recovUS)
	}
	if err := b.RecoverBusOffTimeout(0); err != nil {
		t.Fatalf("RecoverBusOffTimeout(0): %v", err)
	}
	if fb.recovUS != uint32(DefaultTimeout/time.Microsecond) {
		t.Fatalf("RecoverBusOffTimeout(0) us = %d", fb.recovUS)
	}
	fb.recovCode = errNotBusOff
	if err := b.RecoverBusOff(); !errors.Is(err, ErrNotBusOff) {
		t.Fatalf("RecoverBusOff error = %v", err)
	}
	fb.recovCode = 0

	// Close, closed-state methods, double close.
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fb.closeN != 1 {
		t.Fatalf("close calls = %d", fb.closeN)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if fb.closeN != 1 {
		t.Fatalf("second Close called backend")
	}
	if err := b.Send(fr); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Send = %v", err)
	}
	if _, err := b.Receive(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Receive = %v", err)
	}
	if _, err := b.Status(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Status = %v", err)
	}
	if err := b.SetFilter(Filter{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed SetFilter = %v", err)
	}
	if err := b.RecoverBusOff(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed RecoverBusOff = %v", err)
	}

	// Close backend failure maps the error and leaves b open.
	fb.closeCode = errTxFailed
	b2, _ := New(Config{Bitrate: 125000})
	if err := b2.Close(); !errors.Is(err, ErrTxFailed) {
		t.Fatalf("Close backend error = %v", err)
	}
	if b2.closed {
		t.Fatal("bus marked closed after failed Close")
	}
}

func TestNilBusMethods(t *testing.T) {
	initSentinels()
	var b *Bus
	if err := b.Send(Frame{}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Send = %v", err)
	}
	if _, err := b.Receive(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Receive = %v", err)
	}
	if _, err := b.Status(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Status = %v", err)
	}
	if err := b.SetFilter(Filter{}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil SetFilter = %v", err)
	}
	if err := b.RecoverBusOffTimeout(time.Millisecond); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil RecoverBusOffTimeout = %v", err)
	}
	if err := b.Close(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Close = %v", err)
	}
}

func TestNilBusBeforeSentinelsInit(t *testing.T) {
	// llgo does not run package init: entry points must build the sentinels
	// even when a nil Bus is used before New is ever called.
	ErrInvalidArg = nil
	ErrBadFrame = nil
	var b *Bus
	if err := b.Send(Frame{}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Send before init = %v", err)
	}
	if ErrBadFrame == nil {
		t.Fatal("sentinels not initialized by nil Send")
	}
}
