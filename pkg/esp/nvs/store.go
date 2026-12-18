package nvs

import (
	"sync"

	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// le16/le32/le64 and the put* family are local little-endian shims. The
// stdlib encoding/binary package is deliberately not imported here: it drags
// reflect (and reflect drags ~86 KiB of unicode case tables) into every
// bare-metal image that mounts the store - see esperr's dependency note.
func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }
func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
func le64(b []byte) uint64 {
	return uint64(le32(b)) | uint64(le32(b[4:]))<<32
}
func putLe16(b []byte, v uint16) { b[0] = byte(v); b[1] = byte(v >> 8) }
func putLe32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}
func putLe64(b []byte, v uint64) {
	putLe32(b, uint32(v))
	putLe32(b[4:], uint32(v>>32))
}

// ESP-IDF NVS v2 on-disk format constants (matches nvs_constants.h / nvs.h).
const (
	pageSize     = 4096
	entrySize    = 32
	entryCount   = 126
	headerOff    = 0
	bitmapOff    = 32
	entriesOff   = 64
	maxChunkData = (entryCount - 1) * entrySize // 4000 bytes per single page chunk

	nvsVersionV2 = 0xFE

	pageStateUninit  uint32 = 0xFFFFFFFF
	pageStateActive  uint32 = 0xFFFFFFFE
	pageStateFull    uint32 = 0xFFFFFFFC
	pageStateFreeing uint32 = 0xFFFFFFF8
	pageStateCorrupt uint32 = 0xFFFFFFF0

	entryEmpty   uint8 = 0x3 // 0b11
	entryWritten uint8 = 0x2 // 0b10
	entryErased  uint8 = 0x0 // 0b00

	itemTypeU8       uint8 = 0x01
	itemTypeI8       uint8 = 0x11
	itemTypeU16      uint8 = 0x02
	itemTypeI16      uint8 = 0x12
	itemTypeU32      uint8 = 0x04
	itemTypeI32      uint8 = 0x14
	itemTypeU64      uint8 = 0x08
	itemTypeI64      uint8 = 0x18
	itemTypeStr      uint8 = 0x21
	itemTypeBlobV1   uint8 = 0x41
	itemTypeBlobData uint8 = 0x42
	itemTypeBlobIdx  uint8 = 0x48
	itemTypeAny      uint8 = 0xFF

	nsIndexTable uint8 = 0
	chunkAny     uint8 = 0xFF
	verOffset0   uint8 = 0x00
	verOffset1   uint8 = 0x80

	// Standard ESP-IDF error codes returned by the NVS engine.
	espOK                 int32 = 0
	espFail               int32 = -1
	espErrNoMem           int32 = 0x101
	espErrInvalidArg      int32 = 0x102
	espErrInvalidState    int32 = 0x103
	espErrInvalidSize     int32 = 0x104
	espErrNotFound        int32 = 0x105
	espErrNVSNotInit      int32 = 0x1101
	espErrNVSNotFound     int32 = 0x1102
	espErrNVSTypeMismatch int32 = 0x1103
	espErrNVSReadOnly     int32 = 0x1104
	espErrNVSNoSpace      int32 = 0x1105
	espErrNVSInvalidName  int32 = 0x1106
	espErrNVSInvalidHdl   int32 = 0x1107
	espErrNVSInvalidLen   int32 = 0x110C
	espErrNVSNoFreePages  int32 = 0x110D
	espErrNVSValTooLong   int32 = 0x110E
	espErrNVSNewVersion   int32 = 0x1110
)

// nvsCRC32 matches esp_rom_crc32_le(crc, data, len) exactly.
func nvsCRC32(crc uint32, data []byte) uint32 {
	c := ^crc
	for _, b := range data {
		c ^= uint32(b)
		for i := 0; i < 8; i++ {
			if c&1 != 0 {
				c = (c >> 1) ^ 0xEDB88320
			} else {
				c >>= 1
			}
		}
	}
	return ^c
}

func pageHeaderCRC32(hdr []byte) uint32 {
	return nvsCRC32(0xFFFFFFFF, hdr[4:28])
}

func entryCRC32(raw []byte) uint32 {
	c := nvsCRC32(0xFFFFFFFF, raw[0:4])
	c = nvsCRC32(c, raw[8:32])
	return c
}

func bitmapGet(bm *[32]byte, idx int) uint8 {
	return (bm[idx/4] >> uint((idx%4)*2)) & 0x3
}

func bitmapSet(bm *[32]byte, idx int, st uint8) {
	shift := uint((idx % 4) * 2)
	bm[idx/4] = (bm[idx/4] &^ (0x3 << shift)) | ((st & 0x3) << shift)
}

func encodeKey(dst []byte, key string) {
	for i := 0; i < 16; i++ {
		dst[i] = 0
	}
	copy(dst[:15], key)
}

func decodeKey(raw []byte) string {
	n := 0
	for n < 16 && raw[n] != 0 && raw[n] != 0xFF {
		n++
	}
	return string(raw[:n])
}

type nvsEntry struct {
	nsIndex    uint8
	datatype   uint8
	span       uint8
	chunkIndex uint8
	crc32      uint32
	key        string
	raw        [32]byte
}

func parseEntry(raw []byte) nvsEntry {
	var e nvsEntry
	copy(e.raw[:], raw[:32])
	e.nsIndex = raw[0]
	e.datatype = raw[1]
	e.span = raw[2]
	e.chunkIndex = raw[3]
	e.crc32 = le32(raw[4:8])
	e.key = decodeKey(raw[8:24])
	return e
}

func (e *nvsEntry) varLen() (uint16, uint32) {
	return le16(e.raw[24:26]), le32(e.raw[28:32])
}

func (e *nvsEntry) blobIdx() (dataSize uint32, chunkCount uint8, chunkStart uint8) {
	return le32(e.raw[24:28]), e.raw[28], e.raw[29]
}

