package ota

import (
	"bytes"
	"errors"
	"testing"
)

type sinkFunc func([]byte) error

func (f sinkFunc) Write(p []byte) error { return f(p) }

func TestMemSinkChunksAndLimit(t *testing.T) {
	limit := 3*memSinkChunkSize + 17
	m := &memSink{limit: uint64(limit)}
	var want []byte
	for i := 0; len(want)+41 <= limit; i++ {
		p := bytes.Repeat([]byte{byte(i)}, 41)
		want = append(want, p...)
		if err := m.Write(p); err != nil {
			t.Fatalf("Write(%d): %v", i, err)
		}
	}
	if err := m.Write(nil); err != nil {
		t.Fatalf("Write(nil): %v", err)
	}
	if m.length != uint64(len(want)) {
		t.Fatalf("length = %d, want %d", m.length, len(want))
	}
	if len(m.chunks) < 2 || len(m.chunks[0]) != memSinkChunkSize {
		t.Fatalf("chunking failed: %d chunks, first len %d", len(m.chunks), len(m.chunks[0]))
	}
	var got []byte
	writes := 0
	sink := sinkFunc(func(p []byte) error {
		writes++
		got = append(got, p...)
		return nil
	})
	if err := m.writeTo(sink); err != nil {
		t.Fatalf("writeTo: %v", err)
	}
	if writes != len(m.chunks) || !bytes.Equal(got, want) {
		t.Fatalf("replay mismatch: writes=%d chunks=%d len=%d want=%d", writes, len(m.chunks), len(got), len(want))
	}
	rem := limit - len(want)
	if err := m.Write(make([]byte, rem+1)); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("limit err = %v, want ErrImageTooLarge", err)
	}
	if m.length != uint64(len(want)) {
		t.Fatalf("length changed on rejected write: %d", m.length)
	}
	if rem > 0 {
		if err := m.Write(make([]byte, rem)); err != nil {
			t.Fatalf("Write remaining %d: %v", rem, err)
		}
		want = append(want, make([]byte, rem)...)
	}

	// writeTo stops at the first sink error.
	boom := errors.New("boom")
	n := 0
	err := m.writeTo(sinkFunc(func(p []byte) error {
		n++
		return boom
	}))
	if !errors.Is(err, boom) || n != 1 {
		t.Fatalf("writeTo error = %v after %d writes", err, n)
	}
}

func TestUpdateStagedPath(t *testing.T) {
	prev := bufferUpdate
	bufferUpdate = true
	defer func() { bufferUpdate = prev }()

	dev := newOTAFlash(otaTableEntries())
	v1 := defaultImage()
	copy(dev.data[testOTA0Off:], v1.data)
	s := defaultImgSpec()
	s.version = "2.0.0"
	v2 := buildImage(s)
	conn := &fakeConn{data: okResponse(v2.data)}
	queueDial(t, conn)

	res, err := Update(dev, "http://example.com/fw.bin", nil)
	if err != nil {
		t.Fatalf("Update staged: %v", err)
	}
	if res.Running.Label != "ota_0" || res.Target.Label != "ota_1" || res.BootSeq != 2 ||
		res.Image.Length != uint32(len(v2.data)) {
		t.Fatalf("unexpected staged result: %+v", res)
	}
	if !bytes.Equal(dev.data[testOTA1Off:testOTA1Off+uint32(len(v2.data))], v2.data) {
		t.Fatal("staged image not written to ota_1")
	}
	if !conn.closed {
		t.Fatal("connection not closed")
	}

	// A corrupted staged image must fail before any flash erase/write.
	bad := newOTAFlash(otaTableEntries())
	copy(bad.data[testOTA0Off:], v1.data)
	corrupt := append([]byte(nil), v2.data...)
	corrupt[len(corrupt)-1] ^= 0xFF
	queueDial(t, &fakeConn{data: okResponse(corrupt)})
	if _, err := Update(bad, "http://example.com/fw.bin", nil); !errors.Is(err, ErrBadImage) {
		t.Fatalf("corrupt staged err = %v, want ErrBadImage", err)
	}
	if bad.eraseCount != 0 || bad.writeCount != 0 {
		t.Fatalf("corrupt staged touched flash: erase=%d write=%d", bad.eraseCount, bad.writeCount)
	}
	if !bytes.Equal(bad.data[testOTA0Off:testOTA0Off+uint32(len(v1.data))], v1.data) {
		t.Fatal("corrupt staged modified running slot")
	}
}
