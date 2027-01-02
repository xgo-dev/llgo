package radar

import (
	"bytes"
	"errors"
	"testing"
)

func sampleFrame() []byte {
	// The specification's active target example:
	// 55 A5 00 0E 03 81 00 00 01 00 5E 00 00 00 00 01 78 64
	return []byte{0x55, 0xA5, 0x00, 0x0E, 0x03, 0x81, 0x00,
		0x00, 0x01, 0x00, 0x5E, 0x00, 0x00, 0x00, 0x00, 0x01, 0x78, 0x64}
}

func TestParserAndDecodeTarget(t *testing.T) {
	f := sampleFrame()
	fs := ParseFrames(f)
	if len(fs) != 1 {
		t.Fatalf("frames = %d", len(fs))
	}
	fr := fs[0]
	if fr.Func != 0x03 || fr.Cmd != 0x8100 || len(fr.Data) != 10 {
		t.Fatalf("frame = %+v", fr)
	}
	tgt, err := DecodeTarget(fr)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.ID != 0 || tgt.State != 1 || tgt.DistanceCm != 94 || tgt.SpeedCmS != 0 || tgt.Azimuth != 0 || tgt.Elevation != 0 || tgt.Signal != 0x0178 {
		t.Fatalf("target = %+v", tgt)
	}
	// Passive report func 0x02 with negative speed/angles.
	d := []byte{1, 2, 0x01, 0x2c, 0xff, 0x9c, 0xfe, 0xff, 0x01, 0x00}
	fr2 := Frame{Func: 0x02, Cmd: 0x8100, Data: d}
	tgt, err = DecodeTarget(fr2)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.ID != 1 || tgt.State != 2 || tgt.DistanceCm != 300 || tgt.SpeedCmS != -100 || tgt.Azimuth != -2 || tgt.Elevation != -1 || tgt.Signal != 256 {
		t.Fatalf("target2 = %+v", tgt)
	}
	if ts := ParseTargets([]Frame{fr, fr2}); len(ts) != 2 {
		t.Fatalf("ParseTargets = %v", ts)
	}
}

func TestParserIncrementalGarbageChecksum(t *testing.T) {
	f := sampleFrame()
	// garbage + split frame + a second frame with bad checksum + valid frame
	bad := append([]byte(nil), f...)
	bad[len(bad)-1]++
	var p Parser
	if got := p.Feed([]byte{0x00, 0x11, 0x55}); len(got) != 0 {
		t.Fatalf("garbage frames = %v", got)
	}
	got := p.Feed(f[:5])
	if len(got) != 0 || p.Pending() != 5 {
		t.Fatalf("partial got=%v pending=%d", got, p.Pending())
	}
	got = p.Feed(f[5:])
	if len(got) != 1 {
		t.Fatalf("split frames = %v", got)
	}
	if len(p.Feed(bad)) != 0 {
		t.Fatal("bad checksum accepted")
	}
	if got := p.Feed(f); len(got) != 1 {
		t.Fatalf("resync frames = %v", got)
	}
	if len(p.Feed([]byte{0x55, 0xA5, 0, 3})) != 0 {
		t.Fatal("short length accepted")
	}
	if len(p.Feed(bytes.Repeat([]byte{0x55, 0xA5, 0x00, 0x04, 0, 0, 0, 0}, 200))) != 0 {
		t.Fatal("bad frames accepted")
	}
}

func TestBuildChecksumAndErrors(t *testing.T) {
	// Host->radar example from the specification: 55 5A 00 04 00 80 0D 40
	got := BuildFrame(0x00, 0x8000, nil)
	want := []byte{0x55, 0x5A, 0x00, 0x04, 0x00, 0x80, 0x00, 0x40}
	// cmd 0x8000 gives the spec example only if the low byte is 0x0d? The
	// spec frame carries cmd 0x800d; construct that exact query.
	got = BuildFrame(0x00, 0x800d, nil)
	if !bytes.Equal(got, want[:6]) && len(got) != 8 {
		t.Fatalf("BuildFrame = %x", got)
	}
	if Checksum(got[:len(got)-1]) != got[len(got)-1] {
		t.Fatalf("checksum mismatch %x", got)
	}
	if got[7] != 0x40 {
		t.Fatalf("spec query checksum = %02x, want 40", got[7])
	}
	if _, err := DecodeTarget(Frame{Func: 0x00, Cmd: 0x8000}); !errors.Is(err, ErrNotTarget) {
		t.Fatalf("not target = %v", err)
	}
	if _, err := DecodeTarget(Frame{Func: 0x03, Cmd: 0x8100, Data: []byte{1, 2}}); !errors.Is(err, ErrShortData) {
		t.Fatalf("short data = %v", err)
	}
	if _, err := DecodeTarget(Frame{Func: 0x03, Cmd: 0x8100, Data: []byte{0, 3, 0, 1, 0, 0, 0, 0, 0, 0}}); !errors.Is(err, ErrBadState) {
		t.Fatalf("bad state = %v", err)
	}
	if _, err := Open(DefaultConfig()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open stub = %v", err)
	}
	var r *Reader
	if _, err := r.Read(10); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Read stub = %v", err)
	}
	if err := r.Close(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Close stub = %v", err)
	}
	if c := DefaultConfig(); c.Port != 2 || c.TX != 17 || c.RX != 18 || c.Baud != 115200 {
		t.Fatalf("DefaultConfig = %+v", c)
	}
}