func (e *nvsEntry) validHeader(idx int) bool {
	if e.crc32 != entryCRC32(e.raw[:]) {
		return false
	}
	switch e.datatype {
	case itemTypeU8, itemTypeI8, itemTypeU16, itemTypeI16,
		itemTypeU32, itemTypeI32, itemTypeU64, itemTypeI64:
		return e.span == 1
	case itemTypeBlobIdx:
		return e.span == 1 && e.chunkIndex == chunkAny
	case itemTypeStr, itemTypeBlobV1, itemTypeBlobData:
		if e.datatype == itemTypeBlobData && e.chunkIndex == chunkAny {
			return false
		}
		sz, _ := e.varLen()
		wantSpan := int((uint32(sz)+entrySize-1)/entrySize) + 1
		if int(e.span) != wantSpan || idx+int(e.span) > entryCount {
			return false
		}
		return true
	default:
		return false
	}
}

type pageMeta struct {
	sectorIdx   int
	baseOffset  uint32
	state       uint32
	seqNo       uint32
	version     uint8
	bitmap      [32]byte
	firstFree   int
	usedEntries int
}

type stagedOp struct {
	deleted  bool
	datatype uint8
	primVal  uint64 // for integer types
	bytesVal []byte // for STR (without NUL) or BLOB
}

type openHandle struct {
	nsName   string
	nsIndex  uint8 // 0 until allocated on first commit
	readOnly bool
	staged   map[string]stagedOp
}

// store is a pure-Go ESP-IDF NVS v2 storage engine backed by any flash.Device.
type store struct {
	mu      sync.Mutex
	dev     flash.Device
	baseOff uint32
	size    uint32
	mounted bool

	pages      []pageMeta
	activeIdx  int // index into pages, -1 if none
	nextSeq    uint32
	namespaces map[string]uint8 // nsName -> nsIndex (1..254)
	nsByIdx    map[uint8]string

	nextHandle uintptr
	handles    map[uintptr]*openHandle
}

func newStore(dev flash.Device, baseOff, size uint32) *store {
	return &store{
		dev:        dev,
		baseOff:    baseOff,
		size:       size,
		activeIdx:  -1,
		namespaces: make(map[string]uint8),
		nsByIdx:    make(map[uint8]string),
		handles:    make(map[uintptr]*openHandle),
	}
}

func (s *store) init() int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mounted {
		return espOK
	}
	if s.dev == nil || s.size < 2*pageSize || s.size%pageSize != 0 || s.baseOff%pageSize != 0 {
		return espErrInvalidArg
	}
	if rc := s.mountLocked(); rc != espOK {
		return rc
	}
	s.mounted = true
	return espOK
}

func (s *store) deinit() int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mounted = false
	s.pages = nil
	s.activeIdx = -1
	s.namespaces = make(map[string]uint8)
	s.nsByIdx = make(map[uint8]string)
	s.handles = make(map[uintptr]*openHandle)
	return espOK
}

func (s *store) eraseAll() int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dev == nil || s.size < 2*pageSize || s.size%pageSize != 0 || s.baseOff%pageSize != 0 {
		return espErrInvalidArg
	}
	numPages := int(s.size / pageSize)
	baseSector := s.baseOff / pageSize
	for i := 0; i < numPages; i++ {
		if err := s.dev.EraseSector(baseSector + uint32(i)); err != nil {
			return espFail
		}
	}
	s.mounted = false
	s.pages = nil
	s.activeIdx = -1
	s.namespaces = make(map[string]uint8)
	s.nsByIdx = make(map[uint8]string)
	s.handles = make(map[uintptr]*openHandle)
	return espOK
}

func (s *store) mountLocked() int32 {
	numPages := int(s.size / pageSize)
	s.pages = make([]pageMeta, numPages)
	s.namespaces = make(map[string]uint8)
	s.nsByIdx = make(map[uint8]string)
	s.activeIdx = -1
	s.nextSeq = 0

	var hdr [32]byte
	var checkBuf [256]byte
	uninitCount := 0
	freeingIdx := -1

	for i := 0; i < numPages; i++ {
		pm := &s.pages[i]
		pm.sectorIdx = i
		pm.baseOffset = s.baseOff + uint32(i)*pageSize
		if err := s.dev.Read(pm.baseOffset, hdr[:]); err != nil {
			return espFail
		}
		state := le32(hdr[0:4])
		if state == pageStateUninit {
			// Verify the page is truly erased.
			clean := true
			for off := uint32(0); off < pageSize && clean; off += uint32(len(checkBuf)) {
				if err := s.dev.Read(pm.baseOffset+off, checkBuf[:]); err != nil {
					return espFail
				}
				for _, b := range checkBuf {
					if b != 0xFF {
						clean = false
						break
					}
				}
			}
			if clean {
				pm.state = pageStateUninit
				for j := range pm.bitmap {
					pm.bitmap[j] = 0xFF
				}
				uninitCount++
			} else {
				pm.state = pageStateCorrupt
			}
			continue
		}

		wantCRC := le32(hdr[28:32])
		if pageHeaderCRC32(hdr[:]) != wantCRC {
			pm.state = pageStateCorrupt
			continue
		}
		ver := hdr[8]
		if ver < nvsVersionV2 {
			return espErrNVSNewVersion
		}
		if state != pageStateActive && state != pageStateFull && state != pageStateFreeing {
			pm.state = pageStateCorrupt
			continue
		}
		pm.state = state
		pm.seqNo = le32(hdr[4:8])
		pm.version = ver
		if pm.seqNo >= s.nextSeq {
			s.nextSeq = pm.seqNo + 1
		}
		if err := s.dev.Read(pm.baseOffset+bitmapOff, pm.bitmap[:]); err != nil {
			return espFail
		}
		if rc := s.scanPageLocked(pm); rc != espOK {
			return rc
		}
		if pm.state == pageStateActive {
			if s.activeIdx < 0 || pm.seqNo > s.pages[s.activeIdx].seqNo {
				if s.activeIdx >= 0 {
					// Earlier active page left from crash: mark full.
					_ = s.setPageStateLocked(&s.pages[s.activeIdx], pageStateFull)
				}
				s.activeIdx = i
			} else {
				_ = s.setPageStateLocked(pm, pageStateFull)
			}
		} else if pm.state == pageStateFreeing {
			freeingIdx = i
		}
	}

	// Erase corrupt pages to recover usable space.
	for i := range s.pages {
		if s.pages[i].state == pageStateCorrupt {
			if rc := s.erasePageLocked(&s.pages[i]); rc != espOK {
				return rc
			}
			uninitCount++
		}
	}

	// Complete any interrupted GC from a previous power loss.
	if freeingIdx >= 0 {
		if s.activeIdx < 0 {
			idx := s.findUninitPageLocked()
			if idx < 0 {
				return espErrNVSNoFreePages
			}
			if rc := s.activatePageLocked(idx); rc != espOK {
				return rc
			}
			uninitCount--
		}
		if rc := s.finishFreeingPageLocked(freeingIdx); rc != espOK {
			return rc
		}
		uninitCount++
	}

	if s.activeIdx < 0 {
		if uninitCount == 0 {
			return espErrNVSNoFreePages
		}
		idx := s.findUninitPageLocked()
		if rc := s.activatePageLocked(idx); rc != espOK {
			return rc
		}
	}

	// Rebuild namespace map from all live pages.
	s.rebuildNamespacesLocked()
	// Purge any orphaned BLOB_DATA chunks whose BLOB_IDX is absent.
	s.cleanupOrphanBlobsLocked()
	return espOK
}

