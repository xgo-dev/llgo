package ota

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// ESP-IDF partition subtypes used by the OTA layout.
const (
	appSubTypeFactory uint8 = 0x00
	appSubTypeOTA0    uint8 = 0x10
	appSubTypeOTA1    uint8 = 0x11
)

// ESP-IDF OTA image states (esp_ota_img_states_t).
const (
	otaImgNew           uint32 = 0x0
	otaImgPendingVerify uint32 = 0x1
	otaImgValid         uint32 = 0x2
	otaImgInvalid       uint32 = 0x3
	otaImgAborted       uint32 = 0x4
	otaImgUndefined     uint32 = 0xFFFFFFFF
)

const otaSelectEntrySize = 32

// otaSelectEntry mirrors esp_ota_select_entry_t: two copies live in the
// otadata partition, one per 4 KiB sector.
type otaSelectEntry struct {
	otaSeq   uint32
	seqLabel [20]byte
	otaState uint32
	crc      uint32
}

func (e *otaSelectEntry) encode() [otaSelectEntrySize]byte {
	var b [otaSelectEntrySize]byte
	putLe32(b[0:4], e.otaSeq)
	copy(b[4:24], e.seqLabel[:])
	putLe32(b[24:28], e.otaState)
	putLe32(b[28:32], e.crc)
	return b
}

func decodeOtaSelectEntry(b []byte) otaSelectEntry {
	var e otaSelectEntry
	e.otaSeq = le32(b[0:4])
	copy(e.seqLabel[:], b[4:24])
	e.otaState = le32(b[24:28])
	e.crc = le32(b[28:32])
	return e
}

// crc32LE reproduces esp_rom_crc32_le(0xFFFFFFFF, b, len(b)): the ROM
// complements the seed on entry and the result on exit, so with a
// UINT32_MAX seed the reflected shift register starts at zero and only
// the final complement remains. This is not the standard zlib CRC-32 of
// b (that hashes with a 0xFFFFFFFF register start) — the bootloader
// rejects an otadata entry whose crc uses the standard form. Only four
// bytes are hashed here, so the bitwise form keeps the code tiny.
func crc32LE(b []byte) uint32 {
	crc := uint32(0)
	for _, v := range b {
		crc ^= uint32(v)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xEDB88320
			} else {
				crc >>= 1
			}
		}
	}
	return ^crc
}

func otaSelectCRC(seq uint32) uint32 {
	var b [4]byte
	putLe32(b[:], seq)
	return crc32LE(b[:])
}

// valid mirrors bootloader_common_ota_select_valid: the sequence must not be
// erased, the state must not mark the slot unbootable, and the CRC must
// match the sequence number.
func (e *otaSelectEntry) valid() bool {
	if e.otaSeq == 0xFFFFFFFF || e.otaState == otaImgInvalid || e.otaState == otaImgAborted {
		return false
	}
	return e.crc == otaSelectCRC(e.otaSeq)
}

// selectOtaEntry mirrors bootloader_common_get_active_otadata: when both
// copies are valid the higher sequence number wins.
func selectOtaEntry(entries *[2]otaSelectEntry) int {
	v0 := entries[0].valid()
	v1 := entries[1].valid()
	if v0 && v1 {
		if entries[0].otaSeq >= entries[1].otaSeq {
			return 0
		}
		return 1
	}
	if v0 {
		return 0
	}
	if v1 {
		return 1
	}
	return -1
}

// Partition describes one app partition from the ESP-IDF partition table.
// Slot is 0 or 1 for ota_0/ota_1 and -1 for the factory partition.
type Partition struct {
	Label   string
	Offset  uint32
	Size    uint32
	SubType uint8
	Slot    int
}

// Layout describes the OTA-related partitions found in the flash partition
// table at 0x8000.
type Layout struct {
	OTAData    Partition
	HasOTAData bool
	OTA        [2]Partition
	HasOTA     [2]bool
	Factory    Partition
	HasFactory bool
}

