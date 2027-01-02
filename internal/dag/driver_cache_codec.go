package dag

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/plan9asm"
)

var (
	diskL1BinMagic      = [4]byte{'L', 'L', 'G', '1'}
	diskL2IdxBinMagic   = [4]byte{'L', 'L', '2', 'I'}
	keyManifestBinMagic = [4]byte{'L', 'L', 'K', 'M'}
)

type l1DiskLoc struct {
	path string
	off  int64
}

type depExportLookup struct {
	knownPaths []string
	lookup     func(pkgPath string) ([]byte, bool)
	fileLookup func(pkgPath string) (compiler.ExportFileRef, bool)
}

func (e *l1Entry) diskLocation() (compiler.ExportFileRef, bool) {
	if e == nil {
		return compiler.ExportFileRef{}, false
	}
	if loc := e.diskLoc.Load(); loc != nil && loc.path != "" {
		return compiler.ExportFileRef{Path: loc.path, Offset: loc.off}, true
	}
	if e.diskPath != "" {
		return compiler.ExportFileRef{Path: e.diskPath, Offset: e.dataOff}, true
	}
	return compiler.ExportFileRef{}, false
}

func readL1ExportFromDisk(path string, off int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < off {
		return nil
	}
	n := info.Size() - off
	if n == 0 {
		return []byte{}
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return nil
	}
	return buf
}

func (e *l1Entry) ExportData() []byte {
	if e == nil {
		return nil
	}
	e.dataMu.Lock()
	if e.exportData != nil {
		data := e.exportData
		e.dataMu.Unlock()
		return data
	}
	path, off := e.diskPath, e.dataOff
	if loc := e.diskLoc.Load(); loc != nil && loc.path != "" {
		path, off = loc.path, loc.off
	}
	e.dataMu.Unlock()
	if path == "" {
		return nil
	}
	loaded := readL1ExportFromDisk(path, off)
	if loaded == nil {
		return nil
	}
	e.dataMu.Lock()
	if e.exportData == nil {
		e.exportData = loaded
	}
	data := e.exportData
	e.dataMu.Unlock()
	return data
}

func (e *l1Entry) releaseExportDataIfSaved() {
	if e == nil {
		return
	}
	loc := e.diskLoc.Load()
	if (loc == nil || loc.path == "") && e.diskPath == "" {
		return
	}
	e.dataMu.Lock()
	e.exportData = nil
	e.dataMu.Unlock()
}

// loadDiskL1 reads only the compact L1 header (magic, exportHash, goVersion)
// from disk and defers loading the full exportData payload until ExportData()
// is actually requested on a downstream cache miss.
func loadDiskL1(dc *DiskCache, l1Key [32]byte) (*l1Entry, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l1-v3", l1Key))
	if err != nil || !hit {
		return nil, false
	}
	f, err := os.Open(ref.Path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	var hdr [40]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, false
	}
	if hdr[0] != diskL1BinMagic[0] || hdr[1] != diskL1BinMagic[1] || hdr[2] != diskL1BinMagic[2] || hdr[3] != diskL1BinMagic[3] {
		return nil, false
	}
	var exportHash [32]byte
	copy(exportHash[:], hdr[4:36])
	verLen := binary.LittleEndian.Uint32(hdr[36:40])
	if verLen > 4096 || int64(40)+int64(verLen) > ref.Size {
		return nil, false
	}
	var goVersion string
	if verLen > 0 {
		verBuf := make([]byte, verLen)
		if _, err := io.ReadFull(f, verBuf); err != nil {
			return nil, false
		}
		goVersion = string(verBuf)
	}
	e := &l1Entry{
		exportHash: exportHash,
		goVersion:  goVersion,
		diskPath:   ref.Path,
		dataOff:    int64(40 + verLen),
	}
	e.diskLoc.Store(&l1DiskLoc{path: ref.Path, off: e.dataOff})
	return e, true
}