func (s *store) scanPageLocked(pm *pageMeta) int32 {
	pm.usedEntries = 0
	pm.firstFree = 0
	var raw [32]byte
	for idx := 0; idx < entryCount; {
		st := bitmapGet(&pm.bitmap, idx)
		if st == entryEmpty {
			// Guard against power loss after payload/header write but before
			// bitmap commit: any non-0xFF EMPTY slot is dirty and must be
			// marked ERASED so NOR-AND writes never corrupt future entries.
			if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx)*entrySize, raw[:]); err != nil {
				return espFail
			}
			dirty := false
			for _, b := range raw {
				if b != 0xFF {
					dirty = true
					break
				}
			}
			if dirty {
				_ = s.markEntriesErasedLocked(pm, idx, 1)
				pm.firstFree = idx + 1
			}
			idx++
			continue
		}
		pm.firstFree = idx + 1
		if st == entryErased {
			idx++
			continue
		}
		if st != entryWritten {
			// Illegal bit state -> mark erased.
			_ = s.markEntriesErasedLocked(pm, idx, 1)
			idx++
			continue
		}
		if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx)*entrySize, raw[:]); err != nil {
			return espFail
		}
		e := parseEntry(raw[:])
		if !e.validHeader(idx) {
			_ = s.markEntriesErasedLocked(pm, idx, 1)
			idx++
			continue
		}
		span := int(e.span)
		// Validate variable-length payload CRC32 as well.
		if e.datatype == itemTypeStr || e.datatype == itemTypeBlobV1 || e.datatype == itemTypeBlobData {
			sz, wantCRC := e.varLen()
			if sz > 0 {
				buf := make([]byte, sz)
				if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx+1)*entrySize, buf); err != nil {
					return espFail
				}
				if nvsCRC32(0xFFFFFFFF, buf) != wantCRC {
					_ = s.markEntriesErasedLocked(pm, idx, span)
					idx += span
					continue
				}
			}
		}
		pm.usedEntries += span
		if idx+span > pm.firstFree {
			pm.firstFree = idx + span
		}
		idx += span
	}
	return espOK
}

func (s *store) rebuildNamespacesLocked() {
	s.namespaces = make(map[string]uint8)
	s.nsByIdx = make(map[uint8]string)
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex == nsIndexTable && e.datatype == itemTypeU8 {
			nsIdx := e.raw[24]
			if nsIdx >= 1 && nsIdx <= 254 {
				s.namespaces[e.key] = nsIdx
				s.nsByIdx[nsIdx] = e.key
			}
		}
		return true
	})
}

func (s *store) cleanupOrphanBlobsLocked() {
	type blobKey struct {
		ns  uint8
		key string
	}
	type blobWinner struct {
		pm    *pageMeta
		idx   int
		seqNo uint32
		start uint8
	}
	valid := make(map[blobKey]blobWinner)
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.datatype != itemTypeBlobIdx {
			return true
		}
		_, _, start := e.blobIdx()
		bk := blobKey{e.nsIndex, e.key}
		cur, ok := valid[bk]
		if !ok {
			valid[bk] = blobWinner{pm: pm, idx: idx, seqNo: pm.seqNo, start: start}
			return true
		}
		if pm.seqNo > cur.seqNo || (pm.seqNo == cur.seqNo && idx > cur.idx) {
			// Erase superseded BLOB_IDX left over from a crash mid-update.
			_ = s.markEntriesErasedLocked(cur.pm, cur.idx, 1)
			valid[bk] = blobWinner{pm: pm, idx: idx, seqNo: pm.seqNo, start: start}
		} else {
			_ = s.markEntriesErasedLocked(pm, idx, 1)
		}
		return true
	})
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.datatype == itemTypeBlobData {
			w, ok := valid[blobKey{e.nsIndex, e.key}]
			if !ok || (e.chunkIndex&0x80) != (w.start&0x80) {
				_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
			}
		}
		return true
	})
}

