// Package objpcln extracts DWARF line/inline metadata from compiled native
// objects, patches dead-strippable embedded .llgo_pcln sections for ELF,
// Mach-O, and COFF objects, and builds/verifies external .pclntab containers.
package objpcln

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

const (
	FlagSkip         uint32 = 1 << 0
	FlagMainEntry    uint32 = 1 << 1
	FlagCompact      uint32 = 1 << 2 // payload uses canonical compact format
	FlagPCShift2     uint32 = 1 << 3 // all PC offsets & inline ranges are 4-byte aligned (shifted >> 2)
	FlagWrapper      uint32 = 1 << 4 // compiler-synthesized wrapper transparent to direct-defer recover()
	FlagCoroBoundary uint32 = 1 << 5 // runtime coroutine entry boundary (rtCoroRunInitial / rtCoroRunResume)
	FlagOutline      uint32 = 1 << 6 // compiler-synthesized $outline#N / .init$pN helper sharing parent Go function identity
	FlagCompactV4    uint32 = 1 << 7 // compact payload & pool use v4 factored bitstream and 32-entry restart blocks

	// Compact read-only embedded .llgo_pcln entry layout:
	//   +0: int32  fnRel        (PC-relative offset from entry+0 to function entry)
	//   +4: int32  payRel       (PC-relative offset from entry+4 to payload start)
	//   +8: uint32 sizeAndFlags (bits 0..23: fnSize clamped to 16 MiB - 1; bits 24..31: flags)
	EmbeddedEntrySize         = 12
	EmbeddedEntryAlign        = 4
	EmbeddedFnSizeMask uint32 = 0x00ffffff
	EmbeddedFlagsShift        = 24
)

// PackEmbeddedSizeFlags packs fnSize (clamped to 24 bits) and flags (8 bits)
// into a single uint32 word for a 12-byte embedded .llgo_pcln entry.
func PackEmbeddedSizeFlags(fnSize, flags uint32) uint32 {
	if fnSize > EmbeddedFnSizeMask {
		fnSize = EmbeddedFnSizeMask
	}
	return (fnSize & EmbeddedFnSizeMask) | ((flags & 0xff) << EmbeddedFlagsShift)
}

// UnpackEmbeddedSizeFlags unpacks fnSize and flags from sizeAndFlags.
func UnpackEmbeddedSizeFlags(sizeAndFlags uint32) (fnSize, flags uint32) {
	return sizeAndFlags & EmbeddedFnSizeMask, sizeAndFlags >> EmbeddedFlagsShift
}

// ObjectFormat identifies the native relocatable object container format.
type ObjectFormat uint8

const (
	FormatUnknown ObjectFormat = iota
	FormatMachO
	FormatELF
	FormatCOFF
)

// FormatFromTarget classifies a target Spec into its native object format and
// physical pointer size (4 or 8 bytes).
func FormatFromTarget(spec *target.Spec, fallbackPtrSize int64) (ObjectFormat, int64) {
	ptrSize := fallbackPtrSize
	if spec != nil && spec.PtrSize() > 0 {
		ptrSize = spec.PtrSize()
	}
	if ptrSize != 4 && ptrSize != 8 {
		ptrSize = 8
	}
	if spec == nil || spec.IsBareMetal() || spec.IsWasm() {
		return FormatUnknown, ptrSize
	}
	caps := spec.Caps()
	triple := strings.ToLower(spec.EffectiveTriple())
	switch {
	case spec.IsDarwin() || caps.Has(target.CapMachO) || strings.Contains(triple, "apple-darwin") || strings.Contains(triple, "apple-macosx") || strings.Contains(triple, "apple-ios"):
		return FormatMachO, ptrSize
	case spec.IsWindows() || caps.Has(target.CapCOFF) || strings.Contains(triple, "windows") || strings.Contains(triple, "mingw"):
		return FormatCOFF, ptrSize
	case spec.IsLinux() || caps.Has(target.CapELF) || strings.Contains(triple, "linux") || strings.Contains(triple, "elf"):
		return FormatELF, ptrSize
	default:
		return FormatUnknown, ptrSize
	}
}

