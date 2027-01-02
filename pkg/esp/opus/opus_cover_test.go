//go:build !llgo

// Host coverage tests that drive opus.go through a scripted codec: the
// bindings in opus_stub.go are package-level variables, so each test swaps
// in a fake codec, checks the arguments that cross the boundary and the
// error mapping on the way back.
package opus

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, target *T, fake T) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}

// TestDefaultStubBindings pins the default bodies of the injectable
// bindings: with no fake installed every one of them reports
// errUnsupported (or 0 for the size/lookahead queries).
func TestDefaultStubBindings(t *testing.T) {
	var h int32
	if encOpen(48000, 1, AppAudio, &h) != errUnsupported {
		t.Error("encOpen default body")
	}
	if encEncode(1, nil, 0, nil, 0, nil) != errUnsupported {
		t.Error("encEncode default body")
	}
	if encSetBitrate(1, 2) != errUnsupported || encSetComplexity(1, 2) != errUnsupported {
		t.Error("encSet* default body")
	}
	if encLookahead(1) != 0 || encSize(1) != 0 {
		t.Error("encLookahead/encSize default body")
	}
	if encClose(1) != errUnsupported {
		t.Error("encClose default body")
	}
	if decOpen(48000, 1, &h) != errUnsupported {
		t.Error("decOpen default body")
	}
	if decDecode(1, nil, 0, nil, 0, nil) != errUnsupported {
		t.Error("decDecode default body")
	}
	if decClose(1) != errUnsupported || decSize(1) != 0 {
		t.Error("decClose/decSize default body")
	}
}

type fakeCodec struct {
	encOpenRet int32
	encH       int32
	encPcm     []int16
	encFrameSz int32
	encCap     int32
	encPacket  []byte

	encErrCode int32
	setBitrate int32
	setComplex int32
	lookahead  int32
	closeCode  int32
	closeArg   int32

	decOpenRet int32
	decH       int32
	decData    []byte
	decN       int32
	decCap     int32
	decOut     []int16
	decErrCode int32
	decClose   int32
}

func installFake(t *testing.T, f *fakeCodec) {
	t.Helper()
	override(t, &encOpen, func(sampleRate, channels, application int32, out *int32) int32 {
		if f.encOpenRet == 0 {
			*out = f.encH
		}
		return f.encOpenRet
	})
	override(t, &encEncode, func(h int32, pcm *int16, frameSize int32, out *uint8, cap int32, outLen *int32) int32 {
		f.encFrameSz, f.encCap = frameSize, cap
		if pcm != nil {
			f.encPcm = append([]int16(nil), unsafe.Slice(pcm, int(frameSize))...)
		}
		if f.encErrCode != 0 {
			return f.encErrCode
		}
		copy(unsafe.Slice(out, int(cap)), f.encPacket)
		*outLen = int32(len(f.encPacket))
		return 0
	})
	override(t, &encSetBitrate, func(h, bps int32) int32 {
		f.setBitrate = bps
		return f.encErrCode
	})
	override(t, &encSetComplexity, func(h, c int32) int32 {
		f.setComplex = c
		return f.encErrCode
	})
	override(t, &encLookahead, func(h int32) int32 { return f.lookahead })
	override(t, &encClose, func(h int32) int32 {
		f.closeArg = h
		return f.closeCode
	})
	override(t, &decOpen, func(sampleRate, channels int32, out *int32) int32 {
		if f.decOpenRet == 0 {
			*out = f.decH
		}
		return f.decOpenRet
	})
	override(t, &decDecode, func(h int32, data *uint8, n int32, pcm *int16, frameCap int32, outSamples *int32) int32 {
		f.decN, f.decCap = n, frameCap
		f.decData = nil
		if data != nil && n > 0 {
			f.decData = append([]byte(nil), unsafe.Slice(data, int(n))...)
		}
		if f.decErrCode != 0 {
			return f.decErrCode
		}
		if f.decOut != nil {
			copy(unsafe.Slice(pcm, len(f.decOut)), f.decOut)
		}
		*outSamples = 320
		return 0
	})
	override(t, &decClose, func(h int32) int32 {
		f.decClose = h
		return f.closeCode
	})
}