func saveDiskL1(dc *DiskCache, l1Key [32]byte, e *l1Entry) {
	if dc == nil || e == nil {
		return
	}
	data := e.ExportData()
	dataOff := int64(40 + len(e.goVersion))
	buf := make([]byte, int(dataOff)+len(data))
	copy(buf[0:4], diskL1BinMagic[:])
	copy(buf[4:36], e.exportHash[:])
	binary.LittleEndian.PutUint32(buf[36:40], uint32(len(e.goVersion)))
	copy(buf[40:40+len(e.goVersion)], e.goVersion)
	copy(buf[dataOff:], data)
	if ref, err := dc.PutBytes(deriveDiskKey("llgo-disk-l1-v3", l1Key), buf); err == nil && ref.Path != "" {
		e.diskLoc.Store(&l1DiskLoc{path: ref.Path, off: dataOff})
	}
}

func encodeDiskL2Index(rec diskL2Index) []byte {
	buf := make([]byte, 0, 128)
	appendStr := func(s string) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(s)))
		buf = append(buf, s...)
	}
	appendBytes := func(b []byte) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(b)))
		buf = append(buf, b...)
	}
	appendStrSlice := func(xs []string) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(xs)))
		for _, x := range xs {
			appendStr(x)
		}
	}
	appendSlots := func(slots []plan9asm.Slot) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(slots)))
		for _, s := range slots {
			appendStr(s.Name)
			buf = append(buf, byte(s.Kind), boolByte(s.HasOffset))
			buf = binary.LittleEndian.AppendUint64(buf, uint64(s.Offset))
		}
	}

	buf = append(buf, diskL2IdxBinMagic[:]...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(rec.Version))
	buf = append(buf, rec.SummaryDigest[:]...)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(rec.SrcBytes))
	var flags byte
	if rec.HasPkgInit {
		flags |= 1 << 0
	}
	if rec.DefinesMain {
		flags |= 1 << 1
	}
	if rec.HasGCRoots {
		flags |= 1 << 2
	}
	if rec.HasTypelinks {
		flags |= 1 << 3
	}
	if rec.HasAsm {
		flags |= 1 << 4
	}
	if rec.CgoMeta != nil {
		flags |= 1 << 5
	}
	buf = append(buf, flags)
	appendStr(rec.GoVersion)

	if cm := rec.CgoMeta; cm != nil {
		appendStr(cm.PkgDir)
		buf = append(buf, cm.SrcDigest[:]...)
		buf = append(buf, cm.CgoHash[:]...)
		appendStrSlice(cm.CPPFlags)
		appendStrSlice(cm.CFlags)
		appendStrSlice(cm.LDFlags)
		appendStrSlice(cm.DarwinFrameworks)
		appendBytes(cm.CompanionC)
		appendBytes(cm.ExportHeader)
	}

	appendStr(rec.AsmGoAsmH)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(rec.AsmSymAliases)))
	for _, k := range slices.Sorted(maps.Keys(rec.AsmSymAliases)) {
		appendStr(k)
		appendStr(rec.AsmSymAliases[k])
	}
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(rec.AsmSigs)))
	for _, k := range slices.Sorted(maps.Keys(rec.AsmSigs)) {
		appendStr(k)
		sig := rec.AsmSigs[k]
		buf = append(buf, byte(sig.ABI))
		appendSlots(sig.Params)
		appendSlots(sig.Results)
	}
	return buf
}