func (s *store) forEachEntryLocked(fn func(pm *pageMeta, idx int, e *nvsEntry) bool) {
	var raw [32]byte
	for i := range s.pages {
		pm := &s.pages[i]
		if pm.state != pageStateActive && pm.state != pageStateFull {
			continue
		}
		for idx := 0; idx < entryCount; {
			st := bitmapGet(&pm.bitmap, idx)
			if st != entryWritten {
				idx++
				continue
			}
			if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx)*entrySize, raw[:]); err != nil {
				return
			}
			e := parseEntry(raw[:])
			span := int(e.span)
			if span < 1 || idx+span > entryCount {
				span = 1
			}
			if !fn(pm, idx, &e) {
				return
			}
			idx += span
		}
	}
}

func (s *store) findUninitPageLocked() int {
	for i := range s.pages {
		if s.pages[i].state == pageStateUninit {
			return i
		}
	}
	return -1
}

func (s *store) uninitPageCountLocked() int {
	n := 0
	for i := range s.pages {
		if s.pages[i].state == pageStateUninit {
			n++
		}
	}
	return n
}

func (s *store) activatePageLocked(pageIdx int) int32 {
	pm := &s.pages[pageIdx]
	var hdr [32]byte
	for i := range hdr {
		hdr[i] = 0xFF
	}
	seq := s.nextSeq
	s.nextSeq++
	putLe32(hdr[0:4], pageStateActive)
	putLe32(hdr[4:8], seq)
	hdr[8] = nvsVersionV2
	putLe32(hdr[28:32], pageHeaderCRC32(hdr[:]))
	if err := s.dev.Write(pm.baseOffset+headerOff, hdr[:]); err != nil {
		return espFail
	}
	pm.state = pageStateActive
	pm.seqNo = seq
	pm.version = nvsVersionV2
	for i := range pm.bitmap {
		pm.bitmap[i] = 0xFF
	}
	pm.firstFree = 0
	pm.usedEntries = 0
	s.activeIdx = pageIdx
	return espOK
}

func (s *store) setPageStateLocked(pm *pageMeta, newState uint32) int32 {
	var b [4]byte
	putLe32(b[:], newState)
	if err := s.dev.Write(pm.baseOffset+headerOff, b[:]); err != nil {
		return espFail
	}
	pm.state = newState
	return espOK
}

func (s *store) erasePageLocked(pm *pageMeta) int32 {
	sector := pm.baseOffset / pageSize
	if err := s.dev.EraseSector(sector); err != nil {
		return espFail
	}
	pm.state = pageStateUninit
	pm.seqNo = 0
	pm.version = 0xFF
	for i := range pm.bitmap {
		pm.bitmap[i] = 0xFF
	}
	pm.firstFree = 0
	pm.usedEntries = 0
	return espOK
}

func (s *store) markEntriesStateLocked(pm *pageMeta, start, count int, st uint8) int32 {
	minByte := start / 4
	maxByte := (start + count - 1) / 4
	for idx := start; idx < start+count; idx++ {
		bitmapSet(&pm.bitmap, idx, st)
	}
	if err := s.dev.Write(pm.baseOffset+bitmapOff+uint32(minByte), pm.bitmap[minByte:maxByte+1]); err != nil {
		return espFail
	}
	return espOK
}

func (s *store) markEntriesErasedLocked(pm *pageMeta, start, count int) int32 {
	wasWritten := 0
	for idx := start; idx < start+count; idx++ {
		if bitmapGet(&pm.bitmap, idx) == entryWritten {
			wasWritten++
		}
	}
	if rc := s.markEntriesStateLocked(pm, start, count, entryErased); rc != espOK {
		return rc
	}
	pm.usedEntries -= wasWritten
	if pm.usedEntries < 0 {
		pm.usedEntries = 0
	}
	return espOK
}

// ensureSpaceLocked makes sure the active page can hold `needSpan` contiguous
// entries, rotating pages and reclaiming a FULL page via GC if required.
func (s *store) ensureSpaceLocked(needSpan int) int32 {
	if s.activeIdx < 0 {
		return espErrNVSNoFreePages
	}
	if entryCount-s.pages[s.activeIdx].firstFree >= needSpan {
		return espOK
	}
	// Mark current active page FULL.
	oldActive := s.activeIdx
	if rc := s.setPageStateLocked(&s.pages[oldActive], pageStateFull); rc != espOK {
		return rc
	}
	s.activeIdx = -1

	// Activate an empty page.
	uninitIdx := s.findUninitPageLocked()
	if uninitIdx < 0 {
		return espErrNVSNoSpace
	}
	if rc := s.activatePageLocked(uninitIdx); rc != espOK {
		return rc
	}

	// If no spare empty page remains, reclaim the FULL page with fewest live entries.
	if s.uninitPageCountLocked() == 0 {
		victim := -1
		for i := range s.pages {
			if i == s.activeIdx || s.pages[i].state != pageStateFull {
				continue
			}
			if victim < 0 || s.pages[i].usedEntries < s.pages[victim].usedEntries {
				victim = i
			}
		}
		if victim < 0 {
			return espErrNVSNoSpace
		}
		if rc := s.setPageStateLocked(&s.pages[victim], pageStateFreeing); rc != espOK {
			return rc
		}
		if rc := s.finishFreeingPageLocked(victim); rc != espOK {
			return rc
		}
	}

	if entryCount-s.pages[s.activeIdx].firstFree < needSpan {
		// Still not enough space on the new active page after GC compaction.
		return espErrNVSNoSpace
	}
	return espOK
}