// FindLayout scans the partition table for the OTA data partition, the two
// OTA app slots and the optional factory app partition.
func FindLayout(dev Device) (*Layout, error) {
	if dev == nil {
		return nil, ErrInvalidArg
	}
	var lay Layout
	find := func(ptype, subtype uint8, slot int) (Partition, bool, error) {
		fp, ok, err := flash.FindPartition(dev, ptype, subtype, "")
		if err != nil {
			return Partition{}, false, esperr.Wrap("esp/ota: read partition table", err)
		}
		if !ok {
			return Partition{}, false, nil
		}
		return Partition{
			Label:   fp.Label,
			Offset:  fp.Offset,
			Size:    fp.Size,
			SubType: fp.SubType,
			Slot:    slot,
		}, true, nil
	}
	var err error
	if lay.OTAData, lay.HasOTAData, err = find(flash.PartTypeData, flash.PartSubTypeDataOTA, -1); err != nil {
		return nil, err
	}
	if lay.OTA[0], lay.HasOTA[0], err = find(flash.PartTypeApp, appSubTypeOTA0, 0); err != nil {
		return nil, err
	}
	if lay.OTA[1], lay.HasOTA[1], err = find(flash.PartTypeApp, appSubTypeOTA1, 1); err != nil {
		return nil, err
	}
	if lay.Factory, lay.HasFactory, err = find(flash.PartTypeApp, appSubTypeFactory, -1); err != nil {
		return nil, err
	}
	return &lay, nil
}

// otaSlotList returns the present OTA slot indices in order, matching
// ESP-IDF's esp_ota_get_app_partition_count ordering (ota_0, ota_1).
func (lay *Layout) otaSlotList() ([2]int, int) {
	var slots [2]int
	n := 0
	if lay.HasOTA[0] {
		slots[n] = 0
		n++
	}
	if lay.HasOTA[1] {
		slots[n] = 1
		n++
	}
	return slots, n
}

// running derives the partition the bootloader selected: the active
// otadata entry when valid, else factory, else ota_0 (the initial layout
// without factory boots ota_0 and lets the bootloader seed otadata).
func (lay *Layout) running(dev Device) (Partition, error) {
	if lay.HasOTAData {
		od, err := readOTAData(dev, lay.OTAData)
		if err != nil {
			return Partition{}, err
		}
		if idx := selectOtaEntry(&od.entries); idx >= 0 {
			slots, n := lay.otaSlotList()
			if n > 0 {
				slot := slots[(od.entries[idx].otaSeq-1)%uint32(n)]
				if lay.HasOTA[slot] {
					return lay.OTA[slot], nil
				}
			}
		}
	}
	if lay.HasFactory {
		return lay.Factory, nil
	}
	if lay.HasOTA[0] {
		return lay.OTA[0], nil
	}
	if lay.HasOTA[1] {
		return lay.OTA[1], nil
	}
	return Partition{}, ErrNoOTAApp
}

// nextUpdate returns the inactive OTA slot for an update from running.
func (lay *Layout) nextUpdate(running Partition) (Partition, error) {
	switch running.Slot {
	case 0:
		if lay.HasOTA[1] {
			return lay.OTA[1], nil
		}
	case 1:
		if lay.HasOTA[0] {
			return lay.OTA[0], nil
		}
	default:
		if lay.HasOTA[0] {
			return lay.OTA[0], nil
		}
		if lay.HasOTA[1] {
			return lay.OTA[1], nil
		}
	}
	return Partition{}, ErrNoInactiveSlot
}

// RunningPartition reports the partition the current boot selected.
func RunningPartition(dev Device) (Partition, error) {
	lay, err := FindLayout(dev)
	if err != nil {
		return Partition{}, err
	}
	return lay.running(dev)
}

// NextUpdatePartition reports the inactive OTA slot an update would write.
func NextUpdatePartition(dev Device) (Partition, error) {
	lay, err := FindLayout(dev)
	if err != nil {
		return Partition{}, err
	}
	running, err := lay.running(dev)
	if err != nil {
		return Partition{}, err
	}
	return lay.nextUpdate(running)
}

type otaData struct {
	part    Partition
	entries [2]otaSelectEntry
}

func readOTAData(dev Device, p Partition) (*otaData, error) {
	if dev == nil {
		return nil, ErrInvalidArg
	}
	sec := dev.SectorSize()
	if sec == 0 || p.Size < 2*sec || p.Offset%sec != 0 ||
		uint64(p.Offset)+uint64(p.Size) > 1<<32 {
		return nil, esperr.Wrap("esp/ota: otadata layout", ErrInvalidPartition)
	}
	od := &otaData{part: p}
	var b [otaSelectEntrySize]byte
	for i := 0; i < 2; i++ {
		if err := dev.Read(p.Offset+uint32(i)*sec, b[:]); err != nil {
			return nil, esperr.Wrap("esp/ota: read otadata", err)
		}
		od.entries[i] = decodeOtaSelectEntry(b[:])
	}
	return od, nil
}