func decodeDiskL2Index(raw []byte) (diskL2Index, bool) {
	if len(raw) < 4+4+32+8+1 {
		return diskL2Index{}, false
	}
	if raw[0] != diskL2IdxBinMagic[0] || raw[1] != diskL2IdxBinMagic[1] || raw[2] != diskL2IdxBinMagic[2] || raw[3] != diskL2IdxBinMagic[3] {
		return diskL2Index{}, false
	}
	off := 4
	readU32 := func() (uint32, bool) {
		if off+4 > len(raw) {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(raw[off : off+4])
		off += 4
		return v, true
	}
	readU64 := func() (uint64, bool) {
		if off+8 > len(raw) {
			return 0, false
		}
		v := binary.LittleEndian.Uint64(raw[off : off+8])
		off += 8
		return v, true
	}
	readByte := func() (byte, bool) {
		if off >= len(raw) {
			return 0, false
		}
		b := raw[off]
		off++
		return b, true
	}
	readStr := func() (string, bool) {
		n, ok := readU32()
		if !ok || int(n) < 0 || off+int(n) > len(raw) {
			return "", false
		}
		s := string(raw[off : off+int(n)])
		off += int(n)
		return s, true
	}
	readBytes := func() ([]byte, bool) {
		n, ok := readU32()
		if !ok || int(n) < 0 || off+int(n) > len(raw) {
			return nil, false
		}
		if n == 0 {
			return nil, true
		}
		b := make([]byte, n)
		copy(b, raw[off:off+int(n)])
		off += int(n)
		return b, true
	}
	readStrSlice := func() ([]string, bool) {
		n, ok := readU32()
		if !ok || n > 1<<20 {
			return nil, false
		}
		if n == 0 {
			return nil, true
		}
		xs := make([]string, n)
		for i := range xs {
			s, sok := readStr()
			if !sok {
				return nil, false
			}
			xs[i] = s
		}
		return xs, true
	}
	readSlots := func() ([]plan9asm.Slot, bool) {
		n, ok := readU32()
		if !ok || n > 1<<16 {
			return nil, false
		}
		if n == 0 {
			return nil, true
		}
		slots := make([]plan9asm.Slot, n)
		for i := range slots {
			name, ok1 := readStr()
			kind, ok2 := readByte()
			hasOff, ok3 := readByte()
			sOff, ok4 := readU64()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return nil, false
			}
			slots[i] = plan9asm.Slot{
				Name:      name,
				Kind:      plan9asm.SlotKind(kind),
				HasOffset: hasOff != 0,
				Offset:    int64(sOff),
			}
		}
		return slots, true
	}

	ver, ok := readU32()
	if !ok || int(ver) != diskFrontendCacheVersion {
		return diskL2Index{}, false
	}
	var rec diskL2Index
	rec.Version = int(ver)
	copy(rec.SummaryDigest[:], raw[off:off+32])
	off += 32
	srcBytes, ok := readU64()
	if !ok {
		return diskL2Index{}, false
	}
	rec.SrcBytes = int64(srcBytes)
	flags, ok := readByte()
	if !ok {
		return diskL2Index{}, false
	}
	rec.HasPkgInit = flags&(1<<0) != 0
	rec.DefinesMain = flags&(1<<1) != 0
	rec.HasGCRoots = flags&(1<<2) != 0
	rec.HasTypelinks = flags&(1<<3) != 0
	rec.HasAsm = flags&(1<<4) != 0
	hasCgo := flags&(1<<5) != 0

	rec.GoVersion, ok = readStr()
	if !ok {
		return diskL2Index{}, false
	}
	if hasCgo {
		cm := &diskCgoMeta{}
		if cm.PkgDir, ok = readStr(); !ok || off+64 > len(raw) {
			return diskL2Index{}, false
		}
		copy(cm.SrcDigest[:], raw[off:off+32])
		copy(cm.CgoHash[:], raw[off+32:off+64])
		off += 64
		if cm.CPPFlags, ok = readStrSlice(); !ok {
			return diskL2Index{}, false
		}
		if cm.CFlags, ok = readStrSlice(); !ok {
			return diskL2Index{}, false
		}
		if cm.LDFlags, ok = readStrSlice(); !ok {
			return diskL2Index{}, false
		}
		if cm.DarwinFrameworks, ok = readStrSlice(); !ok {
			return diskL2Index{}, false
		}
		if cm.CompanionC, ok = readBytes(); !ok {
			return diskL2Index{}, false
		}
		if cm.ExportHeader, ok = readBytes(); !ok {
			return diskL2Index{}, false
		}
		rec.CgoMeta = cm
	}

	if rec.AsmGoAsmH, ok = readStr(); !ok {
		return diskL2Index{}, false
	}
	nAliases, ok := readU32()
	if !ok || nAliases > 1<<20 {
		return diskL2Index{}, false
	}
	if nAliases > 0 {
		rec.AsmSymAliases = make(map[string]string, nAliases)
		for range nAliases {
			k, ok1 := readStr()
			v, ok2 := readStr()
			if !ok1 || !ok2 {
				return diskL2Index{}, false
			}
			rec.AsmSymAliases[k] = v
		}
	}
	nSigs, ok := readU32()
	if !ok || nSigs > 1<<20 {
		return diskL2Index{}, false
	}
	if nSigs > 0 {
		rec.AsmSigs = make(map[string]plan9asm.FuncSig, nSigs)
		for range nSigs {
			k, ok1 := readStr()
			abi, ok2 := readByte()
			params, ok3 := readSlots()
			results, ok4 := readSlots()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return diskL2Index{}, false
			}
			rec.AsmSigs[k] = plan9asm.FuncSig{
				ABI:     plan9asm.ABI(abi),
				Params:  params,
				Results: results,
			}
		}
	}
	if off != len(raw) {
		return diskL2Index{}, false
	}
	return rec, true
}