func (s *store) finishFreeingPageLocked(victimIdx int) int32 {
	v := &s.pages[victimIdx]
	var raw [32]byte
	for idx := 0; idx < entryCount; {
		if bitmapGet(&v.bitmap, idx) != entryWritten {
			idx++
			continue
		}
		if err := s.dev.Read(v.baseOffset+entriesOff+uint32(idx)*entrySize, raw[:]); err != nil {
			return espFail
		}
		e := parseEntry(raw[:])
		span := int(e.span)
		if span < 1 || idx+span > entryCount {
			idx++
			continue
		}
		var payload []byte
		if span > 1 {
			payload = make([]byte, (span-1)*entrySize)
			if err := s.dev.Read(v.baseOffset+entriesOff+uint32(idx+1)*entrySize, payload); err != nil {
				return espFail
			}
		}
		// Copy entry verbatim to active page only if it is not already present
		// and has not been superseded by a newer entry on another active/full page.
		if !s.entryExistsInActiveLocked(&e) && !s.hasNewerEntryLocked(v, idx, &e) {
			if rc := s.appendRawEntryToActiveLocked(raw[:], payload, span); rc != espOK {
				return rc
			}
		}
		idx += span
	}
	return s.erasePageLocked(v)
}

func (s *store) hasNewerEntryLocked(srcPM *pageMeta, srcIdx int, target *nvsEntry) bool {
	if target.datatype == itemTypeBlobData {
		return false
	}
	foundNewer := false
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if pm == srcPM && idx == srcIdx {
			return true
		}
		if e.nsIndex != target.nsIndex || e.key != target.key || e.datatype == itemTypeBlobData {
			return true
		}
		if pm.seqNo > srcPM.seqNo || (pm.seqNo == srcPM.seqNo && idx > srcIdx) {
			foundNewer = true
			return false
		}
		return true
	})
	return foundNewer
}

func (s *store) entryExistsInActiveLocked(target *nvsEntry) bool {
	if s.activeIdx < 0 {
		return false
	}
	pm := &s.pages[s.activeIdx]
	var raw [32]byte
	for idx := 0; idx < entryCount; {
		if bitmapGet(&pm.bitmap, idx) != entryWritten {
			idx++
			continue
		}
		if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx)*entrySize, raw[:]); err != nil {
			return false
		}
		e := parseEntry(raw[:])
		span := int(e.span)
		if span < 1 || idx+span > entryCount {
			span = 1
		}
		if e.nsIndex == target.nsIndex && e.datatype == target.datatype &&
			e.chunkIndex == target.chunkIndex && e.key == target.key && e.crc32 == target.crc32 {
			return true
		}
		idx += span
	}
	return false
}

func (s *store) appendRawEntryToActiveLocked(hdr32 []byte, paddedPayload []byte, span int) int32 {
	if s.activeIdx < 0 || entryCount-s.pages[s.activeIdx].firstFree < span {
		return espErrNVSNoSpace
	}
	pm := &s.pages[s.activeIdx]
	idx := pm.firstFree
	// Write payload first, then entry header, then mark WRITTEN in bitmap so
	// power loss at any point leaves an unreadable/erased slot, never corrupted live data.
	if len(paddedPayload) > 0 {
		if err := s.dev.Write(pm.baseOffset+entriesOff+uint32(idx+1)*entrySize, paddedPayload); err != nil {
			return espFail
		}
	}
	if err := s.dev.Write(pm.baseOffset+entriesOff+uint32(idx)*entrySize, hdr32); err != nil {
		return espFail
	}
	if rc := s.markEntriesStateLocked(pm, idx, span, entryWritten); rc != espOK {
		return rc
	}
	pm.firstFree = idx + span
	pm.usedEntries += span
	return espOK
}

func (s *store) writeEntryLocked(nsIdx, datatype, chunkIdx uint8, key string, data8 []byte, payload []byte) (*pageMeta, int, int32) {
	span := 1
	var padded []byte
	if datatype == itemTypeStr || datatype == itemTypeBlobData || datatype == itemTypeBlobV1 {
		if len(payload) > maxChunkData {
			return nil, -1, espErrNVSValTooLong
		}
		dataSlots := (len(payload) + entrySize - 1) / entrySize
		span = 1 + dataSlots
		if dataSlots > 0 {
			padded = make([]byte, dataSlots*entrySize)
			for i := range padded {
				padded[i] = 0xFF
			}
			copy(padded, payload)
		}
	}
	if rc := s.ensureSpaceLocked(span); rc != espOK {
		return nil, -1, rc
	}
	var hdr [32]byte
	for i := range hdr {
		hdr[i] = 0xFF
	}
	hdr[0] = nsIdx
	hdr[1] = datatype
	hdr[2] = uint8(span)
	hdr[3] = chunkIdx
	encodeKey(hdr[8:24], key)
	if datatype == itemTypeStr || datatype == itemTypeBlobData || datatype == itemTypeBlobV1 {
		putLe16(hdr[24:26], uint16(len(payload)))
		hdr[26] = 0xFF
		hdr[27] = 0xFF
		putLe32(hdr[28:32], nvsCRC32(0xFFFFFFFF, payload))
	} else {
		copy(hdr[24:32], data8)
	}
	putLe32(hdr[4:8], entryCRC32(hdr[:]))
	pm := &s.pages[s.activeIdx]
	idx := pm.firstFree
	if rc := s.appendRawEntryToActiveLocked(hdr[:], padded, span); rc != espOK {
		return nil, -1, rc
	}
	return pm, idx, espOK
}

func (s *store) ensureNamespaceLocked(name string) (uint8, int32) {
	if idx, ok := s.namespaces[name]; ok {
		return idx, espOK
	}
	// Find lowest unused namespace index 1..254.
	var newIdx uint8
	for i := 1; i <= 254; i++ {
		if _, used := s.nsByIdx[uint8(i)]; !used {
			newIdx = uint8(i)
			break
		}
	}
	if newIdx == 0 {
		return 0, espErrNVSNoSpace
	}
	var data8 [8]byte
	for i := range data8 {
		data8[i] = 0xFF
	}
	data8[0] = newIdx
	if _, _, rc := s.writeEntryLocked(nsIndexTable, itemTypeU8, chunkAny, name, data8[:], nil); rc != espOK {
		return 0, rc
	}
	s.namespaces[name] = newIdx
	s.nsByIdx[newIdx] = name
	return newIdx, espOK
}