// LineEntry maps a PC offset within a function to a (fileIdx, line) location.
type LineEntry struct {
	PCOff   uint32
	FileIdx uint32
	Line    uint32
}

// InlinedSite describes one inlined subroutine PC range within a physical function.
type InlinedSite struct {
	StartOff    uint32
	EndOff      uint32
	NameIdx     uint32
	CallFileIdx uint32
	CallLine    uint32
	ParentIdx   int32 // -1 = direct child of enclosing physical function
}

// FuncRecord holds extracted line and inline metadata for one compiled function.
type FuncRecord struct {
	AsmSym         string
	OrigSym        string
	GoName         string
	Addr           uint64
	FnSize         uint32
	Flags          uint32
	SymIdx         uint32
	FuncSecIdx     int
	ELFGroupSecIdx int
	IsCOMDAT       bool
	ELFGroup       string
	Files          []string
	fileIndex      map[string]uint32
	Lines          []LineEntry
	InlNames       []string
	inlIndex       map[string]uint32
	InlRanges      []InlinedSite
}

// InternFile records path (cleaned) in f.Files and returns its table index.
func (f *FuncRecord) InternFile(path string) uint32 {
	path = CleanFile(path)
	if f.fileIndex == nil {
		f.fileIndex = make(map[string]uint32, 4)
	}
	if idx, ok := f.fileIndex[path]; ok {
		return idx
	}
	idx := uint32(len(f.Files))
	f.Files = append(f.Files, path)
	f.fileIndex[path] = idx
	return idx
}

// InternInlName records an inlined callee name in f.InlNames and returns its index.
func (f *FuncRecord) InternInlName(name string) uint32 {
	if f.inlIndex == nil {
		f.inlIndex = make(map[string]uint32, 4)
	}
	if idx, ok := f.inlIndex[name]; ok {
		return idx
	}
	idx := uint32(len(f.InlNames))
	f.InlNames = append(f.InlNames, name)
	f.inlIndex[name] = idx
	return idx
}

// FormatGoFuncName converts an internal LLGo linker symbol into standard Go
// runtime symbol syntax:
//   - "(*pkg/path.Type).Method" -> "pkg/path.(*Type).Method"
//   - "(pkg/path.Type).Method"  -> "pkg/path.Type.Method"
//   - "main.main$func1"         -> "main.main.func1"
//   - "main.main$func1$func2"   -> "main.main.func1.2"
//   - "pkg.F$resume" / "$coro"  -> "pkg.F"
//   - C entry "main" in llgo.entry.main -> "runtime.main"
func FormatGoFuncName(cguID, sym string) string {
	if sym == "main" && cguID == "llgo.entry.main" {
		return "runtime.main"
	}
	s := sym
	if idx := strings.Index(s, ".__llgo_fmv_"); idx >= 0 {
		s = s[:idx]
	}
	for {
		switch {
		case strings.HasSuffix(s, "$rescoro"):
			s = strings.TrimSuffix(s, "$rescoro")
		case strings.HasSuffix(s, "$sb$resume"):
			s = strings.TrimSuffix(s, "$sb$resume")
		case strings.HasSuffix(s, "$resume"):
			s = strings.TrimSuffix(s, "$resume")
		case strings.HasSuffix(s, "$coro"):
			s = strings.TrimSuffix(s, "$coro")
		default:
			goto doneCoro
		}
	}
doneCoro:
	if base, ok := stripOutlineSuffix(s); ok {
		s = base
	}
	if strings.HasPrefix(s, "(") {
		if closeIdx := findMatchingParen(s); closeIdx > 1 && closeIdx+1 < len(s) && s[closeIdx+1] == '.' {
			recv := s[1:closeIdx]
			rest := s[closeIdx+2:]
			isPtr := false
			if strings.HasPrefix(recv, "*") {
				isPtr = true
				recv = recv[1:]
			}
			if pkg, typ, ok := splitPkgAndType(recv); ok {
				if isPtr {
					s = pkg + ".(*" + typ + ")." + rest
				} else {
					s = pkg + "." + typ + "." + rest
				}
			}
		}
	}
	if strings.Contains(s, "$func") {
		var sb strings.Builder
		sb.Grow(len(s))
		first := true
		for {
			idx := strings.Index(s, "$func")
			if idx < 0 {
				sb.WriteString(s)
				break
			}
			sb.WriteString(s[:idx])
			if first {
				sb.WriteString(".func")
				first = false
			} else {
				sb.WriteByte('.')
			}
			s = s[idx+len("$func"):]
		}
		s = sb.String()
	}
	return s
}