func TestEncoderPaths(t *testing.T) {
	f := &fakeCodec{encH: 7, encPacket: []byte{1, 2, 3}, lookahead: 312}
	installFake(t, f)

	enc, err := NewEncoder(48000, 1, AppAudio)
	if err != nil || enc == nil || enc.handle != 7 {
		t.Fatalf("NewEncoder = %v, %v", enc, err)
	}
	if enc.frameSize != 960 || enc.frameMs != DefaultFrameMs || len(enc.out) != MaxPacketBytes {
		t.Errorf("encoder fields: %+v", enc)
	}

	// Encode success: checks frame size, payload and returned slice.
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(i)
	}
	pkt, err := enc.Encode(pcm)
	if err != nil || string(pkt) != "\x01\x02\x03" {
		t.Fatalf("Encode = %v, %v", pkt, err)
	}
	if f.encFrameSz != 960 || f.encCap != MaxPacketBytes || len(f.encPcm) != 960 || f.encPcm[3] != 3 {
		t.Errorf("Encode args: frameSz=%d cap=%d pcm=%d", f.encFrameSz, f.encCap, len(f.encPcm))
	}
	// Encode error propagates.
	f.encErrCode = -1
	if _, err := enc.Encode(pcm); !errors.Is(err, ErrBadArg) {
		t.Errorf("Encode error = %v, want ErrBadArg", err)
	}
	f.encErrCode = 0

	// SetBitrate / SetComplexity forward and map errors.
	if err := enc.SetBitrate(32000); err != nil || f.setBitrate != 32000 {
		t.Errorf("SetBitrate = %v arg=%d", err, f.setBitrate)
	}
	if err := enc.SetComplexity(5); err != nil || f.setComplex != 5 {
		t.Errorf("SetComplexity = %v arg=%d", err, f.setComplex)
	}
	f.encErrCode = -7
	if err := enc.SetBitrate(1); !errors.Is(err, ErrAllocFail) {
		t.Errorf("SetBitrate error = %v", err)
	}
	if err := enc.SetComplexity(1); !errors.Is(err, ErrAllocFail) {
		t.Errorf("SetComplexity error = %v", err)
	}
	f.encErrCode = 0

	// SetFrameSizeMs: legal values update frameSize, illegal is ErrBadValue.
	if err := enc.SetFrameSizeMs(Frame10Ms); err != nil || enc.frameSize != 480 || enc.frameMs != 10 {
		t.Errorf("SetFrameSizeMs(10) = %v frameSize=%d", err, enc.frameSize)
	}
	if err := enc.SetFrameSizeMs(7); !errors.Is(err, ErrBadValue) {
		t.Errorf("SetFrameSizeMs(7) = %v, want ErrBadValue", err)
	}
	if enc.frameMs != 10 {
		t.Error("illegal SetFrameSizeMs mutated the encoder")
	}

	// Lookahead
	if got := enc.Lookahead(); got != 312 {
		t.Errorf("Lookahead = %d", got)
	}

	// Close: calls encClose, zeroes handle, maps error; second close is closed.
	f.closeCode = -4
	if err := enc.Close(); !errors.Is(err, ErrInvalidPacket) {
		t.Errorf("Close error = %v", err)
	}
	if f.closeArg != 7 || enc.handle != 0 {
		t.Errorf("closeArg=%d handle=%d", f.closeArg, enc.handle)
	}
	if err := enc.Close(); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("second Close = %v", err)
	}
	// Closed encoder guards.
	if _, err := enc.Encode(pcm); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("closed Encode = %v", err)
	}
	if err := enc.SetBitrate(1); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("closed SetBitrate = %v", err)
	}
	if err := enc.SetComplexity(1); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("closed SetComplexity = %v", err)
	}
	if err := enc.SetFrameSizeMs(20); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("closed SetFrameSizeMs = %v", err)
	}
	if enc.Lookahead() != 0 {
		t.Error("closed Lookahead non-zero")
	}

	// NewEncoder: driver failure maps through errOf; unsupported maps to sentinel.
	f.encOpenRet = -1
	if e, err := NewEncoder(48000, 1, AppAudio); e != nil || !errors.Is(err, ErrBadArg) {
		t.Errorf("NewEncoder failure = %v, %v", e, err)
	}
	f.encOpenRet = errUnsupported
	if e, err := NewEncoder(48000, 1, AppAudio); e != nil || !errors.Is(err, ErrUnsupported) {
		t.Errorf("NewEncoder unsupported = %v, %v", e, err)
	}
}