// eraseOtherEntriesLocked erases all live entries for (nsIdx, key) except the
// newly written entry at (keepPM, keepIdx), safe even when writeEntryLocked
// triggered GC migration of the old entry to a different page.
func (s *store) eraseOtherEntriesLocked(nsIdx uint8, key string, keepPM *pageMeta, keepIdx int) {
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex != nsIdx || e.key != key {
			return true
		}
		if pm == keepPM && idx == keepIdx {
			return true
		}
		_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
		return true
	})
}

// findFlashEntryLocked locates the newest live entry for (nsIdx, key).
// When multiple versions exist briefly (e.g. power loss between writing the
// new entry and erasing the old one), the entry on the page with highest
// seqNo (and highest slot index within that page) wins.
func (s *store) findFlashEntryLocked(nsIdx uint8, key string, wantType uint8) (*pageMeta, int, nvsEntry, bool, bool) {
	var foundPM *pageMeta
	foundIdx := -1
	var foundE nvsEntry
	mismatch := false

	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex != nsIdx || e.key != key {
			return true
		}
		if e.datatype == itemTypeBlobData {
			return true
		}
		if wantType == itemTypeAny ||
			e.datatype == wantType ||
			(wantType == itemTypeBlobData && (e.datatype == itemTypeBlobIdx || e.datatype == itemTypeBlobV1)) {
			if foundPM == nil || pm.seqNo > foundPM.seqNo || (pm == foundPM && idx > foundIdx) {
				foundPM = pm
				foundIdx = idx
				foundE = *e
			}
			mismatch = false
			return true
		}
		if foundPM == nil {
			mismatch = true
		}
		return true
	})
	return foundPM, foundIdx, foundE, foundPM != nil, mismatch
}

func (s *store) eraseKeyFlashLocked(nsIdx uint8, key string) int32 {
	found := false
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex == nsIdx && e.key == key {
			_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
			found = true
		}
		return true
	})
	if !found {
		return espErrNVSNotFound
	}
	return espOK
}

func (s *store) writePrimitiveFlashLocked(nsIdx, datatype uint8, key string, v uint64) int32 {
	var data8 [8]byte
	for i := range data8 {
		data8[i] = 0xFF
	}
	switch datatype {
	case itemTypeU8, itemTypeI8:
		data8[0] = byte(v)
	case itemTypeU16, itemTypeI16:
		putLe16(data8[0:2], uint16(v))
	case itemTypeU32, itemTypeI32:
		putLe32(data8[0:4], uint32(v))
	case itemTypeU64, itemTypeI64:
		putLe64(data8[0:8], v)
	}
	newPM, newIdx, rc := s.writeEntryLocked(nsIdx, datatype, chunkAny, key, data8[:], nil)
	if rc != espOK {
		return rc
	}
	s.eraseOtherEntriesLocked(nsIdx, key, newPM, newIdx)
	return espOK
}

func (s *store) writeStringFlashLocked(nsIdx uint8, key string, strBytes []byte) int32 {
	// ESP-IDF stores strings NUL-terminated.
	payload := make([]byte, len(strBytes)+1)
	copy(payload, strBytes)
	payload[len(strBytes)] = 0
	if len(payload) > maxChunkData {
		return espErrNVSValTooLong
	}
	newPM, newIdx, rc := s.writeEntryLocked(nsIdx, itemTypeStr, chunkAny, key, nil, payload)
	if rc != espOK {
		return rc
	}
	s.eraseOtherEntriesLocked(nsIdx, key, newPM, newIdx)
	return espOK
}

func (s *store) eraseBlobChunksLocked(nsIdx uint8, key string, verStart uint8) {
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex == nsIdx && e.key == key && e.datatype == itemTypeBlobData && (e.chunkIndex&0x80) == (verStart&0x80) {
			_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
		}
		return true
	})
}

func (s *store) writeBlobFlashLocked(nsIdx uint8, key string, data []byte) int32 {
	_, _, oldE, hadOld, _ := s.findFlashEntryLocked(nsIdx, key, itemTypeAny)
	newVer := verOffset0
	if hadOld && oldE.datatype == itemTypeBlobIdx {
		_, _, oldVer := oldE.blobIdx()
		if oldVer == verOffset0 {
			newVer = verOffset1
		}
	}

	// Split payload across pages if needed (at least 1 chunk, even for empty blob).
	rem := data
	chunkCount := uint8(0)
	for {
		availSlots := 0
		if s.activeIdx >= 0 {
			availSlots = entryCount - s.pages[s.activeIdx].firstFree
		}
		// Ensure room for at least 1 header + 1 data slot (or rotate page if tiny tail).
		if availSlots < 2 || (len(rem) > 0 && (availSlots-1)*entrySize < minInt(len(rem), 128)) {
			need := 2
			if len(rem) <= maxChunkData {
				need = 1 + (len(rem)+entrySize-1)/entrySize
				if need < 2 {
					need = 2
				}
			}
			rc := s.ensureSpaceLocked(need)
			if rc == espErrNVSNoSpace && need > 2 {
				// Active page after GC may already hold migrated live entries;
				// fall back to splitting the blob across multiple chunks.
				rc = s.ensureSpaceLocked(2)
			}
			if rc != espOK {
				s.eraseBlobChunksLocked(nsIdx, key, newVer)
				return rc
			}
			availSlots = entryCount - s.pages[s.activeIdx].firstFree
		}
		maxHere := (availSlots - 1) * entrySize
		if maxHere > maxChunkData {
			maxHere = maxChunkData
		}
		take := len(rem)
		if take > maxHere {
			take = maxHere
		}
		if chunkCount >= 127 {
			s.eraseBlobChunksLocked(nsIdx, key, newVer)
			return espErrNVSValTooLong
		}
		if _, _, rc := s.writeEntryLocked(nsIdx, itemTypeBlobData, newVer+chunkCount, key, nil, rem[:take]); rc != espOK {
			s.eraseBlobChunksLocked(nsIdx, key, newVer)
			return rc
		}
		chunkCount++
		rem = rem[take:]
		if len(rem) == 0 {
			break
		}
	}

	// Write BLOB_IDX atomically committing the new version.
	var idxData [8]byte
	for i := range idxData {
		idxData[i] = 0xFF
	}
	putLe32(idxData[0:4], uint32(len(data)))
	idxData[4] = chunkCount
	idxData[5] = newVer
	idxPM, idxSlot, rc := s.writeEntryLocked(nsIdx, itemTypeBlobIdx, chunkAny, key, idxData[:], nil)
	if rc != espOK {
		s.eraseBlobChunksLocked(nsIdx, key, newVer)
		return rc
	}

	// Erase all older entries (previous BLOB_IDX / non-blob entry) and older version chunks.
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex != nsIdx || e.key != key {
			return true
		}
		if pm == idxPM && idx == idxSlot {
			return true
		}
		if e.datatype == itemTypeBlobData && (e.chunkIndex&0x80) == (newVer&0x80) {
			return true
		}
		_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
		return true
	})
	return espOK
}