func (od *otaData) writeEntry(dev Device, idx int, e otaSelectEntry) error {
	sec := dev.SectorSize()
	if sec == 0 || idx < 0 || idx > 1 || od.part.Offset%sec != 0 ||
		od.part.Size < 2*sec || uint64(od.part.Offset)+uint64(od.part.Size) > 1<<32 {
		return esperr.Wrap("esp/ota: otadata layout", ErrInvalidPartition)
	}
	sectorIdx := od.part.Offset/sec + uint32(idx)
	if err := dev.EraseSector(sectorIdx); err != nil {
		return esperr.Wrap("esp/ota: erase otadata", err)
	}
	b := e.encode()
	if err := dev.Write(od.part.Offset+uint32(idx)*sec, b[:]); err != nil {
		return esperr.Wrap("esp/ota: write otadata", err)
	}
	od.entries[idx] = e
	return nil
}

// setBootSlot writes a new otadata entry selecting the target OTA slot and
// marking it NEW. The entry is placed in the sector whose sequence number is
// currently not active, so a torn write can only lose the new selection and
// the previous slot stays bootable.
func setBootSlot(dev Device, lay *Layout, targetSlot int) (uint32, error) {
	if !lay.HasOTAData {
		return 0, ErrNoOTAData
	}
	if targetSlot < 0 || targetSlot > 1 || !lay.HasOTA[targetSlot] {
		return 0, ErrNoInactiveSlot
	}
	od, err := readOTAData(dev, lay.OTAData)
	if err != nil {
		return 0, err
	}
	activeIdx := selectOtaEntry(&od.entries)
	idx := 0
	seq := uint32(targetSlot) + 1
	wrap := false
	if activeIdx >= 0 {
		active := od.entries[activeIdx]
		slots, n := lay.otaSlotList()
		activeSlot := -1
		if n > 0 {
			activeSlot = slots[(active.otaSeq-1)%uint32(n)]
		}
		if activeSlot == targetSlot {
			idx = activeIdx
			seq = active.otaSeq
		} else {
			idx = 1 - activeIdx
			// Smallest sequence above active.otaSeq whose slot is
			// targetSlot: (seq-1) % n == targetSlot. The target slot's
			// presence was checked above, so n > 0.
			base := uint64((targetSlot + 1) % n)
			seq64 := base
			if seq64 <= uint64(active.otaSeq) {
				seq64 = base + ((uint64(active.otaSeq)-base)/uint64(n)+1)*uint64(n)
			}
			if seq64 >= 0xFFFFFFFF {
				// 0xFFFFFFFF is the erased-entry sentinel, so the
				// sequence cannot grow past 0xFFFFFFFE. Restart the
				// numbering at the target slot's base value instead: the
				// old active entry still has the larger sequence until it
				// is invalidated below, so a torn wrap keeps booting the
				// old slot.
				wrap = true
				seq = uint32(targetSlot) + 1
			} else {
				seq = uint32(seq64)
			}
		}
	}
	var e otaSelectEntry
	for i := range e.seqLabel {
		e.seqLabel[i] = 0xFF
	}
	e.otaSeq = seq
	e.otaState = otaImgNew
	e.crc = otaSelectCRC(seq)
	if err := od.writeEntry(dev, idx, e); err != nil {
		return 0, err
	}
	if wrap {
		// The new small sequence only wins once the old active entry is
		// gone: rewrite its sector as the erased entry (all 0xFF, which
		// valid() rejects). A power loss before that sector is erased
		// leaves the old selection active; after it is erased the new
		// entry is the only valid one.
		var dead [otaSelectEntrySize]byte
		for i := range dead {
			dead[i] = 0xFF
		}
		if err := od.writeEntry(dev, activeIdx, decodeOtaSelectEntry(dead[:])); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

func markApp(dev Device, state uint32) error {
	lay, err := FindLayout(dev)
	if err != nil {
		return err
	}
	if !lay.HasOTAData {
		return ErrNoOTAData
	}
	od, err := readOTAData(dev, lay.OTAData)
	if err != nil {
		return err
	}
	idx := selectOtaEntry(&od.entries)
	if idx < 0 {
		return ErrNoOTASelection
	}
	e := od.entries[idx]
	if e.otaState == state {
		return nil
	}
	e.otaState = state
	e.crc = otaSelectCRC(e.otaSeq)
	return od.writeEntry(dev, idx, e)
}

// MarkAppValid confirms the running OTA app (cancels bootloader rollback).
// Call it once the new firmware has proven it can run.
func MarkAppValid(dev Device) error { return markApp(dev, otaImgValid) }

// MarkAppInvalid marks the running OTA app as non-bootable; on the next
// reset the bootloader falls back to the other OTA slot (when rollback is
// enabled and the previous slot is still valid).
func MarkAppInvalid(dev Device) error { return markApp(dev, otaImgInvalid) }