func loadDiskL2Index(dc *DiskCache, l2Key [32]byte) (*diskL2Index, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2idx-v3", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	rec, ok := decodeDiskL2Index(raw)
	if !ok {
		return nil, false
	}
	return &rec, true
}

func saveDiskL2Index(dc *DiskCache, l2Key [32]byte, e *l2Entry) {
	if dc == nil || e == nil {
		return
	}
	saveDiskL2IndexRecord(dc, l2Key, snapshotDiskL2Index(e))
}

func saveDiskL2IndexRecord(dc *DiskCache, l2Key [32]byte, rec diskL2Index) {
	if dc == nil {
		return
	}
	raw := encodeDiskL2Index(rec)
	_, _ = dc.PutBytes(deriveDiskKey("llgo-disk-l2idx-v3", l2Key), raw)
}

func loadKeyManifestRefs(dc *DiskCache, manifestKey [32]byte, allowEmpty bool) ([]ArtifactRef, bool) {
	return loadKeyManifestRefsWithPCLN(dc, manifestKey, allowEmpty, false)
}

func loadKeyManifestRefsWithPCLN(dc *DiskCache, manifestKey [32]byte, allowEmpty, needPCLN bool) ([]ArtifactRef, bool) {
	ref, hit, err := dc.Get(manifestKey)
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	if len(raw) >= 8 &&
		raw[0] == keyManifestBinMagic[0] && raw[1] == keyManifestBinMagic[1] &&
		raw[2] == keyManifestBinMagic[2] && raw[3] == keyManifestBinMagic[3] {
		count := int(binary.LittleEndian.Uint32(raw[4:8]))
		if count < 0 || 8+count*32 != len(raw) {
			return nil, false
		}
		if count == 0 {
			if allowEmpty {
				return nil, true
			}
			return nil, false
		}
		refs := make([]ArtifactRef, count)
		for i := range count {
			var k [32]byte
			copy(k[:], raw[8+i*32:8+(i+1)*32])
			sRef, sHit := getCachedObjectRef(dc, k, needPCLN)
			if !sHit {
				return nil, false
			}
			refs[i] = sRef
		}
		return refs, true
	}

	var hexKeys []string
	if err := json.Unmarshal(raw, &hexKeys); err != nil {
		return nil, false
	}
	if len(hexKeys) == 0 {
		if allowEmpty {
			return nil, true
		}
		return nil, false
	}
	refs := make([]ArtifactRef, len(hexKeys))
	for i, hk := range hexKeys {
		b, err := hex.DecodeString(hk)
		if err != nil || len(b) != 32 {
			return nil, false
		}
		var k [32]byte
		copy(k[:], b)
		sRef, sHit := getCachedObjectRef(dc, k, needPCLN)
		if !sHit {
			return nil, false
		}
		refs[i] = sRef
	}
	return refs, true
}

func storeKeyManifest(dc *DiskCache, manifestKey [32]byte, keys [][32]byte) {
	buf := make([]byte, 8+len(keys)*32)
	copy(buf[0:4], keyManifestBinMagic[:])
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(keys)))
	for i, k := range keys {
		copy(buf[8+i*32:8+(i+1)*32], k[:])
	}
	_, _ = dc.PutBytes(manifestKey, buf)
}