func (s *store) readBlobFlashLocked(nsIdx uint8, key string, e *nvsEntry, pm *pageMeta, idx int) ([]byte, int32) {
	if e.datatype == itemTypeBlobV1 {
		sz, _ := e.varLen()
		out := make([]byte, sz)
		if sz > 0 {
			if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx+1)*entrySize, out); err != nil {
				return nil, espFail
			}
		}
		return out, espOK
	}
	if e.datatype != itemTypeBlobIdx {
		return nil, espErrNVSTypeMismatch
	}
	totalSize, chunkCount, chunkStart := e.blobIdx()
	out := make([]byte, 0, totalSize)
	for c := uint8(0); c < chunkCount; c++ {
		wantChunk := chunkStart + c
		var cPM *pageMeta
		cIdx := -1
		var cE nvsEntry
		s.forEachEntryLocked(func(p *pageMeta, i int, ent *nvsEntry) bool {
			if ent.nsIndex == nsIdx && ent.key == key && ent.datatype == itemTypeBlobData && ent.chunkIndex == wantChunk {
				cPM = p
				cIdx = i
				cE = *ent
				return false
			}
			return true
		})
		if cPM == nil {
			return nil, espErrNVSNotFound
		}
		sz, _ := cE.varLen()
		if sz > 0 {
			chunk := make([]byte, sz)
			if err := s.dev.Read(cPM.baseOffset+entriesOff+uint32(cIdx+1)*entrySize, chunk); err != nil {
				return nil, espFail
			}
			out = append(out, chunk...)
		}
	}
	if uint32(len(out)) != totalSize {
		return nil, espErrNVSNotFound
	}
	return out, espOK
}

// ---- Handle API (matches pkg/esp/nvs and ESP-IDF C API) ----

func (s *store) open(nsName string, readOnly bool) (uintptr, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return 0, espErrNVSNotInit
	}
	if !validName(nsName) {
		return 0, espErrInvalidArg
	}
	nsIdx, ok := s.namespaces[nsName]
	if !ok && readOnly {
		return 0, espErrNVSNotFound
	}
	s.nextHandle++
	h := s.nextHandle
	s.handles[h] = &openHandle{
		nsName:   nsName,
		nsIndex:  nsIdx,
		readOnly: readOnly,
		staged:   make(map[string]stagedOp),
	}
	return h, espOK
}

func (s *store) close(h uintptr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.handles, h)
}

func (s *store) getHandleLocked(h uintptr) (*openHandle, int32) {
	if !s.mounted {
		return nil, espErrNVSNotInit
	}
	oh, ok := s.handles[h]
	if !ok {
		return nil, espErrNVSInvalidHdl
	}
	if oh.nsIndex == 0 {
		if idx, exists := s.namespaces[oh.nsName]; exists {
			oh.nsIndex = idx
		}
	}
	return oh, espOK
}

func (s *store) setPrim(h uintptr, key string, datatype uint8, v uint64) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	if !validName(key) {
		return espErrInvalidArg
	}
	oh.staged[key] = stagedOp{datatype: datatype, primVal: v}
	return espOK
}

func (s *store) getPrim(h uintptr, key string, datatype uint8) (uint64, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return 0, rc
	}
	if !validName(key) {
		return 0, espErrInvalidArg
	}
	if op, ok := oh.staged[key]; ok {
		if op.deleted {
			return 0, espErrNVSNotFound
		}
		if op.datatype != datatype {
			return 0, espErrNVSNotFound
		}
		return op.primVal, espOK
	}
	if oh.nsIndex == 0 {
		return 0, espErrNVSNotFound
	}
	_, _, e, found, _ := s.findFlashEntryLocked(oh.nsIndex, key, datatype)
	if !found {
		return 0, espErrNVSNotFound
	}
	switch datatype {
	case itemTypeU8, itemTypeI8:
		return uint64(e.raw[24]), espOK
	case itemTypeU16, itemTypeI16:
		return uint64(le16(e.raw[24:26])), espOK
	case itemTypeU32, itemTypeI32:
		return uint64(le32(e.raw[24:28])), espOK
	case itemTypeU64, itemTypeI64:
		return le64(e.raw[24:32]), espOK
	}
	return 0, espErrNVSNotFound
}