func TestDecoderPaths(t *testing.T) {
	f := &fakeCodec{decH: 9, decOut: []int16{5, 6, 7}}
	installFake(t, f)

	dec, err := NewDecoder(48000, 1)
	if err != nil || dec == nil || dec.handle != 9 {
		t.Fatalf("NewDecoder = %v, %v", dec, err)
	}
	frame := []byte{0xaa, 0xbb}
	out := make([]int16, 960)
	n, err := dec.Decode(frame, out)
	if err != nil || n != 320 {
		t.Fatalf("Decode = %d, %v", n, err)
	}
	if f.decN != 2 || string(f.decData) != "\xaa\xbb" || f.decCap != 960 {
		t.Errorf("Decode args n=%d data=% x cap=%d", f.decN, f.decData, f.decCap)
	}
	if out[0] != 5 || out[2] != 7 {
		t.Errorf("Decode output = %v", out[:3])
	}
	// Empty frame: concealment path passes nil data.
	n, err = dec.Decode(nil, out)
	if err != nil || n != 320 || f.decData != nil {
		t.Errorf("Decode(nil) = %d, %v data=%v", n, err, f.decData)
	}
	// Error code propagates.
	f.decErrCode = -4
	if _, err := dec.Decode(frame, out); !errors.Is(err, ErrInvalidPacket) {
		t.Errorf("Decode error = %v", err)
	}
	f.decErrCode = 0

	// Stereo: capacity is len(pcmOut)/channels.
	dec2, err := NewDecoder(48000, 2)
	if err != nil {
		t.Fatalf("NewDecoder stereo = %v", err)
	}
	if _, err := dec2.Decode(frame, make([]int16, 1920)); err != nil {
		t.Fatalf("Decode stereo = %v", err)
	}
	if f.decCap != 960 {
		t.Errorf("stereo cap = %d, want 960", f.decCap)
	}

	// Close: calls decClose, zeroes handle, maps error; second close closed.
	f.closeCode = -3
	if err := dec.Close(); !errors.Is(err, ErrInternal) {
		t.Errorf("decoder Close = %v", err)
	}
	if f.decClose != 9 || dec.handle != 0 {
		t.Errorf("decClose=%d handle=%d", f.decClose, dec.handle)
	}
	if err := dec.Close(); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("second decoder Close = %v", err)
	}
	if _, err := dec.Decode(frame, out); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("closed Decode = %v", err)
	}
	// NewDecoder failure.
	f.decOpenRet = -5
	if d, err := NewDecoder(48000, 1); d != nil || !errors.Is(err, ErrUnimplemented) {
		t.Errorf("NewDecoder failure = %v, %v", d, err)
	}
}

func TestErrNameAllCodes(t *testing.T) {
	cases := []struct {
		code int32
		want string
	}{
		{0, "OPUS_OK"},
		{-1, "OPUS_BAD_ARG"},
		{-2, "OPUS_BUFFER_TOO_SMALL"},
		{-3, "OPUS_INTERNAL_ERROR"},
		{-4, "OPUS_INVALID_PACKET"},
		{-5, "OPUS_UNIMPLEMENTED"},
		{-6, "OPUS_INVALID_STATE"},
		{-7, "OPUS_ALLOC_FAIL"},
		{0x101, "ESP_ERR_NO_MEM"},
		{0x102, "ESP_ERR_INVALID_ARG"},
		{0x103, "ESP_ERR_INVALID_STATE"},
		{0x106, "ESP_ERR_NOT_SUPPORTED"},
		{0x107, "ESP_ERR_TIMEOUT"},
		{codeBadValue, "OPUS_ERR_BAD_VALUE"},
		{codeUnsupported, "OPUS_ERR_UNSUPPORTED"},
	}
	for _, c := range cases {
		if got := ErrName(c.code); got != c.want {
			t.Errorf("ErrName(%#x) = %q, want %q", c.code, got, c.want)
		}
	}
}

func TestErrFormattingEdges(t *testing.T) {
	if got := ErrName(-99); got != "opus error -99" {
		t.Errorf("ErrName(-99) = %q", got)
	}
	if got := ErrName(0x1234); got != "esp error 0x001234" {
		t.Errorf("ErrName(0x1234) = %q", got)
	}
	if got := ErrText(-99); got != "opus error -99" {
		t.Errorf("ErrText(-99) = %q", got)
	}
	if got := ErrText(0x1234); got != "esp error 0x001234" {
		t.Errorf("ErrText(0x1234) = %q", got)
	}
	if got := itoa(0); got != "0" {
		t.Errorf("itoa(0) = %q", got)
	}
	if got := itoa(-12345); got != "-12345" {
		t.Errorf("itoa(-12345) = %q", got)
	}
	if got := hex6(0xabcdef); got != "abcdef" {
		t.Errorf("hex6 = %q", got)
	}
}