func findMatchingParen(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// splitPkgAndType splits "pkg/path.Type[args]" into ("pkg/path", "Type[args]").
func splitPkgAndType(recv string) (pkg, typ string, ok bool) {
	head := recv
	if br := strings.IndexByte(recv, '['); br >= 0 {
		head = recv[:br]
	}
	slash := strings.LastIndexByte(head, '/')
	searchFrom := 0
	if slash >= 0 {
		searchFrom = slash + 1
	}
	dot := strings.IndexByte(head[searchFrom:], '.')
	if dot <= 0 {
		return "", "", false
	}
	splitPos := searchFrom + dot
	return recv[:splitPos], recv[splitPos+1:], true
}

// isWrapperSkipSym reports compiler-synthesized wrapper symbols (carrying
// lir.AttrWrapper) that should be hidden from active Callers/panic traces.
func isWrapperSkipSym(sym string) bool {
	if sym == "" {
		return false
	}
	return strings.HasSuffix(sym, "$sb$resume") ||
		strings.HasSuffix(sym, "$deferUnwind") ||
		strings.HasSuffix(sym, "$resumeUnwind") ||
		strings.HasSuffix(sym, "$deferUnwind$resume") ||
		strings.HasSuffix(sym, ".$deferChain") ||
		strings.HasSuffix(sym, ".$deferChain$resume")
}

// ClassifyFlags computes runtime PCLN flags for a function symbol in cguID.
func ClassifyFlags(cguID, sym string) uint32 {
	if sym == "main" && cguID == "llgo.entry.main" {
		return FlagMainEntry
	}
	if (cguID == "runtime" || strings.HasPrefix(cguID, "runtime#")) &&
		(sym == "runtime.rtCoroRunInitial" || sym == "runtime.rtCoroRunResume") {
		return FlagCoroBoundary
	}
	switch sym {
	case "runtime.rtRuntimeErrorPanic",
		"runtime.rtRangeFuncPanic",
		"runtime.checkNil",
		"runtime.panicNil",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.panicBoundsCode",
		"runtime.panicdivide",
		"runtime.panicoverflow",
		"runtime.panicshift",
		"runtime.panicSliceConvert",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.panicunsafestringlen",
		"runtime.panicunsafestringnilptr",
		"runtime.ehBacktrace",
		"runtime.ehBacktraceWithFP",
		"runtime.ehWalkFPBacktrace",
		"runtime.ehBacktraceCallback",
		"runtime.ehCaptureInlineTrace",
		"runtime.ehInitPanicChainAndTrace",
		"runtime.ehRaisePanicVal",
		"runtime.ehRaiseFaultVal",
		"runtime.ehCheckUncaught",
		"runtime.ehBridgeRaiseNative",
		"runtime.ehBridgeResumeFault",
		"runtime.ehResumeFaultOrSetUnwind",
		"runtime.ehFaultAnchor",
		"runtime.rtPanicFault",
		"runtime.rtArm64FaultTrampoline",
		"runtime.panicDeferResume",
		"runtime.ehDrivePanicDeferChild",
		"runtime.goexitDeferResume",
		"__llgo_rt_capture_panic_stack",
		"runtime.rtCapturePanicStack",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallResume",
		"runtime.rtStepGRunInitial",
		"runtime.rtStepGResume",
		"runtime.rtRunCoroChain",
		"runtime.rtStepG",
		"runtime.rtRunMain":
		return FlagSkip
	}
	return 0
}

// CleanFile normalizes path separators and strips leading "./" segments.
func CleanFile(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	for strings.HasPrefix(path, "./") {
		path = path[2:]
	}
	if path == "" || path == "." {
		return ""
	}
	return path
}

func appendULEB128(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendPCLNString(dst []byte, s string) []byte {
	dst = appendULEB128(dst, uint64(len(s)))
	return append(dst, s...)
}

// EncodePayload encodes one function's metadata into a compact, pointer-free,
// self-contained read-only byte blob shared by both embedded .llgo_pcln
// sections and external .pclntab sidecars.
func EncodePayload(f *FuncRecord) []byte {
	var buf []byte
	buf = appendPCLNString(buf, f.GoName)

	buf = appendULEB128(buf, uint64(len(f.Files)))
	for _, fp := range f.Files {
		buf = appendPCLNString(buf, fp)
	}

	lines := slices.Clone(f.Lines)
	slices.SortFunc(lines, func(a, b LineEntry) int {
		if a.PCOff != b.PCOff {
			if a.PCOff < b.PCOff {
				return -1
			}
			return 1
		}
		return 0
	})
	compact := lines[:0]
	for _, le := range lines {
		if len(compact) > 0 {
			last := &compact[len(compact)-1]
			if last.PCOff == le.PCOff {
				*last = le
				continue
			}
			if last.FileIdx == le.FileIdx && last.Line == le.Line {
				continue
			}
		}
		compact = append(compact, le)
	}
	buf = appendULEB128(buf, uint64(len(compact)))
	var prevPC uint32
	for i, le := range compact {
		delta := le.PCOff
		if i > 0 {
			delta = le.PCOff - prevPC
		}
		prevPC = le.PCOff
		buf = appendULEB128(buf, uint64(delta))
		buf = appendULEB128(buf, uint64(le.FileIdx))
		buf = appendULEB128(buf, uint64(le.Line))
	}

	buf = appendULEB128(buf, uint64(len(f.InlNames)))
	for _, name := range f.InlNames {
		buf = appendPCLNString(buf, name)
	}

	buf = appendULEB128(buf, uint64(len(f.InlRanges)))
	for _, r := range f.InlRanges {
		buf = appendULEB128(buf, uint64(r.StartOff))
		buf = appendULEB128(buf, uint64(r.EndOff))
		buf = appendULEB128(buf, uint64(r.NameIdx))
		buf = appendULEB128(buf, uint64(r.CallFileIdx))
		buf = appendULEB128(buf, uint64(r.CallLine))
		parentPlus1 := uint64(0)
		if r.ParentIdx >= 0 {
			parentPlus1 = uint64(r.ParentIdx) + 1
		}
		buf = appendULEB128(buf, parentPlus1)
	}
	return buf
}

// ValidatePayload checks that raw is a complete, strictly in-bounds ULEB128
// PCLN payload (matching the runtime decoder's validation contract).
func ValidatePayload(raw []byte) error {
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: truncated or invalid ULEB128")
		}
		p += n
		return v, nil
	}
	readStr := func() error {
		n, err := readU()
		if err != nil {
			return err
		}
		if n > uint64(len(raw)-p) {
			return errors.New("objpcln: string exceeds payload bounds")
		}
		p += int(n)
		return nil
	}
	if err := readStr(); err != nil {
		return err
	}
	numFiles, err := readU()
	if err != nil {
		return err
	}
	for range numFiles {
		if err := readStr(); err != nil {
			return err
		}
	}
	numLines, err := readU()
	if err != nil {
		return err
	}
	for range numLines {
		if _, err := readU(); err != nil {
			return err
		}
		if _, err := readU(); err != nil {
			return err
		}
		if _, err := readU(); err != nil {
			return err
		}
	}
	numInlNames, err := readU()
	if err != nil {
		return err
	}
	for range numInlNames {
		if err := readStr(); err != nil {
			return err
		}
	}
	numInlRanges, err := readU()
	if err != nil {
		return err
	}
	for range numInlRanges {
		for range 6 {
			if _, err := readU(); err != nil {
				return err
			}
		}
	}
	if p != len(raw) {
		return fmt.Errorf("objpcln: trailing payload bytes (%d != %d)", p, len(raw))
	}
	return nil
}