func (s *store) setString(h uintptr, key string, val []byte) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	if !validName(key) {
		return espErrInvalidArg
	}
	if len(val)+1 > maxChunkData {
		return espErrNVSValTooLong
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	oh.staged[key] = stagedOp{datatype: itemTypeStr, bytesVal: cp}
	return espOK
}

func (s *store) getString(h uintptr, key string) ([]byte, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return nil, rc
	}
	if !validName(key) {
		return nil, espErrInvalidArg
	}
	if op, ok := oh.staged[key]; ok {
		if op.deleted || op.datatype != itemTypeStr {
			return nil, espErrNVSNotFound
		}
		out := make([]byte, len(op.bytesVal)+1)
		copy(out, op.bytesVal)
		return out, espOK
	}
	if oh.nsIndex == 0 {
		return nil, espErrNVSNotFound
	}
	pm, idx, e, found, _ := s.findFlashEntryLocked(oh.nsIndex, key, itemTypeStr)
	if !found {
		return nil, espErrNVSNotFound
	}
	sz, _ := e.varLen()
	out := make([]byte, sz)
	if sz > 0 {
		if err := s.dev.Read(pm.baseOffset+entriesOff+uint32(idx+1)*entrySize, out); err != nil {
			return nil, espFail
		}
	}
	return out, espOK
}

func (s *store) setBlob(h uintptr, key string, val []byte) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	if !validName(key) {
		return espErrInvalidArg
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	oh.staged[key] = stagedOp{datatype: itemTypeBlobData, bytesVal: cp}
	return espOK
}

func (s *store) getBlob(h uintptr, key string) ([]byte, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return nil, rc
	}
	if !validName(key) {
		return nil, espErrInvalidArg
	}
	if op, ok := oh.staged[key]; ok {
		if op.deleted || op.datatype != itemTypeBlobData {
			return nil, espErrNVSNotFound
		}
		out := make([]byte, len(op.bytesVal))
		copy(out, op.bytesVal)
		return out, espOK
	}
	if oh.nsIndex == 0 {
		return nil, espErrNVSNotFound
	}
	pm, idx, e, found, _ := s.findFlashEntryLocked(oh.nsIndex, key, itemTypeBlobData)
	if !found {
		return nil, espErrNVSNotFound
	}
	return s.readBlobFlashLocked(oh.nsIndex, key, &e, pm, idx)
}

func (s *store) eraseKey(h uintptr, key string) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	if !validName(key) {
		return espErrInvalidArg
	}
	exists := false
	if op, ok := oh.staged[key]; ok {
		exists = !op.deleted
	} else if oh.nsIndex != 0 {
		_, _, _, exists, _ = s.findFlashEntryLocked(oh.nsIndex, key, itemTypeAny)
	}
	if !exists {
		return espErrNVSNotFound
	}
	oh.staged[key] = stagedOp{deleted: true}
	return espOK
}

func (s *store) eraseNamespace(h uintptr) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	oh.staged = make(map[string]stagedOp)
	if oh.nsIndex == 0 {
		return espOK
	}
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex == oh.nsIndex {
			_ = s.markEntriesErasedLocked(pm, idx, int(e.span))
		}
		return true
	})
	return espOK
}

func (s *store) commit(h uintptr) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	oh, rc := s.getHandleLocked(h)
	if rc != espOK {
		return rc
	}
	if oh.readOnly {
		return espErrNVSReadOnly
	}
	if len(oh.staged) == 0 {
		return espOK
	}
	// Allocate namespace on flash if any write is staged.
	needNS := false
	for _, op := range oh.staged {
		if !op.deleted {
			needNS = true
			break
		}
	}
	if needNS && oh.nsIndex == 0 {
		nsIdx, nrc := s.ensureNamespaceLocked(oh.nsName)
		if nrc != espOK {
			return nrc
		}
		oh.nsIndex = nsIdx
	}

	// Apply deletes first so freed space is available for writes in the same commit.
	for key, op := range oh.staged {
		if !op.deleted {
			continue
		}
		if oh.nsIndex != 0 {
			_ = s.eraseKeyFlashLocked(oh.nsIndex, key)
		}
		delete(oh.staged, key)
	}
	for key, op := range oh.staged {
		var wrc int32
		switch op.datatype {
		case itemTypeStr:
			wrc = s.writeStringFlashLocked(oh.nsIndex, key, op.bytesVal)
		case itemTypeBlobData:
			wrc = s.writeBlobFlashLocked(oh.nsIndex, key, op.bytesVal)
		default:
			wrc = s.writePrimitiveFlashLocked(oh.nsIndex, op.datatype, key, op.primVal)
		}
		if wrc != espOK {
			return wrc
		}
		delete(oh.staged, key)
	}
	return espOK
}

func (s *store) listKeys(nsName string) ([]string, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return nil, espErrNVSNotInit
	}
	nsIdx, ok := s.namespaces[nsName]
	if !ok {
		return nil, espErrNVSNotFound
	}
	seen := make(map[string]bool)
	var keys []string
	s.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		if e.nsIndex != nsIdx || e.datatype == itemTypeBlobData {
			return true
		}
		if !seen[e.key] {
			seen[e.key] = true
			keys = append(keys, e.key)
		}
		return true
	})
	if len(keys) == 0 {
		return nil, espErrNVSNotFound
	}
	return keys, espOK
}

func (s *store) stats() (Stats, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return Stats{}, espErrNVSNotInit
	}
	var used int32
	for i := range s.pages {
		if s.pages[i].state == pageStateActive || s.pages[i].state == pageStateFull {
			used += int32(s.pages[i].usedEntries)
		}
	}
	total := int32(len(s.pages) * entryCount)
	free := total - used
	avail := free - int32(entryCount) // 1 reserved GC page
	if avail < 0 {
		avail = 0
	}
	return Stats{
		Used:       used,
		Free:       free,
		Available:  avail,
		Total:      total,
		Namespaces: int32(len(s.namespaces)),
	}, espOK
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
