package ota

import (
	"bytes"
	"errors"
	"sync"
	"testing"
)

func okResponse(img []byte) []byte {
	return buildHTTPResponse("200 OK", []string{"Content-Length: " + itoa(len(img))}, img)
}

func TestDefaultDeviceHost(t *testing.T) {
	dev, err := DefaultDevice()
	if err == nil || dev != nil {
		t.Fatalf("DefaultDevice on host = %v, %v; want error", dev, err)
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("DefaultDevice err = %v, want ErrUnsupported", err)
	}
}

func TestGetStatus(t *testing.T) {
	dev := newOTAFlash(otaTableEntries())
	img := defaultImage()
	copy(dev.data[testOTA0Off:], img.data)
	st, err := GetStatus(dev)
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if st.Running.Label != "ota_0" || st.ActiveOTAData != -1 || !st.HasRunningDesc ||
		st.RunningDesc.Version != "1.0.0" || !st.HasTarget || st.Target.Label != "ota_1" {
		t.Fatalf("unexpected status: %+v", st)
	}

	writeOTASector(dev, 0, 1, otaImgValid)
	st, err = GetStatus(dev)
	if err != nil {
		t.Fatalf("GetStatus(active): %v", err)
	}
	if st.ActiveOTAData != 0 || st.OTASeq != 1 || st.OTAState != otaImgValid || st.Running.Label != "ota_0" {
		t.Fatalf("unexpected active status: %+v", st)
	}

	// Blank running partition: no descriptor, no target in a one-slot layout.
	one := newOTAMemOnly([]ptEntry{
		{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
		{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
	})
	st, err = GetStatus(one)
	if err != nil {
		t.Fatalf("GetStatus(one): %v", err)
	}
	if st.HasRunningDesc || st.HasTarget || st.Running.Label != "ota_0" {
		t.Fatalf("unexpected one-slot status: %+v", st)
	}

	if _, err := GetStatus(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil GetStatus err = %v", err)
	}
	// Layout error.
	dev.failReadOff = testPartTableOff
	if _, err := GetStatus(dev); err == nil {
		t.Fatal("expected layout error")
	}
	// Running error.
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTADataOff
	if _, err := GetStatus(dev); err == nil {
		t.Fatal("expected running error")
	}
	// Descriptor read error.
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTA0Off + imageHeaderSize + segmentHeaderSize
	if _, err := GetStatus(dev); err == nil {
		t.Fatal("expected desc error")
	}
	// otadata read error after a successful running selection and
	// descriptor read: the second pass over otadata fails.
	flaky := &failOTADataReadDev{memDev: newOTAFlash(otaTableEntries())}
	copy(flaky.data[testOTA0Off:], img.data)
	if _, err := GetStatus(flaky); err == nil {
		t.Fatal("expected otadata error")
	}
	// Running from factory with no active otadata.
	fdev := newOTAFlash(factoryLayoutEntries())
	copy(fdev.data[testFactoryOff:], img.data)
	st, err = GetStatus(fdev)
	if err != nil {
		t.Fatalf("GetStatus(factory): %v", err)
	}
	if st.Running.Label != "factory" || !st.HasTarget || st.Target.Label != "ota_0" {
		t.Fatalf("unexpected factory status: %+v", st)
	}
}

func TestUpdateSuccess(t *testing.T) {
	dev := newOTAFlash(otaTableEntries())
	v1 := defaultImage()
	copy(dev.data[testOTA0Off:], v1.data)
	s := defaultImgSpec()
	s.version = "2.0.0"
	v2 := buildImage(s)
	conn := &fakeConn{data: okResponse(v2.data)}
	recs := queueDial(t, conn)

	cfg := &Config{TimeoutMs: 1234, IOTimeoutMs: 4321}
	res, err := Update(dev, "http://example.com:8080/fw/app.bin?x=1", cfg)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if res.Running.Label != "ota_0" || res.Target.Label != "ota_1" || res.BootSeq != 2 ||
		res.Image.AppDesc.Version != "2.0.0" || res.Image.Length != uint32(len(v2.data)) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(*recs) != 1 {
		t.Fatalf("dials = %d, want 1", len(*recs))
	}
	rec := (*recs)[0]
	if rec.scheme != "http" || rec.host != "example.com" || rec.port != 8080 ||
		rec.timeout != 1234 || rec.tlsCfg != nil {
		t.Fatalf("unexpected dial record: %+v", rec)
	}
	if !conn.closed {
		t.Fatal("connection not closed")
	}
	req := string(conn.writeBuf)
	wantReq := "GET /fw/app.bin?x=1 HTTP/1.1\r\nHost: example.com:8080\r\nUser-Agent: llgo-ota\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if req != wantReq {
		t.Fatalf("request = %q, want %q", req, wantReq)
	}
	if len(conn.deadlines) == 0 || conn.deadlines[0] != 4321 {
		t.Fatalf("deadlines = %v, want 4321", conn.deadlines)
	}
	if !bytes.Equal(dev.data[testOTA1Off:testOTA1Off+uint32(len(v2.data))], v2.data) {
		t.Fatal("new image not written to ota_1")
	}
	// Running slot untouched, otadata selects ota_1 with seq 2 NEW.
	if !bytes.Equal(dev.data[testOTA0Off:testOTA0Off+uint32(len(v1.data))], v1.data) {
		t.Fatal("running partition was modified")
	}
	e := decodeOtaSelectEntry(dev.data[testOTADataOff : testOTADataOff+32])
	if e.otaSeq != 2 || e.otaState != otaImgNew || !e.valid() {
		t.Fatalf("otadata entry = %+v", e)
	}
	// The otadata selection now points at ota_1 for the next boot.
	if p, err := RunningPartition(dev); err != nil || p.Label != "ota_1" {
		t.Fatalf("RunningPartition after switch = %+v, %v", p, err)
	}

	// Second update from slot 1 (active selection seq 2) targets ota_0 and
	// advances the sequence in the inactive otadata sector.
	s.version = "3.0.0"
	v3 := buildImage(s)
	dev2 := newOTAFlash(otaTableEntries())
	copy(dev2.data[testOTA1Off:], v2.data)
	writeOTASector(dev2, 0, 2, otaImgValid)
	conn2 := &fakeConn{data: okResponse(v3.data)}
	queueDial(t, conn2)
	res, err = Update(dev2, "http://example.com/fw.bin", nil)
	if err != nil {
		t.Fatalf("Update from ota_1: %v", err)
	}
	if res.Running.Label != "ota_1" || res.Target.Label != "ota_0" || res.BootSeq != 3 {
		t.Fatalf("unexpected second result: %+v", res)
	}
	e = decodeOtaSelectEntry(dev2.data[testOTADataOff+4096 : testOTADataOff+4096+32])
	if e.otaSeq != 3 || e.otaState != otaImgNew || !e.valid() {
		t.Fatalf("second otadata entry = %+v", e)
	}
	// Default config timeouts reach the dial and the connection deadline.
	recs = queueDial(t, &fakeConn{data: okResponse(v3.data)})
	dev3 := newOTAFlash(otaTableEntries())
	copy(dev3.data[testOTA0Off:], v1.data)
	if _, err := Update(dev3, "http://example.com/fw.bin", &Config{TimeoutMs: -1, IOTimeoutMs: -1}); err != nil {
		t.Fatalf("Update defaults: %v", err)
	}
	if (*recs)[0].timeout != defaultTimeoutMs {
		t.Fatalf("default dial timeout = %d", (*recs)[0].timeout)
	}
}

func TestUpdateRunningWithoutImage(t *testing.T) {
	// Running slot has no image header/descriptor: chip and SPI mode checks
	// are skipped and the update still succeeds.
	dev := newOTAFlash(otaTableEntries())
	v2 := defaultImage()
	conn := &fakeConn{data: okResponse(v2.data)}
	queueDial(t, conn)
	res, err := Update(dev, "http://example.com/fw.bin", nil)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if res.Target.Label != "ota_1" || res.BootSeq != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Factory layout: target is ota_0 and the initial otadata seq is 1.
	fdev := newOTAFlash(factoryLayoutEntries())
	fv1 := defaultImage()
	copy(fdev.data[testFactoryOff:], fv1.data)
	queueDial(t, &fakeConn{data: okResponse(v2.data)})
	res, err = Update(fdev, "http://example.com/fw.bin", nil)
	if err != nil {
		t.Fatalf("Update from factory: %v", err)
	}
	if res.Running.Label != "factory" || res.Target.Label != "ota_0" || res.BootSeq != 1 {
		t.Fatalf("unexpected factory result: %+v", res)
	}
}

func TestUpdateErrors(t *testing.T) {
	v2 := defaultImage().data

	if _, err := Update(nil, "http://example.com/fw.bin", nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	// Layout error.
	dev := newOTAFlash(otaTableEntries())
	dev.failReadOff = testPartTableOff
	if _, err := Update(dev, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected layout error")
	}
	// Running error.
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTADataOff
	if _, err := Update(dev, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected running error")
	}
	// No inactive slot.
	one := newOTAMemOnly([]ptEntry{
		{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
		{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
	})
	if _, err := Update(one, "http://example.com/fw.bin", nil); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("no inactive slot err = %v", err)
	}
	// Sink geometry error.
	badSector := newOTAFlash(otaTableEntries())
	copy(badSector.data[testOTA0Off:], defaultImage().data)
	badSector.sectorSize = 0
	// FindLayout/readOTAData also reject sector size 0 via otadata layout;
	// use a device whose otadata partition is missing so FindLayout never
	// touches the sector size and newFlashSink rejects the target.
	badSector = newOTAMemOnly([]ptEntry{
		{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
		{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"},
	})
	badSector.sectorSize = 0
	if _, err := Update(badSector, "http://example.com/fw.bin", nil); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("sink geometry err = %v", err)
	}
	// Running header read error.
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTA0Off
	if _, err := Update(dev, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected header read error")
	}
	// Running descriptor read error.
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTA0Off + imageHeaderSize + segmentHeaderSize
	if _, err := Update(dev, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected descriptor read error")
	}
	// Download errors leave otadata untouched.
	base := newOTAFlash(otaTableEntries())
	copy(base.data[testOTA0Off:], defaultImage().data)
	checkOTADataUntouched := func(t *testing.T, d *memDev) {
		t.Helper()
		for i := 0; i < testOTADataSize; i++ {
			if d.data[testOTADataOff+i] != 0xFF {
				t.Fatalf("otadata modified at +%#x", i)
			}
		}
	}
	// Dial error.
	overrideDial(t, func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
		return nil, errors.New("dial boom")
	})
	d := cloneMemDev(base)
	if _, err := Update(d, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected dial error")
	}
	checkOTADataUntouched(t, d)
	// HTTP status error.
	d = cloneMemDev(base)
	queueDial(t, &fakeConn{data: buildHTTPResponse("404 Not Found", []string{"Content-Length: 0"}, nil)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrHTTPStatus) {
		t.Fatalf("status err = %v", err)
	}
	checkOTADataUntouched(t, d)
	// Truncated image: parser writes some bytes then fails; no boot switch.
	d = cloneMemDev(base)
	trunc := v2[:len(v2)-10]
	queueDial(t, &fakeConn{data: buildHTTPResponse("200 OK", []string{"Content-Length: " + itoa(len(trunc))}, trunc)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrShortRead) {
		t.Fatalf("truncated err = %v", err)
	}
	checkOTADataUntouched(t, d)
	// Chip mismatch against the running image.
	d = cloneMemDev(base)
	s := defaultImgSpec()
	s.chipID = 9
	wrongChip := buildImage(s).data
	queueDial(t, &fakeConn{data: okResponse(wrongChip)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrChipMismatch) {
		t.Fatalf("chip mismatch err = %v", err)
	}
	checkOTADataUntouched(t, d)
	// SPI flash mode mismatch against the running descriptor.
	d = cloneMemDev(base)
	s = defaultImgSpec()
	s.descSPIMode = 1
	wrongMode := buildImage(s).data
	queueDial(t, &fakeConn{data: okResponse(wrongMode)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrFlashModeMismatch) {
		t.Fatalf("spi mode mismatch err = %v", err)
	}
	checkOTADataUntouched(t, d)
	// SPI flash mode mismatch in the image header (the descriptor agrees
	// with the running image): the bootloader programs flash from the
	// header, so the header byte must match too.
	d = cloneMemDev(base)
	s = defaultImgSpec()
	s.spiMode = 3
	wrongHdrMode := buildImage(s).data
	queueDial(t, &fakeConn{data: okResponse(wrongHdrMode)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrFlashModeMismatch) {
		t.Fatalf("spi header mode mismatch err = %v", err)
	}
	checkOTADataUntouched(t, d)

	// Read-back parse failure: corrupt the final hash bytes once written.
	d = cloneMemDev(base)
	d.afterWrite = func(dev *memDev, off uint32, n int) {
		if off == testOTA1Off+uint32(len(v2))-imageHashSize {
			dev.data[off] ^= 0xFF
		}
	}
	queueDial(t, &fakeConn{data: okResponse(v2)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected read-back verify error")
	}
	checkOTADataUntouched(t, d)

	// Read-back mismatch: replace the written image with another valid
	// image of the same length, so parsing succeeds but the SHA differs.
	s = defaultImgSpec()
	s.version = "2.0.1"
	alt := buildImage(s)
	if len(alt.data) != len(v2) {
		t.Fatalf("alt image length %d != %d", len(alt.data), len(v2))
	}
	d = cloneMemDev(base)
	d.afterWrite = func(dev *memDev, off uint32, n int) {
		if off == testOTA1Off+uint32(len(v2))-imageHashSize {
			copy(dev.data[testOTA1Off:], alt.data)
		}
	}
	queueDial(t, &fakeConn{data: okResponse(v2)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); !errors.Is(err, ErrVerifyFailed) {
		t.Fatalf("read-back mismatch err = %v", err)
	}
	checkOTADataUntouched(t, d)

	// setBootSlot failure after a successful write/read-back.
	d = cloneMemDev(base)
	d.failEraseSec = int64(testOTADataOff / SectorSize4096)
	queueDial(t, &fakeConn{data: okResponse(v2)})
	if _, err := Update(d, "http://example.com/fw.bin", nil); err == nil {
		t.Fatal("expected setBootSlot error")
	}
}

func cloneMemDev(d *memDev) *memDev {
	c := *d
	c.data = append([]byte(nil), d.data...)
	c.afterWrite = nil
	c.failReadOff = ^uint32(0)
	c.failWriteOff = ^uint32(0)
	c.failEraseSec = -1
	return &c
}

func TestUpdateAndRestart(t *testing.T) {
	if err := UpdateAndRestart(nil, "http://example.com/fw.bin", nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	if err := UpdateAndRestart(newOTAFlash(otaTableEntries()), "bad", nil); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("bad URL err = %v", err)
	}
	dev := newOTAFlash(otaTableEntries())
	copy(dev.data[testOTA0Off:], defaultImage().data)
	queueDial(t, &fakeConn{data: okResponse(defaultImage().data)})
	// On host Restart is the stub, so a successful update ends in
	// ErrUnsupported.
	if err := UpdateAndRestart(dev, "http://example.com/fw.bin", nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("UpdateAndRestart host err = %v", err)
	}
	// The update itself did switch the boot slot before the restart call.
	e := decodeOtaSelectEntry(dev.data[testOTADataOff : testOTADataOff+32])
	if e.otaSeq != 2 || !e.valid() {
		t.Fatalf("otadata entry = %+v", e)
	}
}

// failOTADataReadDev fails the second read of the otadata partition while
// letting the running-selection read pass.
type failOTADataReadDev struct {
	*memDev
	reads int
}

func (d *failOTADataReadDev) Read(offset uint32, dst []byte) error {
	if offset == testOTADataOff {
		d.reads++
		if d.reads == 2 {
			return errors.New("injected second otadata read failure")
		}
	}
	return d.memDev.Read(offset, dst)
}

// TestUpdateSerialised runs two Update calls concurrently on the same
// device: Update holds a package-wide mutex, so the second waits for the
// first and sees the slot the first selected (without the lock both would
// write the same inactive slot and race on the flash contents).
func TestUpdateSerialised(t *testing.T) {
	base := newOTAFlash(otaTableEntries())
	copy(base.data[testOTA0Off:], defaultImage().data)
	dev := cloneMemDev(base)
	img := defaultImage().data

	var mu sync.Mutex
	dials := 0
	overrideDial(t, func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		return &fakeConn{data: okResponse(img)}, nil
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = Update(dev, "http://example.com/fw.bin", nil)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Update %d: %v", i, err)
		}
	}
	mu.Lock()
	gotDials := dials
	mu.Unlock()
	if gotDials != 2 {
		t.Fatalf("dials = %d, want 2", gotDials)
	}
	// The first update selected slot 1 (seq 2) and the second, running from
	// slot 1, selected slot 0 (seq 3).
	e0 := decodeOtaSelectEntry(dev.data[testOTADataOff:])
	e1 := decodeOtaSelectEntry(dev.data[testOTADataOff+4096:])
	if !e0.valid() || e0.otaSeq != 2 || !e1.valid() || e1.otaSeq != 3 {
		t.Fatalf("otadata after two updates: %+v %+v", e0, e1)
	}
	entries := [2]otaSelectEntry{e0, e1}
	if idx := selectOtaEntry(&entries); idx != 1 {
		t.Fatalf("active otadata = %d, want 1", idx)
	}
}