// UnitFunc is the per-CGU cached PCLN function record serialized for external
// .pclntab assembly at link time.
type UnitFunc struct {
	AsmSym  string
	OrigSym string
	GoName  string
	FnSize  uint32
	Flags   uint32
	Payload []byte
}

var unitMagic = [8]byte{'L', 'L', 'G', 'P', 'U', 'N', 'I', 'T'}

// EncodeUnit serializes extracted FuncRecords for one CGU into a compact binary
// blob suitable for on-disk L3 caching.
func EncodeUnit(funcs []*FuncRecord) []byte {
	var buf bytes.Buffer
	buf.Write(unitMagic[:])
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(funcs)))
	buf.Write(hdr[:])
	writeBytes := func(b []byte) {
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(b)))
		buf.Write(hdr[:])
		buf.Write(b)
	}
	writeStr := func(s string) {
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(s)))
		buf.Write(hdr[:])
		buf.WriteString(s)
	}
	for _, f := range funcs {
		writeStr(f.AsmSym)
		writeStr(f.OrigSym)
		writeStr(f.GoName)
		binary.LittleEndian.PutUint32(hdr[:], f.FnSize)
		buf.Write(hdr[:])
		binary.LittleEndian.PutUint32(hdr[:], f.Flags)
		buf.Write(hdr[:])
		writeBytes(EncodePayload(f))
	}
	return buf.Bytes()
}

