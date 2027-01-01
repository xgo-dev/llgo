package ota

import (
	"bytes"
	"errors"
	"testing"
)

func TestCRC32AndSelectEntries(t *testing.T) {
	if got := crc32LE([]byte("123456789")); got != 0xD202D277 {
		t.Fatalf("crc32LE(123456789) = %#x, want 0xD202D277", got)
	}
	// Values below were produced by the ESP32-S31 bootloader itself when
	// it seeded otadata from an erased partition.
	if got := otaSelectCRC(1); got != 0x4743989A {
		t.Fatalf("otaSelectCRC(1) = %#x, want 0x4743989A", got)
	}
	seq := uint32(0x01020304)
	var raw [4]byte
	putLe32(raw[:], seq)
	if otaSelectCRC(seq) != crc32LE(raw[:]) {
		t.Fatal("otaSelectCRC mismatch")
	}

	var e otaSelectEntry
	e.otaSeq = 7
	e.otaState = otaImgValid
	e.seqLabel[0] = 0x41
	e.crc = otaSelectCRC(7)
	b := e.encode()
	if le32(b[0:4]) != 7 || b[4] != 0x41 || le32(b[24:28]) != otaImgValid || le32(b[28:32]) != e.crc {
		t.Fatal("entry encoding layout mismatch")
	}
	got := decodeOtaSelectEntry(b[:])
	if got.otaSeq != 7 || got.otaState != otaImgValid || got.crc != e.crc || got.seqLabel != e.seqLabel {
		t.Fatalf("decode mismatch: %+v", got)
	}

	validStates := []uint32{otaImgNew, otaImgPendingVerify, otaImgValid, otaImgUndefined}
	for _, st := range validStates {
		x := otaSelectEntry{otaSeq: 1, otaState: st, crc: otaSelectCRC(1)}
		if !x.valid() {
			t.Errorf("state %d should be valid", st)
		}
	}
	invalid := []otaSelectEntry{
		{otaSeq: 0xFFFFFFFF, otaState: otaImgValid, crc: otaSelectCRC(0xFFFFFFFF)},
		{otaSeq: 1, otaState: otaImgInvalid, crc: otaSelectCRC(1)},
		{otaSeq: 1, otaState: otaImgAborted, crc: otaSelectCRC(1)},
		{otaSeq: 1, otaState: otaImgValid, crc: otaSelectCRC(1) ^ 1},
	}
	for i, x := range invalid {
		if x.valid() {
			t.Errorf("invalid[%d] reported valid", i)
		}
	}

	v1 := otaSelectEntry{otaSeq: 1, otaState: otaImgValid, crc: otaSelectCRC(1)}
	v2 := otaSelectEntry{otaSeq: 2, otaState: otaImgValid, crc: otaSelectCRC(2)}
	bad := otaSelectEntry{otaSeq: 0xFFFFFFFF}
	cases := []struct {
		name string
		in   [2]otaSelectEntry
		want int
	}{
		{"none", [2]otaSelectEntry{bad, bad}, -1},
		{"only 0", [2]otaSelectEntry{v1, bad}, 0},
		{"only 1", [2]otaSelectEntry{bad, v1}, 1},
		{"both 0 higher", [2]otaSelectEntry{v2, v1}, 0},
		{"both 1 higher", [2]otaSelectEntry{v1, v2}, 1},
		{"tie picks 0", [2]otaSelectEntry{v1, v1}, 0},
	}
	for _, tc := range cases {
		if got := selectOtaEntry(&tc.in); got != tc.want {
			t.Errorf("%s: selectOtaEntry = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestFindLayout(t *testing.T) {
	if _, err := FindLayout(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	dev := newOTAFlash(otaTableEntries())
	lay, err := FindLayout(dev)
	if err != nil {
		t.Fatalf("FindLayout: %v", err)
	}
	if !lay.HasOTAData || lay.OTAData.Label != "otadata" || lay.OTAData.Offset != testOTADataOff ||
		lay.OTAData.Size != testOTADataSize || lay.OTAData.Slot != -1 || lay.OTAData.SubType != 0 {
		t.Fatalf("unexpected otadata partition: %+v", lay.OTAData)
	}
	if !lay.HasOTA[0] || lay.OTA[0].Label != "ota_0" || lay.OTA[0].Offset != testOTA0Off ||
		lay.OTA[0].Slot != 0 || lay.OTA[0].SubType != appSubTypeOTA0 {
		t.Fatalf("unexpected ota_0: %+v", lay.OTA[0])
	}
	if !lay.HasOTA[1] || lay.OTA[1].Label != "ota_1" || lay.OTA[1].Offset != testOTA1Off ||
		lay.OTA[1].Slot != 1 || lay.OTA[1].SubType != appSubTypeOTA1 {
		t.Fatalf("unexpected ota_1: %+v", lay.OTA[1])
	}
	if lay.HasFactory {
		t.Fatal("unexpected factory partition")
	}

	dev = newOTAFlash(factoryLayoutEntries())
	lay, err = FindLayout(dev)
	if err != nil {
		t.Fatalf("FindLayout(factory): %v", err)
	}
	if !lay.HasFactory || lay.Factory.Label != "factory" || lay.Factory.Offset != testFactoryOff || lay.Factory.Slot != -1 {
		t.Fatalf("unexpected factory: %+v", lay.Factory)
	}

	// Only ota_1 present.
	dev = newOTAMemOnly([]ptEntry{{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"}})
	lay, err = FindLayout(dev)
	if err != nil {
		t.Fatalf("FindLayout(only ota1): %v", err)
	}
	if lay.HasOTAData || lay.HasFactory || lay.HasOTA[0] || !lay.HasOTA[1] {
		t.Fatalf("unexpected layout: %+v", lay)
	}
	slots, n := lay.otaSlotList()
	if n != 1 || slots[0] != 1 {
		t.Fatalf("otaSlotList = %v, %d", slots, n)
	}
	layEmpty := &Layout{}
	if _, n := layEmpty.otaSlotList(); n != 0 {
		t.Fatalf("empty slot list n = %d", n)
	}

	for _, off := range []uint32{0, 0x20, 0x40, 0x60} {
		dev = newOTAFlash(otaTableEntries())
		dev.failReadOff = testPartTableOff + off
		if _, err := FindLayout(dev); err == nil {
			t.Fatalf("expected partition table read error at +%#x", off)
		}
	}
}

func newOTAMemOnly(entries []ptEntry) *memDev {
	dev := newMemDev(testFlashSize)
	writePartitionTable(dev, entries)
	return dev
}

func TestRunningAndNextUpdate(t *testing.T) {
	cases := []struct {
		name    string
		entries []ptEntry
		setup   func(dev *memDev)
		want    string // partition label or "err"
	}{
		{"initial no factory boots ota_0", otaTableEntries(), nil, "ota_0"},
		{"entry0 seq1 slot0", otaTableEntries(), func(d *memDev) { writeOTASector(d, 0, 1, otaImgValid) }, "ota_0"},
		{"entry0 seq2 slot1", otaTableEntries(), func(d *memDev) { writeOTASector(d, 0, 2, otaImgValid) }, "ota_1"},
		{"entry1 seq2 slot1", otaTableEntries(), func(d *memDev) { writeOTASector(d, 1, 2, otaImgValid) }, "ota_1"},
		{"higher seq wins", otaTableEntries(), func(d *memDev) {
			writeOTASector(d, 0, 1, otaImgValid)
			writeOTASector(d, 1, 3, otaImgValid)
		}, "ota_0"},
		{"invalid state ignored", otaTableEntries(), func(d *memDev) {
			writeOTASector(d, 0, 2, otaImgInvalid)
		}, "ota_0"},
		{"maintenance aborted state ignored", otaTableEntries(), func(d *memDev) {
			writeOTASector(d, 0, 2, otaImgAborted)
			writeOTASector(d, 1, 1, otaImgValid)
		}, "ota_0"},
		{"factory with empty otadata", factoryLayoutEntries(), nil, "factory"},
		{"factory layout valid ota1", factoryLayoutEntries(), func(d *memDev) {
			writeOTASector(d, 0, 2, otaImgNew)
		}, "ota_1"},
		{"factory fallback when no OTA slots", []ptEntry{
			{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
			{ptype: 0, subtype: appSubTypeFactory, offset: testFactoryOff, size: testAppPartSize, label: "factory"},
		}, func(d *memDev) { writeOTASector(d, 0, 2, otaImgValid) }, "factory"},
		{"only ota1 with single slot mapping", []ptEntry{
			{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
			{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"},
		}, func(d *memDev) { writeOTASector(d, 0, 1, otaImgValid) }, "ota_1"},
		{"only ota0 no otadata", []ptEntry{
			{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
		}, nil, "ota_0"},
		{"only ota1 no otadata", []ptEntry{
			{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"},
		}, nil, "ota_1"},
		{"no app partitions", []ptEntry{
			{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
		}, nil, "err"},
		{"no partitions at all", nil, nil, "err"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dev := newOTAMemOnly(tc.entries)
			if tc.setup != nil {
				tc.setup(dev)
			}
			lay, err := FindLayout(dev)
			if err != nil {
				t.Fatal(err)
			}
			p, err := lay.running(dev)
			if tc.want == "err" {
				if !errors.Is(err, ErrNoOTAApp) {
					t.Fatalf("err = %v, want ErrNoOTAApp", err)
				}
				return
			}
			if err != nil || p.Label != tc.want {
				t.Fatalf("running = %+v, %v; want %s", p, err, tc.want)
			}
		})
	}

	// otadata read error surfaces from running.
	dev := newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTADataOff
	lay, _ := FindLayout(dev)
	if _, err := lay.running(dev); err == nil {
		t.Fatal("expected otadata read error")
	}

	// nextUpdate combinations.
	lay, _ = FindLayout(newOTAFlash(otaTableEntries()))
	for _, tc := range []struct {
		running  Partition
		wantSlot int
		wantErr  error
	}{
		{lay.OTA[0], 1, nil},
		{lay.OTA[1], 0, nil},
		{Partition{Slot: -1}, 0, nil},
		{Partition{Slot: 7}, 0, nil},
	} {
		p, err := lay.nextUpdate(tc.running)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("nextUpdate err = %v, want %v", err, tc.wantErr)
			}
			continue
		}
		if err != nil || p.Slot != tc.wantSlot {
			t.Fatalf("nextUpdate = %+v, %v; want slot %d", p, err, tc.wantSlot)
		}
	}
	only1 := &Layout{OTA: [2]Partition{lay.OTA[0], lay.OTA[1]}, HasOTA: [2]bool{false, true}}
	if p, err := only1.nextUpdate(Partition{Slot: -1}); err != nil || p.Slot != 1 {
		t.Fatalf("factory->only ota1 = %+v, %v", p, err)
	}
	if _, err := only1.nextUpdate(Partition{Slot: 1}); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("no inactive err = %v", err)
	}
	if _, err := only1.nextUpdate(Partition{Slot: 0}); err != nil {
		t.Fatalf("slot0->ota1 err = %v", err)
	}
	only0 := &Layout{OTA: [2]Partition{lay.OTA[0]}, HasOTA: [2]bool{true, false}}
	if p, err := only0.nextUpdate(Partition{Slot: -1}); err != nil || p.Slot != 0 {
		t.Fatalf("factory->only ota0 = %+v, %v", p, err)
	}
	if _, err := only0.nextUpdate(Partition{Slot: 0}); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("only0 err = %v", err)
	}
	empty := &Layout{}
	if _, err := empty.nextUpdate(Partition{Slot: -1}); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("empty nextUpdate err = %v", err)
	}

	// Public wrappers.
	dev = newOTAFlash(otaTableEntries())
	writeOTASector(dev, 1, 2, otaImgValid)
	p, err := RunningPartition(dev)
	if err != nil || p.Label != "ota_1" {
		t.Fatalf("RunningPartition = %+v, %v", p, err)
	}
	p, err = NextUpdatePartition(dev)
	if err != nil || p.Label != "ota_0" {
		t.Fatalf("NextUpdatePartition = %+v, %v", p, err)
	}
	if _, err := RunningPartition(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil RunningPartition err = %v", err)
	}
	if _, err := NextUpdatePartition(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil NextUpdatePartition err = %v", err)
	}
	dev.failReadOff = testPartTableOff
	if _, err := RunningPartition(dev); err == nil {
		t.Fatal("expected RunningPartition layout error")
	}
	if _, err := NextUpdatePartition(dev); err == nil {
		t.Fatal("expected NextUpdatePartition layout error")
	}
	dev = newOTAFlash(otaTableEntries())
	dev.failReadOff = testOTADataOff
	if _, err := NextUpdatePartition(dev); err == nil {
		t.Fatal("expected NextUpdatePartition running error")
	}
	// NextUpdatePartition with no slots.
	dev = newOTAMemOnly([]ptEntry{{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"}})
	if _, err := NextUpdatePartition(dev); !errors.Is(err, ErrNoOTAApp) {
		t.Fatalf("NextUpdatePartition no slots err = %v", err)
	}
}

func TestReadWriteOTAData(t *testing.T) {
	p := Partition{Label: "otadata", Offset: testOTADataOff, Size: testOTADataSize}
	if _, err := readOTAData(nil, p); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	dev := newMemDev(testFlashSize)
	dev.sectorSize = 0
	if _, err := readOTAData(dev, p); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("zero sector err = %v", err)
	}
	dev = newMemDev(testFlashSize)
	if _, err := readOTAData(dev, Partition{Offset: testOTADataOff, Size: 4096}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("small partition err = %v", err)
	}
	if _, err := readOTAData(dev, Partition{Offset: 0x100, Size: testOTADataSize}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("misaligned partition err = %v", err)
	}
	if _, err := readOTAData(dev, Partition{Offset: 0xFFFFF000, Size: 0x2000}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("overflow partition err = %v", err)
	}
	writeOTASector(dev, 0, 5, otaImgValid)
	writeOTASector(dev, 1, 6, otaImgNew)
	od, err := readOTAData(dev, p)
	if err != nil {
		t.Fatalf("readOTAData: %v", err)
	}
	if od.entries[0].otaSeq != 5 || od.entries[1].otaSeq != 6 {
		t.Fatalf("entries = %+v", od.entries)
	}
	dev.failReadOff = testOTADataOff + 4096
	if _, err := readOTAData(dev, p); err == nil {
		t.Fatal("expected otadata read failure")
	}
	dev.failReadOff = ^uint32(0)

	// writeEntry validation.
	if err := od.writeEntry(dev, -1, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("idx -1 err = %v", err)
	}
	if err := od.writeEntry(dev, 2, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("idx 2 err = %v", err)
	}
	badSector := newMemDev(testFlashSize)
	badSector.sectorSize = 0
	badOD := &otaData{part: p}
	if err := badOD.writeEntry(badSector, 0, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("zero sector writeEntry err = %v", err)
	}
	badOD = &otaData{part: Partition{Offset: 0x100, Size: testOTADataSize}}
	if err := badOD.writeEntry(dev, 0, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("misaligned writeEntry err = %v", err)
	}
	badOD = &otaData{part: Partition{Offset: 0xFFFFF000, Size: 0x2000}}
	if err := badOD.writeEntry(dev, 0, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("overflow writeEntry err = %v", err)
	}
	badOD = &otaData{part: Partition{Offset: testOTADataOff, Size: 4096}}
	if err := badOD.writeEntry(dev, 0, otaSelectEntry{}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("small writeEntry err = %v", err)
	}

	dev2 := newMemDev(testFlashSize)
	od2, _ := readOTAData(dev2, p)
	dev2.failEraseSec = int64(testOTADataOff / 4096)
	if err := od2.writeEntry(dev2, 0, otaSelectEntry{otaSeq: 1}); err == nil {
		t.Fatal("expected writeEntry erase error")
	}
	dev2.failEraseSec = -1
	dev2.failWriteOff = testOTADataOff
	if err := od2.writeEntry(dev2, 0, otaSelectEntry{otaSeq: 1}); err == nil {
		t.Fatal("expected writeEntry write error")
	}
	dev2.failWriteOff = ^uint32(0)
	e := otaSelectEntry{otaSeq: 3, otaState: otaImgNew, crc: otaSelectCRC(3)}
	if err := od2.writeEntry(dev2, 1, e); err != nil {
		t.Fatalf("writeEntry: %v", err)
	}
	if od2.entries[1].otaSeq != 3 {
		t.Fatalf("od2 entry not updated: %+v", od2.entries[1])
	}
	if dev2.data[testOTADataOff+4096] != 3 {
		t.Fatalf("flash entry not written: %#x", dev2.data[testOTADataOff+4096])
	}
}

func TestSetBootSlot(t *testing.T) {
	dev := newOTAFlash(otaTableEntries())
	lay, _ := FindLayout(dev)
	if _, err := setBootSlot(dev, &Layout{}, 0); !errors.Is(err, ErrNoOTAData) {
		t.Fatalf("no otadata err = %v", err)
	}
	if _, err := setBootSlot(dev, lay, -1); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("slot -1 err = %v", err)
	}
	if _, err := setBootSlot(dev, lay, 2); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("slot 2 err = %v", err)
	}
	missing := &Layout{OTAData: lay.OTAData, HasOTAData: true}
	if _, err := setBootSlot(dev, missing, 0); !errors.Is(err, ErrNoInactiveSlot) {
		t.Fatalf("missing slot err = %v", err)
	}
	if _, err := setBootSlot(nil, lay, 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}

	type checkEntry struct {
		sector int
		seq    uint32
		state  uint32
	}
	cases := []struct {
		name      string
		setup     func(dev *memDev)
		target    int
		wantEntry checkEntry
		unchanged sectorCheck
	}{
		{"initial -> slot 0", nil, 0, checkEntry{0, 1, otaImgNew}, sectorCheck{1, true}},
		{"initial -> slot 1", nil, 1, checkEntry{0, 2, otaImgNew}, sectorCheck{1, true}},
		{"active 0 -> slot 1 writes other sector", func(d *memDev) {
			writeOTASector(d, 0, 1, otaImgValid)
		}, 1, checkEntry{1, 2, otaImgNew}, sectorCheck{0, false}},
		{"active 1 -> slot 0 writes other sector", func(d *memDev) {
			writeOTASector(d, 1, 2, otaImgValid)
		}, 0, checkEntry{0, 3, otaImgNew}, sectorCheck{1, false}},
		{"same slot rewrites active entry", func(d *memDev) {
			writeOTASector(d, 0, 1, otaImgValid)
		}, 0, checkEntry{0, 1, otaImgNew}, sectorCheck{1, true}},
		{"single slot same slot", func(d *memDev) {
			writeOTASector(d, 0, 1, otaImgValid)
		}, 0, checkEntry{0, 1, otaImgNew}, sectorCheck{1, true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newOTAFlash(otaTableEntries())
			if tc.setup != nil {
				tc.setup(d)
			}
			l, err := FindLayout(d)
			if err != nil {
				t.Fatal(err)
			}
			seq, err := setBootSlot(d, l, tc.target)
			if err != nil {
				t.Fatalf("setBootSlot: %v", err)
			}
			if seq != tc.wantEntry.seq {
				t.Fatalf("seq = %d, want %d", seq, tc.wantEntry.seq)
			}
			got := decodeOtaSelectEntry(d.data[testOTADataOff+tc.wantEntry.sector*4096 : testOTADataOff+tc.wantEntry.sector*4096+32])
			if got.otaSeq != tc.wantEntry.seq || got.otaState != tc.wantEntry.state || !got.valid() {
				t.Fatalf("entry = %+v, want %+v", got, tc.wantEntry)
			}
			if tc.unchanged.isFF {
				other := d.data[testOTADataOff+tc.unchanged.sector*4096 : testOTADataOff+tc.unchanged.sector*4096+32]
				if !bytes.Equal(other, bytes.Repeat([]byte{0xFF}, 32)) {
					t.Fatalf("unexpected write to other sector: %x", other)
				}
			}
		})
	}

	// Sequence overflow falls back to slot+1 rather than selecting the
	// invalid 0xFFFFFFFF sequence.
	for _, tc := range []struct {
		activeSeq uint32
		target    int
		wantSeq   uint32
	}{
		{0xFFFFFFFE, 0, 1},
		{0xFFFFFFFD, 1, 0xFFFFFFFE},
	} {
		d := newOTAFlash(otaTableEntries())
		writeOTASector(d, 0, tc.activeSeq, otaImgValid)
		l, _ := FindLayout(d)
		seq, err := setBootSlot(d, l, tc.target)
		if err != nil {
			t.Fatalf("activeSeq %#x: %v", tc.activeSeq, err)
		}
		if seq != tc.wantSeq {
			t.Fatalf("activeSeq %#x: seq = %d, want %d", tc.activeSeq, seq, tc.wantSeq)
		}
	}

	// Active entry that points at the same slot with sequence overflow keeps
	// its sequence.
	d := newOTAFlash(otaTableEntries())
	writeOTASector(d, 0, 0xFFFFFFFE, otaImgValid)
	l, _ := FindLayout(d)
	if p, err := l.running(d); err != nil || p.Slot != 1 {
		t.Fatalf("running overflow slot = %+v, %v", p, err)
	}
	if seq, err := setBootSlot(d, l, 1); err != nil || seq != 0xFFFFFFFE {
		t.Fatalf("same-slot overflow = %d, %v", seq, err)
	}

	// Error propagation.
	d = newOTAFlash(otaTableEntries())
	l, _ = FindLayout(d)
	d.failReadOff = testOTADataOff
	if _, err := setBootSlot(d, l, 0); err == nil {
		t.Fatal("expected setBootSlot read error")
	}
	d = newOTAFlash(otaTableEntries())
	l, _ = FindLayout(d)
	d.failEraseSec = int64(testOTADataOff / 4096)
	if _, err := setBootSlot(d, l, 0); err == nil {
		t.Fatal("expected setBootSlot erase error")
	}

	// Single OTA slot active selection branch.
	single := &Layout{
		OTAData:    lay.OTAData,
		HasOTAData: true,
		OTA:        [2]Partition{lay.OTA[0]},
		HasOTA:     [2]bool{true, false},
	}
	d = newOTAFlash(otaTableEntries())
	if seq, err := setBootSlot(d, single, 0); err != nil || seq != 1 {
		t.Fatalf("single slot setBootSlot = %d, %v", seq, err)
	}
}

type sectorCheck struct {
	sector int
	isFF   bool
}

func TestMarkApp(t *testing.T) {
	dev := newOTAFlash(otaTableEntries())
	// No active selection yet.
	if err := MarkAppValid(dev); !errors.Is(err, ErrNoOTASelection) {
		t.Fatalf("MarkAppValid with no selection err = %v", err)
	}
	// No otadata partition.
	noData := newOTAMemOnly(otaTableEntries()[1:])
	if err := MarkAppValid(noData); !errors.Is(err, ErrNoOTAData) {
		t.Fatalf("MarkAppValid without otadata err = %v", err)
	}
	// Layout read error.
	dev.failReadOff = testPartTableOff
	if err := MarkAppValid(dev); err == nil {
		t.Fatal("expected MarkAppValid layout error")
	}
	dev.failReadOff = ^uint32(0)

	writeOTASector(dev, 0, 1, otaImgNew)
	if err := MarkAppValid(dev); err != nil {
		t.Fatalf("MarkAppValid: %v", err)
	}
	e := decodeOtaSelectEntry(dev.data[testOTADataOff : testOTADataOff+32])
	if e.otaState != otaImgValid || e.otaSeq != 1 || !e.valid() {
		t.Fatalf("after MarkAppValid: %+v", e)
	}
	// Already valid: no flash write.
	writes := dev.writeCount
	if err := MarkAppValid(dev); err != nil {
		t.Fatalf("second MarkAppValid: %v", err)
	}
	if dev.writeCount != writes {
		t.Fatal("MarkAppValid rewrote an already-valid entry")
	}
	if err := MarkAppInvalid(dev); err != nil {
		t.Fatalf("MarkAppInvalid: %v", err)
	}
	e = decodeOtaSelectEntry(dev.data[testOTADataOff : testOTADataOff+32])
	if e.otaState != otaImgInvalid || e.valid() {
		t.Fatalf("after MarkAppInvalid: %+v", e)
	}
	if err := MarkAppInvalid(dev); !errors.Is(err, ErrNoOTASelection) {
		t.Fatalf("MarkAppInvalid after invalidation err = %v", err)
	}

	// Read error and write error propagation.
	dev = newOTAFlash(otaTableEntries())
	writeOTASector(dev, 0, 1, otaImgNew)
	dev.failReadOff = testOTADataOff
	if err := MarkAppValid(dev); err == nil {
		t.Fatal("expected MarkAppValid read error")
	}
	dev = newOTAFlash(otaTableEntries())
	writeOTASector(dev, 0, 1, otaImgNew)
	dev.failEraseSec = int64(testOTADataOff / 4096)
	if err := MarkAppValid(dev); err == nil {
		t.Fatal("expected MarkAppValid write error")
	}
}

func TestSetBootSlotSeqWrap(t *testing.T) {
	// The active entry is at 0xFFFFFFFE (the largest sequence that is not
	// the erased sentinel) and selects slot 1: (seq-1)%2 = 1. The next
	// sequence for slot 0 would be 0xFFFFFFFF, which is reserved, so the
	// numbering restarts at 1 and the old entry is invalidated so the
	// small sequence wins.
	d := newOTAFlash(otaTableEntries())
	writeOTASector(d, 0, 0xFFFFFFFE, otaImgValid)
	lay, err := FindLayout(d)
	if err != nil {
		t.Fatal(err)
	}
	if run, err := lay.running(d); err != nil || run.Slot != 1 {
		t.Fatalf("running before wrap = %+v, %v; want slot 1", run, err)
	}
	seq, err := setBootSlot(d, lay, 0)
	if err != nil {
		t.Fatalf("setBootSlot wrap: %v", err)
	}
	if seq != 1 {
		t.Fatalf("wrapped seq = %d, want 1", seq)
	}
	e0 := decodeOtaSelectEntry(d.data[testOTADataOff:])
	e1 := decodeOtaSelectEntry(d.data[testOTADataOff+4096:])
	if e0.valid() {
		t.Fatalf("old active entry still valid: %+v", e0)
	}
	if !e1.valid() || e1.otaSeq != 1 || e1.otaState != otaImgNew {
		t.Fatalf("new entry = %+v", e1)
	}
	entries := [2]otaSelectEntry{e0, e1}
	if idx := selectOtaEntry(&entries); idx != 1 {
		t.Fatalf("selectOtaEntry = %d, want 1", idx)
	}
	if run, err := lay.running(d); err != nil || run.Slot != 0 {
		t.Fatalf("running after wrap = %+v, %v; want slot 0", run, err)
	}

	// A failure before the old sector is erased keeps the old selection:
	// the new small sequence loses to the huge one, so the board still
	// boots the old slot.
	d2 := newOTAFlash(otaTableEntries())
	writeOTASector(d2, 0, 0xFFFFFFFE, otaImgValid)
	d2.failEraseSec = int64(testOTADataOff / 4096)
	if _, err := setBootSlot(d2, lay, 0); err == nil {
		t.Fatal("expected invalidation erase failure")
	}
	var ent [2]otaSelectEntry
	ent[0] = decodeOtaSelectEntry(d2.data[testOTADataOff:])
	ent[1] = decodeOtaSelectEntry(d2.data[testOTADataOff+4096:])
	if idx := selectOtaEntry(&ent); idx != 0 || ent[0].otaSeq != 0xFFFFFFFE {
		t.Fatalf("torn wrap selected %d (%+v)", idx, ent)
	}

	// One step before the wrap: 0xFFFFFFFD selects slot 0 and the next
	// sequence for slot 1 is 0xFFFFFFFE, still a normal increment.
	d3 := newOTAFlash(otaTableEntries())
	writeOTASector(d3, 0, 0xFFFFFFFD, otaImgValid)
	seq, err = setBootSlot(d3, lay, 1)
	if err != nil || seq != 0xFFFFFFFE {
		t.Fatalf("pre-wrap seq = %d, %v; want 0xFFFFFFFE", seq, err)
	}
}