// DecodeUnit decodes a per-CGU PCLN blob produced by EncodeUnit.
func DecodeUnit(raw []byte) ([]UnitFunc, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) < 12 || !bytes.Equal(raw[:8], unitMagic[:]) {
		return nil, errors.New("objpcln: invalid unit header")
	}
	le := binary.LittleEndian
	count := le.Uint32(raw[8:12])
	p := 12
	// Each serialized UnitFunc consumes at least 6 uint32 fields (24 bytes):
	// asmSym len, origSym len, goName len, fnSize, flags, payload len.
	const minUnitFuncBytes = 24
	if uint64(count) > uint64(len(raw)-p)/minUnitFuncBytes {
		return nil, fmt.Errorf("objpcln: unit function count %d exceeds remaining %d bytes", count, len(raw)-p)
	}
	readBytes := func() ([]byte, error) {
		if p+4 > len(raw) {
			return nil, errors.New("objpcln: truncated unit length")
		}
		n := uint64(le.Uint32(raw[p : p+4]))
		p += 4
		if n > uint64(len(raw)-p) {
			return nil, errors.New("objpcln: truncated unit data")
		}
		out := raw[p : p+int(n)]
		p += int(n)
		return out, nil
	}
	readU32 := func() (uint32, error) {
		if p+4 > len(raw) {
			return 0, errors.New("objpcln: truncated unit uint32")
		}
		v := le.Uint32(raw[p : p+4])
		p += 4
		return v, nil
	}
	out := make([]UnitFunc, 0, count)
	for range count {
		asmSym, err := readBytes()
		if err != nil {
			return nil, err
		}
		origSym, err := readBytes()
		if err != nil {
			return nil, err
		}
		goName, err := readBytes()
		if err != nil {
			return nil, err
		}
		fnSize, err := readU32()
		if err != nil {
			return nil, err
		}
		flags, err := readU32()
		if err != nil {
			return nil, err
		}
		payload, err := readBytes()
		if err != nil {
			return nil, err
		}
		out = append(out, UnitFunc{
			AsmSym:  string(asmSym),
			OrigSym: string(origSym),
			GoName:  string(goName),
			FnSize:  fnSize,
			Flags:   flags,
			Payload: slices.Clone(payload),
		})
	}
	if p != len(raw) {
		return nil, fmt.Errorf("objpcln: trailing unit bytes (%d != %d)", p, len(raw))
	}
	return out, nil
}

// External .pclntab binary container constants (kept in lockstep with
// internal/runtime/overlay/_files/runtime/pclntab_external.go).
const (
	ExternalMagic       = "LLGOPCLN"
	ExternalVersion     = uint32(1)
	ExternalHeaderSize  = 64
	ExternalEntrySize   = 24
	ExternalTrailerSize = 32
	ExternalMaxSize     = 64 << 20

	ExternalFlag64Bit uint32 = 1 << 0

	ExternalOSUnknown uint32 = 0
	ExternalOSDarwin  uint32 = 1
	ExternalOSLinux   uint32 = 2
	ExternalOSWasm    uint32 = 3

	ExternalArchUnknown uint32 = 0
	ExternalArchAMD64   uint32 = 1
	ExternalArchARM64   uint32 = 2
	ExternalArchWasm    uint32 = 3

	// Fingerprint kind bits (bits 7..8 of ExternalHeader.Flags):
	//   0 = SHA-256 of the full executable file (fallback when no build ID exists)
	//   1 = Mach-O LC_UUID (16-byte UUID in Fingerprint[0:16], zero-padded)
	//   2 = ELF NT_GNU_BUILD_ID (SHA-256("GNU_BUILD_ID\x00" || id) in Fingerprint)
	ExternalFPShift      uint32 = 7
	ExternalFPMask       uint32 = 3 << ExternalFPShift
	ExternalFPFileSHA256 uint32 = 0
	ExternalFPMachOUUID  uint32 = 1
	ExternalFPELFBuildID uint32 = 2
)

// EncodeExternalFlags packs pointer width, GOOS, and GOARCH into the 32-bit
// ExternalHeader.Flags field with ExternalFPFileSHA256.
func EncodeExternalFlags(goos, goarch string, ptrSize int) uint32 {
	return EncodeExternalFlagsWithFP(goos, goarch, ptrSize, ExternalFPFileSHA256)
}

// EncodeExternalFlagsWithFP packs pointer width, GOOS, GOARCH, and the binary
// fingerprint kind into the 32-bit ExternalHeader.Flags field.
func EncodeExternalFlagsWithFP(goos, goarch string, ptrSize int, fpKind uint32) uint32 {
	var f uint32
	if ptrSize == 8 {
		f |= ExternalFlag64Bit
	}
	var osID uint32
	switch strings.ToLower(goos) {
	case "darwin":
		osID = ExternalOSDarwin
	case "linux":
		osID = ExternalOSLinux
	case "wasip1", "js", "wasm":
		osID = ExternalOSWasm
	}
	var archID uint32
	switch strings.ToLower(goarch) {
	case "amd64":
		archID = ExternalArchAMD64
	case "arm64":
		archID = ExternalArchARM64
	case "wasm", "wasm32", "wasm64":
		archID = ExternalArchWasm
	}
	return f | (osID << 1) | (archID << 4) | ((fpKind << ExternalFPShift) & ExternalFPMask)
}

// ExternalFingerprintKind extracts the fingerprint kind from ExternalHeader.Flags.
func ExternalFingerprintKind(flags uint32) uint32 {
	return (flags & ExternalFPMask) >> ExternalFPShift
}

// ExternalHeader is the 64-byte little-endian header of an external .pclntab file.
type ExternalHeader struct {
	Magic        [8]byte
	Version      uint32
	Flags        uint32
	Fingerprint  [32]byte
	AnchorPC     uint64
	EntryCount   uint32
	PayloadBytes uint32
}

// ExternalEntry is one 24-byte sorted function entry in an external .pclntab file.
type ExternalEntry struct {
	LinkedPC      uint64
	FnSize        uint32
	Flags         uint32
	PayloadOffset uint32
	PayloadLen    uint32
}
