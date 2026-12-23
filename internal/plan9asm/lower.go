package plan9asm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

const (
	maxScalarAggregateBytes = 64
	maxGloblSize            = 256 << 20 // 256 MiB cap to prevent OOM on malformed GLOBL
)

// Compile preprocesses, parses, and lowers one or more Plan 9 assembly source
// files into a verified *lir.CGU ready for Stage 7 backend code generation.
func Compile(cfg Config, files []SourceFile) (*lir.CGU, error) {
	var bag diag.Bag
	if cfg.Target == nil {
		addErr(&bag, "PLAN9001", diag.Span{}, "nil target.Spec in plan9asm.Config")
		return nil, newDiagError(&bag)
	}
	arch := cfg.Target.GOARCH
	if arch != "amd64" && arch != "arm64" {
		addErr(&bag, "PLAN9002", diag.Span{}, "unsupported Plan 9 assembly architecture %q (supported: amd64, arm64)", arch)
		return nil, newDiagError(&bag)
	}

	unit, err := Parse(cfg, files)
	if err != nil {
		return nil, err
	}

	ptrSize := cfg.Target.PtrSize()
	if ptrSize != 4 && ptrSize != 8 {
		ptrSize = 8
	}
	cguID := cfg.ID
	if cguID == "" {
		if cfg.PkgPath != "" {
			cguID = cfg.PkgPath + ".plan9asm"
		} else {
			cguID = "plan9asm"
		}
	}

	cgu := lir.NewCGU(cguID, ptrSize)
	cgu.Hash = computeCGUHash(cfg, files)
	tc := newTypeCache(cgu, ptrSize)
	resolver := newSymResolver(cfg.PkgPath, unit)

	lowerGlobals(cgu, tc, unit, resolver, &bag)
	seenFuncs := make(map[string]bool, len(unit.Funcs))
	for fnIdx, tf := range unit.Funcs {
		sym := resolver.funcNames[tf]
		if seenFuncs[sym] {
			addErr(&bag, "PLAN9041", tf.Span, "duplicate TEXT function definition for %q", sym)
			continue
		}
		seenFuncs[sym] = true
		lowerFunc(cfg, cgu, tc, tf, fnIdx, arch, resolver, &bag)
	}

	if bag.HasErrors() {
		return nil, newDiagError(&bag)
	}
	if err := cgu.Verify(); err != nil {
		addErr(&bag, "PLAN9090", diag.Span{}, "emitted CGU failed LIR verification: %v", err)
		return nil, newDiagError(&bag)
	}
	if err := cgu.VerifyAggregateLimit(maxScalarAggregateBytes); err != nil {
		addErr(&bag, "PLAN9091", diag.Span{}, "emitted CGU exceeded scalar aggregate limit: %v", err)
		return nil, newDiagError(&bag)
	}
	return cgu, nil
}

func computeCGUHash(cfg Config, files []SourceFile) [32]byte {
	h := sha256.New()
	h.Write([]byte(cfg.PkgPath))
	h.Write([]byte{0})
	if cfg.Target != nil {
		h.Write([]byte(cfg.Target.Triple + "\x00" + cfg.Target.GOARCH + "\x00" + cfg.Target.GOOS))
	}
	h.Write([]byte{0})
	for _, f := range files {
		h.Write([]byte(f.Name))
		h.Write([]byte{0})
		h.Write(f.Data)
		h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

type typeCache struct {
	cgu     *lir.CGU
	ptrSize int64
	voidT   lir.TypeID
	i1T     lir.TypeID
	i8T     lir.TypeID
	i16T    lir.TypeID
	i32T    lir.TypeID
	i64T    lir.TypeID
	f32T    lir.TypeID
	f64T    lir.TypeID
	ptrT    lir.TypeID
}

func newTypeCache(cgu *lir.CGU, ptrSize int64) *typeCache {
	return &typeCache{
		cgu: cgu, ptrSize: ptrSize,
		voidT: cgu.AddType(lir.PhysVoid, 0, 1),
		i1T:   cgu.AddType(lir.PhysI1, 1, 1),
		i8T:   cgu.AddType(lir.PhysI8, 1, 1),
		i16T:  cgu.AddType(lir.PhysI16, 2, 2),
		i32T:  cgu.AddType(lir.PhysI32, 4, 4),
		i64T:  cgu.AddType(lir.PhysI64, 8, 8),
		f32T:  cgu.AddType(lir.PhysF32, 4, 4),
		f64T:  cgu.AddType(lir.PhysF64, 8, 8),
		ptrT:  cgu.AddType(lir.PhysPtr, ptrSize, ptrSize),
	}
}

func (tc *typeCache) forSlot(k SlotKind) lir.TypeID {
	switch k {
	case SlotI8:
		return tc.i8T
	case SlotI16:
		return tc.i16T
	case SlotI32:
		return tc.i32T
	case SlotI64:
		return tc.i64T
	case SlotF32:
		return tc.f32T
	case SlotF64:
		return tc.f64T
	case SlotPtr:
		return tc.ptrT
	case SlotUintptr:
		if tc.ptrSize == 4 {
			return tc.i32T
		}
		return tc.i64T
	default:
		return tc.i64T
	}
}

type localKey struct {
	fileIdx int
	sym     string
}

type symResolver struct {
	pkgPath   string
	localMap  map[localKey]string
	funcNames map[*TextFunc]string
	abi0Names map[string]string
}

func newSymResolver(pkgPath string, unit *Unit) *symResolver {
	r := &symResolver{
		pkgPath:   pkgPath,
		localMap:  make(map[localKey]string),
		funcNames: make(map[*TextFunc]string),
		abi0Names: make(map[string]string),
	}
	localFiles := make(map[string]map[int]bool)
	record := func(fi int, sym string) {
		if localFiles[sym] == nil {
			localFiles[sym] = make(map[int]bool)
		}
		localFiles[sym][fi] = true
	}
	for _, g := range unit.Globls {
		if g.FileLocal {
			record(g.FileIdx, g.Sym)
		}
	}
	for _, tf := range unit.Funcs {
		if tf.FileLocal {
			record(tf.FileIdx, tf.Sym)
		}
	}
	for sym, fileSet := range localFiles {
		files := make([]int, 0, len(fileSet))
		for fi := range fileSet {
			files = append(files, fi)
		}
		slices.Sort(files)
		for idx, fi := range files {
			mapped := sym
			if idx > 0 {
				mapped = fmt.Sprintf("%s$f%d", sym, fi)
			}
			r.localMap[localKey{fileIdx: fi, sym: sym}] = mapped
		}
	}
	hasInternal := make(map[string]bool)
	for _, tf := range unit.Funcs {
		if tf.ABI == ABIInternal {
			hasInternal[r.resolve(tf.FileIdx, tf.Sym, tf.FileLocal)] = true
		}
	}
	for _, tf := range unit.Funcs {
		base := r.resolve(tf.FileIdx, tf.Sym, tf.FileLocal)
		name := base
		if tf.ABI == ABI0 && hasInternal[base] {
			name = base + ".abi0"
			r.abi0Names[base] = name
		}
		r.funcNames[tf] = name
	}
	return r
}

func (r *symResolver) resolve(fileIdx int, sym string, fileLocal bool) string {
	if fileLocal {
		if mapped, ok := r.localMap[localKey{fileIdx: fileIdx, sym: sym}]; ok {
			return mapped
		}
	}
	return sym
}

func (r *symResolver) resolveRaw(fileIdx int, rawSym string) string {
	sym, abi, fileLocal := CanonicalSym(r.pkgPath, rawSym)
	name := r.resolve(fileIdx, sym, fileLocal)
	if abi == ABI0 {
		if mapped, ok := r.abi0Names[name]; ok {
			return mapped
		}
	}
	return name
}

// --- DATA + GLOBL Lowering ---

type globalAccum struct {
	globl    GloblStmt
	hasGlobl bool
	data     []DataStmt
}

func lowerGlobals(cgu *lir.CGU, tc *typeCache, unit *Unit, res *symResolver, bag *diag.Bag) {
	var order []string
	byKey := make(map[string]*globalAccum)
	get := func(sym string) *globalAccum {
		if acc, ok := byKey[sym]; ok {
			return acc
		}
		acc := &globalAccum{}
		byKey[sym] = acc
		order = append(order, sym)
		return acc
	}
	for _, g := range unit.Globls {
		sym := res.resolve(g.FileIdx, g.Sym, g.FileLocal)
		acc := get(sym)
		if acc.hasGlobl {
			addErr(bag, "PLAN9031", g.Span, "duplicate GLOBL definition for %q", sym)
			continue
		}
		acc.globl, acc.hasGlobl = g, true
	}
	for _, d := range unit.Data {
		sym := res.resolve(d.FileIdx, d.Sym, d.FileLocal)
		get(sym).data = append(get(sym).data, d)
	}

	for _, sym := range order {
		acc := byKey[sym]
		if !acc.hasGlobl {
			addErr(bag, "PLAN9030", acc.data[0].Span, "DATA symbol %q has no matching GLOBL declaration", sym)
			continue
		}
		g := acc.globl
		size := g.Size
		if size < 0 || size > maxGloblSize {
			addErr(bag, "PLAN9035", g.Span, "GLOBL %q size %d exceeds maximum allowed size %d", sym, size, maxGloblSize)
			continue
		}
		arrTID := cgu.AddArrayType(tc.i8T, size)

		var buf []byte
		var relocs []lir.Reloc
		hasNonZero := false
		maxWidth := int64(1)
		if len(acc.data) > 0 {
			buf = make([]byte, size)
		}

		for _, d := range acc.data {
			if d.Offset < 0 || d.Width <= 0 || d.Width > size || d.Offset > size-d.Width {
				addErr(bag, "PLAN9032", d.Span, "DATA write at offset %d width %d out of bounds for GLOBL %q of size %d",
					d.Offset, d.Width, sym, size)
				continue
			}
			end := d.Offset + d.Width
			maxWidth = max(maxWidth, d.Width)
			switch d.Kind {
			case DataInt:
				if err := writeLEInt(buf[d.Offset:end], d.IntVal); err != nil {
					addErr(bag, "PLAN9033", d.Span, "DATA integer write for %q: %v", sym, err)
					continue
				}
				hasNonZero = hasNonZero || d.IntVal != 0
			case DataFloat:
				switch d.Width {
				case 4:
					bits := math.Float32bits(float32(d.FloatVal))
					binary.LittleEndian.PutUint32(buf[d.Offset:end], bits)
					hasNonZero = hasNonZero || bits != 0
				case 8:
					bits := math.Float64bits(d.FloatVal)
					binary.LittleEndian.PutUint64(buf[d.Offset:end], bits)
					hasNonZero = hasNonZero || bits != 0
				default:
					addErr(bag, "PLAN9033", d.Span, "DATA float write for %q requires width 4 or 8, got %d", sym, d.Width)
				}
			case DataString:
				if int64(len(d.StrVal)) > d.Width {
					addErr(bag, "PLAN9033", d.Span, "DATA string len %d exceeds width %d for %q", len(d.StrVal), d.Width, sym)
					continue
				}
				copy(buf[d.Offset:end], d.StrVal)
				hasNonZero = hasNonZero || len(d.StrVal) > 0
			case DataSymAddr:
				var relKind uint8
				switch d.Width {
				case tc.ptrSize:
					relKind = 1
				case 4:
					relKind = 2
				default:
					addErr(bag, "PLAN9034", d.Span, "DATA symbol relocation for %q requires width %d or 4, got %d", sym, tc.ptrSize, d.Width)
					continue
				}
				relocs = append(relocs, lir.Reloc{
					Offset: d.Offset,
					Sym:    res.resolve(d.FileIdx, d.TargetSym, d.TargetLoc),
					Addend: d.TargetOff,
					Kind:   relKind,
				})
				hasNonZero = true
			}
		}
		if !hasNonZero && len(relocs) == 0 {
			buf = nil
		}

		linkage, vis := lir.LinkExternal, lir.VisDefault
		switch {
		case g.FileLocal:
			linkage, vis = lir.LinkInternal, lir.VisHidden
		case g.Flags&FlagDupOK != 0:
			linkage = lir.LinkOnceODR
		}
		tls := lir.TLSNone
		if g.Flags&FlagTLSBSS != 0 {
			tls = lir.TLSInitialExec
		}
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym: sym, TypeID: arrTID, Linkage: linkage, Vis: vis, TLSModel: tls,
			Const: g.Flags&FlagROData != 0, Align: globalAlign(size, maxWidth),
			Data: buf, Relocs: relocs,
		})
	}
}

func writeLEInt(dst []byte, val uint64) error {
	switch len(dst) {
	case 1:
		dst[0] = byte(val)
	case 2:
		binary.LittleEndian.PutUint16(dst, uint16(val))
	case 4:
		binary.LittleEndian.PutUint32(dst, uint32(val))
	case 8:
		binary.LittleEndian.PutUint64(dst, val)
	default:
		return fmt.Errorf("unsupported integer DATA width %d (expected 1, 2, 4, or 8)", len(dst))
	}
	return nil
}

func globalAlign(size, maxWidth int64) int32 {
	switch {
	case size >= 32:
		return 32
	case size >= 16:
		return 16
	case size >= 8 || maxWidth >= 8:
		return 8
	case size >= 4 || maxWidth >= 4:
		return 4
	case size >= 2 || maxWidth >= 2:
		return 2
	default:
		return 1
	}
}

// --- Signature Resolution & FP Slot Inference ---

type resolvedSlot struct {
	name   string
	kind   SlotKind
	typeID lir.TypeID
	offset int64
	size   int64
	isOut  bool
	index  int
}

type resolvedSig struct {
	params     []resolvedSlot
	results    []resolvedSlot
	byOffset   map[int64]resolvedSlot
	abi        ABI
	fromConfig bool
}

func resolveFuncSig(cfg Config, tf *TextFunc, canonicalSym string, tc *typeCache, arch string) resolvedSig {
	for _, key := range []string{canonicalSym, tf.Sym, tf.RawSym, strings.TrimPrefix(tf.Sym, cfg.PkgPath+".")} {
		if key == "" {
			continue
		}
		if sig, ok := cfg.Sigs[key]; ok {
			return buildResolvedSig(sig, tf.ABI, tc)
		}
	}
	return inferFuncSig(tf, tc, arch)
}

func buildResolvedSig(sig FuncSig, textABI ABI, tc *typeCache) resolvedSig {
	abi := textABI
	if abi == ABIDefault {
		abi = sig.ABI
	}
	if abi == ABIDefault {
		abi = ABI0
	}
	rs := resolvedSig{
		byOffset:   make(map[int64]resolvedSlot, len(sig.Params)+len(sig.Results)),
		abi:        abi,
		fromConfig: true,
	}
	var curOff int64
	layout := func(slots []Slot, isOut bool) []resolvedSlot {
		out := make([]resolvedSlot, len(slots))
		for i, s := range slots {
			sz := s.Kind.Size(tc.ptrSize)
			if s.HasOffset || s.Offset > 0 {
				curOff = s.Offset
			} else {
				curOff = alignUp(curOff, min(sz, tc.ptrSize))
			}
			rsSlot := resolvedSlot{
				name: s.Name, kind: s.Kind, typeID: tc.forSlot(s.Kind),
				offset: curOff, size: sz, isOut: isOut, index: i,
			}
			out[i] = rsSlot
			rs.byOffset[curOff] = rsSlot
			curOff += sz
		}
		return out
	}
	rs.params = layout(sig.Params, false)
	curOff = alignUp(curOff, tc.ptrSize)
	rs.results = layout(sig.Results, true)
	return rs
}

type fpSlotInfo struct {
	offset   int64
	name     string
	kind     SlotKind
	read     bool
	written  bool
	addrTake bool
}

func inferFuncSig(tf *TextFunc, tc *typeCache, arch string) resolvedSig {
	abi := tf.ABI
	if abi == ABIDefault {
		abi = ABI0
	}
	rs := resolvedSig{byOffset: make(map[int64]resolvedSlot), abi: abi}
	slots := make(map[int64]*fpSlotInfo)

	for _, st := range tf.Stmts {
		if st.Kind != StmtInstr {
			continue
		}
		ins := st.Instr
		kind := inferSlotKindFromOp(ins.Op, arch, tc.ptrSize)
		isAddr := ins.Op == "LEAQ" || ins.Op == "LEAL" || ins.Op == "ADR"
		for idx, op := range ins.Operands {
			if op.MemBase != MemFP || (op.Kind != OpMem && op.Kind != OpSymAddr) {
				continue
			}
			k := kind
			if isLikelyPtrName(op.Sym) && k == SlotI64 {
				k = SlotPtr
			}
			info, ok := slots[op.Offset]
			if !ok {
				info = &fpSlotInfo{offset: op.Offset, name: op.Sym, kind: k}
				slots[op.Offset] = info
			}
			if info.name == "" {
				info.name = op.Sym
			}
			if k.Size(tc.ptrSize) > info.kind.Size(tc.ptrSize) || (info.kind == SlotI64 && k == SlotPtr) {
				info.kind = k
			}
			switch {
			case isAddr || op.Kind == OpSymAddr:
				info.addrTake = true
			case len(ins.Operands) == 1 && isSingleOpFPStore(ins.Op, arch):
				info.written = true
			case len(ins.Operands) >= 2 && idx == len(ins.Operands)-1 && isStoreToLastOp(ins.Op, arch):
				info.written = true
			default:
				info.read = true
			}
		}
	}
	if len(slots) == 0 {
		return rs
	}

	offsets := make([]int64, 0, len(slots))
	var maxReadOff int64 = -1
	for off, info := range slots {
		offsets = append(offsets, off)
		if info.read && off > maxReadOff {
			maxReadOff = off
		}
	}
	slices.Sort(offsets)

	for _, off := range offsets {
		info := slots[off]
		isOut := (info.written && !info.read) ||
			(info.addrTake && !info.read && (isLikelyResultName(info.name) || off > maxReadOff))
		slot := resolvedSlot{
			name: info.name, kind: info.kind, typeID: tc.forSlot(info.kind),
			offset: off, size: info.kind.Size(tc.ptrSize), isOut: isOut,
		}
		if isOut {
			slot.index = len(rs.results)
			rs.results = append(rs.results, slot)
		} else {
			slot.index = len(rs.params)
			rs.params = append(rs.params, slot)
		}
		rs.byOffset[off] = slot
	}
	return rs
}

func inferSlotKindFromOp(op, arch string, ptrSize int64) SlotKind {
	if arch == "amd64" && strings.HasPrefix(op, "SET") {
		return SlotI8
	}
	switch op {
	case "MOVB", "MOVBU", "MOVBZX", "MOVBLZX", "MOVBQZX", "MOVBLSX", "MOVBQSX", "CMPB", "INCB", "DECB", "NEGB", "NOTB":
		return SlotI8
	case "MOVW":
		if arch == "arm64" {
			return SlotI32
		}
		return SlotI16
	case "MOVH", "MOVHU", "MOVWLZX", "MOVWQZX", "INCW", "DECW", "NEGW", "NOTW":
		return SlotI16
	case "MOVL", "MOVWU", "ADDL", "SUBL", "CMPL", "INCL", "DECL", "NEGL", "NOTL":
		return SlotI32
	case "MOVSS", "FMOVS":
		return SlotF32
	case "MOVSD", "FMOVD":
		return SlotF64
	default:
		if ptrSize == 4 {
			return SlotI32
		}
		return SlotI64
	}
}

func isSingleOpFPStore(op, arch string) bool {
	if arch != "amd64" {
		return false
	}
	if strings.HasPrefix(op, "SET") {
		return true
	}
	switch op {
	case "INCB", "INCW", "INCL", "INCQ",
		"DECB", "DECW", "DECL", "DECQ",
		"NEGB", "NEGW", "NEGL", "NEGQ",
		"NOTB", "NOTW", "NOTL", "NOTQ",
		"POPW", "POPL", "POPQ",
		"BSWAPL", "BSWAPQ":
		return true
	}
	return false
}

func isStoreToLastOp(op, arch string) bool {
	if arch == "arm64" {
		switch op {
		case "MOVD", "MOVW", "MOVWU", "MOVH", "MOVHU", "MOVB", "MOVBU", "FMOVS", "FMOVD":
			return true
		}
		return false
	}
	return !strings.HasPrefix(op, "CMP") && !strings.HasPrefix(op, "TEST")
}

func isLikelyPtrName(name string) bool {
	return strings.HasSuffix(name, "_base") || strings.HasSuffix(name, "_ptr") ||
		name == "ptr" || name == "dst" || name == "src" || name == "dig" || name == "p"
}

func isLikelyResultName(name string) bool {
	return strings.HasPrefix(name, "ret") || strings.HasPrefix(name, "res") || name == "out" || name == "c"
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

// --- Function Lowering ---

func lowerFunc(
	cfg Config,
	cgu *lir.CGU,
	tc *typeCache,
	tf *TextFunc,
	fnIdx int,
	arch string,
	res *symResolver,
	bag *diag.Bag,
) {
	sym := res.funcNames[tf]
	sig := resolveFuncSig(cfg, tf, sym, tc, arch)

	params := make([]lir.ParamSpec, len(sig.params))
	for i, p := range sig.params {
		params[i] = lir.ParamSpec{TypeID: p.typeID}
	}
	results := make([]lir.TypeID, len(sig.results))
	for i, r := range sig.results {
		results[i] = r.typeID
	}

	linkage, vis := lir.LinkExternal, lir.VisDefault
	switch {
	case tf.FileLocal:
		linkage, vis = lir.LinkInternal, lir.VisHidden
	case tf.Flags&FlagDupOK != 0:
		linkage = lir.LinkOnceODR
	}
	spec := lir.FuncSpec{
		Sym:     sym,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: params, Results: results},
		Linkage: linkage,
		Vis:     vis,
		Attr:    lir.AttrNoUnwind,
	}

	if pureProg, ok := tryAnalyzePureLIR(tf, sig, tc, arch); ok {
		fn := cgu.AddFunc(spec)
		emitPureLIRFunc(fn, sig, pureProg, fn.AddBlock, fn.AddValue, fn.SetBlock)
		return
	}

	var (
		plan      asmPlan
		err       error
		lblPrefix = localLabelPrefix(cfg.Target)
	)
	if arch == "amd64" {
		plan, err = buildAMD64InlineAsm(tf, fnIdx, sig, res, lblPrefix)
	} else {
		plan, err = buildARM64InlineAsm(tf, fnIdx, sig, res, lblPrefix)
	}
	if err != nil {
		addErr(bag, "PLAN9040", tf.Span, "failed lowering %s (%s): %v", sym, arch, err)
		return
	}

	fn := cgu.AddFunc(spec)
	emitInlineAsmFunc(fn, tc, sig, plan, fn.AddBlock, fn.AddValue, fn.SetBlock)
}

// --- Pure-LIR Direct Lowering Fast Path ---

type pureStep struct {
	op     lir.Op
	typeID lir.TypeID
	auxInt int64
	auxSym string
	args   []int
}

type pureProgram struct {
	steps   []pureStep
	retRefs []int
}

type pureBinSpec struct {
	op   lir.Op
	is32 bool
}

var pureAMD64BinOps = map[string]pureBinSpec{
	"ADDQ": {lir.OpIAdd, false}, "ADDL": {lir.OpIAdd, true},
	"SUBQ": {lir.OpISub, false}, "SUBL": {lir.OpISub, true},
	"XORQ": {lir.OpXor, false}, "XORL": {lir.OpXor, true},
	"ANDQ": {lir.OpAnd, false}, "ANDL": {lir.OpAnd, true},
	"ORQ": {lir.OpOr, false}, "ORL": {lir.OpOr, true},
	"SHLQ": {lir.OpShl, false}, "SHLL": {lir.OpShl, true},
	"SHRQ": {lir.OpLShr, false}, "SHRL": {lir.OpLShr, true},
	"SARQ": {lir.OpAShr, false}, "SARL": {lir.OpAShr, true},
	"IMULQ": {lir.OpIMul, false},
}

var pureARM64BinOps = map[string]pureBinSpec{
	"ADD": {lir.OpIAdd, false}, "ADDW": {lir.OpIAdd, true},
	"SUB": {lir.OpISub, false}, "SUBW": {lir.OpISub, true},
	"EOR": {lir.OpXor, false}, "EORW": {lir.OpXor, true},
	"AND": {lir.OpAnd, false}, "ANDW": {lir.OpAnd, true},
	"ORR": {lir.OpOr, false}, "ORRW": {lir.OpOr, true},
	"LSL": {lir.OpShl, false}, "LSLW": {lir.OpShl, true},
	"LSR": {lir.OpLShr, false}, "LSRW": {lir.OpLShr, true},
	"ASR": {lir.OpAShr, false}, "ASRW": {lir.OpAShr, true},
	"MUL": {lir.OpIMul, false}, "MULW": {lir.OpIMul, true},
}

type pureHWSpec struct {
	name string
	is32 bool
}

var pureAMD64HWOps = map[string]pureHWSpec{
	"BSWAPQ": {"bswap", false}, "BSWAPL": {"bswap", true},
	"POPCNTQ": {"ctpop", false}, "POPCNTL": {"ctpop", true},
	"TZCNTQ": {"cttz", false}, "LZCNTQ": {"ctlz", false},
}

var pureARM64HWOps = map[string]pureHWSpec{
	"REV": {"bswap", false}, "REVW": {"bswap", true},
	"CLZ": {"ctlz", false}, "CLZW": {"ctlz", true},
}

func tryAnalyzePureLIR(tf *TextFunc, sig resolvedSig, tc *typeCache, arch string) (pureProgram, bool) {
	if tf.FrameSize != 0 {
		return pureProgram{}, false
	}
	for _, st := range tf.Stmts {
		if st.Kind == StmtLabel {
			return pureProgram{}, false
		}
	}

	nParams := len(sig.params)
	valTypes := make([]lir.TypeID, nParams)
	for i, p := range sig.params {
		valTypes[i] = p.typeID
	}
	var steps []pureStep
	addStep := func(op lir.Op, tid lir.TypeID, auxInt int64, auxSym string, args ...int) int {
		id := nParams + len(steps)
		steps = append(steps, pureStep{op: op, typeID: tid, auxInt: auxInt, auxSym: auxSym, args: slices.Clone(args)})
		valTypes = append(valTypes, tid)
		return id
	}
	castTo := func(ref int, dstTID lir.TypeID) (int, bool) {
		srcTID := valTypes[ref]
		if srcTID == dstTID {
			return ref, true
		}
		srcT, dstT := tc.cgu.Type(srcTID), tc.cgu.Type(dstTID)
		if srcT.Kind() == lir.PhysPtr && dstT.Kind() == lir.PhysI64 {
			return addStep(lir.OpPtrToInt, dstTID, 0, "", ref), true
		}
		if srcT.Kind() == lir.PhysI64 && dstT.Kind() == lir.PhysPtr {
			return addStep(lir.OpIntToPtr, dstTID, 0, "", ref), true
		}
		if isIntPhys(srcT.Kind()) && isIntPhys(dstT.Kind()) {
			if dstT.Size() < srcT.Size() {
				return addStep(lir.OpTrunc, dstTID, 0, "", ref), true
			}
			if dstT.Size() > srcT.Size() {
				return addStep(lir.OpZExt, dstTID, 0, "", ref), true
			}
		}
		return 0, false
	}

	regs := make(map[string]int)
	outs := make(map[int]int)
	if sig.abi == ABIInternal {
		intRegs := abiInternalIntRegs(arch)
		for i, p := range sig.params {
			if p.kind == SlotF32 || p.kind == SlotF64 || i >= len(intRegs) {
				return pureProgram{}, false
			}
			regs[intRegs[i]] = i
		}
	}

	memAddr := func(op Operand) (int, bool) {
		if op.IndexReg != "" {
			return 0, false
		}
		cr, ok := canonicalGPReg(op.BaseReg, arch)
		if !ok {
			return 0, false
		}
		baseRef, exists := regs[cr]
		if !exists {
			return 0, false
		}
		ptrRef, ok := castTo(baseRef, tc.ptrT)
		if !ok {
			return 0, false
		}
		if op.Offset != 0 {
			offRef := addStep(lir.OpConstInt, tc.i64T, op.Offset, "")
			ptrRef = addStep(lir.OpGEP, tc.ptrT, 0, "", ptrRef, offRef)
		}
		return ptrRef, true
	}

	readVal := func(op Operand, wantTID lir.TypeID) (int, bool) {
		switch op.Kind {
		case OpImm:
			return addStep(lir.OpConstInt, wantTID, op.Imm, ""), true
		case OpReg:
			if arch == "arm64" && op.Reg == "ZR" {
				return addStep(lir.OpConstInt, wantTID, 0, ""), true
			}
			cr, ok := canonicalGPReg(op.Reg, arch)
			if !ok {
				return 0, false
			}
			ref, exists := regs[cr]
			if !exists {
				return 0, false
			}
			return castTo(ref, wantTID)
		case OpMem:
			if op.MemBase == MemFP {
				slot, ok := sig.byOffset[op.Offset]
				if !ok || slot.isOut {
					return 0, false
				}
				return castTo(slot.index, wantTID)
			}
			if op.MemBase == MemReg {
				ptrRef, ok := memAddr(op)
				if !ok {
					return 0, false
				}
				return addStep(lir.OpLoad, wantTID, tc.cgu.Type(wantTID).Align(), "", ptrRef), true
			}
		}
		return 0, false
	}

	writeVal := func(dst Operand, ref int, storeTID lir.TypeID) bool {
		switch dst.Kind {
		case OpReg:
			cr, ok := canonicalGPReg(dst.Reg, arch)
			if !ok {
				return false
			}
			regs[cr] = ref
			return true
		case OpMem:
			if dst.MemBase == MemFP {
				slot, ok := sig.byOffset[dst.Offset]
				if !ok || !slot.isOut {
					return false
				}
				casted, ok := castTo(ref, slot.typeID)
				if !ok {
					return false
				}
				outs[slot.index] = casted
				return true
			}
			if dst.MemBase == MemReg {
				ptrRef, ok := memAddr(dst)
				if !ok {
					return false
				}
				casted, ok := castTo(ref, storeTID)
				if !ok {
					return false
				}
				addStep(lir.OpStore, tc.voidT, tc.cgu.Type(storeTID).Align(), "", ptrRef, casted)
				return true
			}
		}
		return false
	}

	sawRet, pendingRep := false, false
	for _, st := range tf.Stmts {
		if sawRet {
			return pureProgram{}, false
		}
		ins := st.Instr
		op := ins.Op
		if isIgnoredMetadataOp(op) || op == "NOP" {
			continue
		}
		if arch == "amd64" && op == "REP" && len(ins.Operands) == 0 {
			pendingRep = true
			continue
		}
		if pendingRep {
			pendingRep = false
			if arch == "amd64" && op == "MOVSB" && len(ins.Operands) == 0 {
				dstRef, ok1 := regs["DI"]
				srcRef, ok2 := regs["SI"]
				cntRef, ok3 := regs["CX"]
				if !ok1 || !ok2 || !ok3 {
					return pureProgram{}, false
				}
				dstP, ok1 := castTo(dstRef, tc.ptrT)
				srcP, ok2 := castTo(srcRef, tc.ptrT)
				cnt, ok3 := castTo(cntRef, tc.i64T)
				if !ok1 || !ok2 || !ok3 {
					return pureProgram{}, false
				}
				addStep(lir.OpMemcpy, tc.voidT, 1, "", dstP, srcP, cnt)
				continue
			}
			return pureProgram{}, false
		}
		if op == "RET" && len(ins.Operands) == 0 {
			sawRet = true
			continue
		}

		if movTID, signExt, isMov := pureMovSpec(op, tc, arch); isMov && len(ins.Operands) == 2 {
			wantTID := movTID
			if movTID == tc.i64T {
				if ins.Operands[0].Kind == OpMem && ins.Operands[0].MemBase == MemFP {
					if slot, ok := sig.byOffset[ins.Operands[0].Offset]; ok && slot.kind == SlotPtr {
						wantTID = tc.ptrT
					}
				} else if ins.Operands[0].Kind == OpReg {
					if cr, ok := canonicalGPReg(ins.Operands[0].Reg, arch); ok {
						if r, exists := regs[cr]; exists && valTypes[r] == tc.ptrT {
							wantTID = tc.ptrT
						}
					}
				}
			}
			ref, ok := readVal(ins.Operands[0], wantTID)
			if !ok {
				return pureProgram{}, false
			}
			// On arm64, narrow loads/moves into architectural 64-bit registers widen to i64
			// via sign-extension (MOVW/MOVH/MOVB) or zero-extension (MOVWU/MOVHU/MOVBU).
			if arch == "arm64" && ins.Operands[1].Kind == OpReg && movTID != tc.i64T && isIntPhys(tc.cgu.Type(valTypes[ref]).Kind()) && tc.cgu.Type(valTypes[ref]).Size() < 8 {
				if signExt {
					ref = addStep(lir.OpSExt, tc.i64T, 0, "", ref)
				} else {
					ref = addStep(lir.OpZExt, tc.i64T, 0, "", ref)
				}
			}
			if !writeVal(ins.Operands[1], ref, movTID) {
				return pureProgram{}, false
			}
			continue
		}

		if lirOp, opTID, isBin := pureBinOp(op, tc, arch); isBin {
			if lirOp == lir.OpXor && len(ins.Operands) == 2 &&
				ins.Operands[0].Kind == OpReg && ins.Operands[1].Kind == OpReg {
				c0, ok0 := canonicalGPReg(ins.Operands[0].Reg, arch)
				c1, ok1 := canonicalGPReg(ins.Operands[1].Reg, arch)
				if ok0 && ok1 && c0 == c1 {
					if !writeVal(ins.Operands[1], addStep(lir.OpConstInt, opTID, 0, ""), opTID) {
						return pureProgram{}, false
					}
					continue
				}
			}
			var lhsOp, rhsOp, dstOp Operand
			switch len(ins.Operands) {
			case 2:
				rhsOp, lhsOp, dstOp = ins.Operands[0], ins.Operands[1], ins.Operands[1]
			case 3:
				if arch != "arm64" {
					return pureProgram{}, false
				}
				rhsOp, lhsOp, dstOp = ins.Operands[0], ins.Operands[1], ins.Operands[2]
			default:
				return pureProgram{}, false
			}
			lhsRef, ok1 := readVal(lhsOp, opTID)
			rhsRef, ok2 := readVal(rhsOp, opTID)
			if !ok1 || !ok2 || !writeVal(dstOp, addStep(lirOp, opTID, 0, "", lhsRef, rhsRef), opTID) {
				return pureProgram{}, false
			}
			continue
		}

		if intrin, opTID, ok := pureHWIntrinsic(op, tc, arch); ok && (len(ins.Operands) == 1 || len(ins.Operands) == 2) {
			srcOp := ins.Operands[0]
			dstOp := ins.Operands[len(ins.Operands)-1]
			srcRef, ok := readVal(srcOp, opTID)
			if !ok || !writeVal(dstOp, addStep(lir.OpHWIntrinsic, opTID, 0, intrin, srcRef), opTID) {
				return pureProgram{}, false
			}
			continue
		}
		return pureProgram{}, false
	}
	if !sawRet || pendingRep {
		return pureProgram{}, false
	}

	retRefs := make([]int, len(sig.results))
	if sig.abi == ABIInternal && len(outs) == 0 && len(sig.results) > 0 {
		intRegs := abiInternalIntRegs(arch)
		for i, r := range sig.results {
			if i >= len(intRegs) {
				return pureProgram{}, false
			}
			ref, ok := regs[intRegs[i]]
			if !ok {
				return pureProgram{}, false
			}
			casted, ok := castTo(ref, r.typeID)
			if !ok {
				return pureProgram{}, false
			}
			retRefs[i] = casted
		}
	} else {
		for i := range sig.results {
			ref, ok := outs[i]
			if !ok {
				return pureProgram{}, false
			}
			retRefs[i] = ref
		}
	}
	return pureProgram{steps: steps, retRefs: retRefs}, true
}

func isIntPhys(k lir.PhysKind) bool {
	return k == lir.PhysI8 || k == lir.PhysI16 || k == lir.PhysI32 || k == lir.PhysI64
}

func pureMovSpec(op string, tc *typeCache, arch string) (tid lir.TypeID, signExtend bool, ok bool) {
	if arch == "amd64" {
		switch op {
		case "MOVQ":
			return tc.i64T, false, true
		case "MOVL":
			return tc.i32T, false, true
		case "MOVW":
			return tc.i16T, false, true
		case "MOVB":
			return tc.i8T, false, true
		}
		return 0, false, false
	}
	switch op {
	case "MOVD":
		return tc.i64T, false, true
	case "MOVW":
		return tc.i32T, true, true
	case "MOVWU":
		return tc.i32T, false, true
	case "MOVH":
		return tc.i16T, true, true
	case "MOVHU":
		return tc.i16T, false, true
	case "MOVB":
		return tc.i8T, true, true
	case "MOVBU":
		return tc.i8T, false, true
	}
	return 0, false, false
}

func pureBinOp(op string, tc *typeCache, arch string) (lir.Op, lir.TypeID, bool) {
	tbl := pureARM64BinOps
	if arch == "amd64" {
		tbl = pureAMD64BinOps
	}
	spec, ok := tbl[op]
	if !ok {
		return 0, 0, false
	}
	if spec.is32 {
		return spec.op, tc.i32T, true
	}
	return spec.op, tc.i64T, true
}

func pureHWIntrinsic(op string, tc *typeCache, arch string) (string, lir.TypeID, bool) {
	tbl := pureARM64HWOps
	if arch == "amd64" {
		tbl = pureAMD64HWOps
	}
	spec, ok := tbl[op]
	if !ok {
		return "", 0, false
	}
	if spec.is32 {
		return spec.name, tc.i32T, true
	}
	return spec.name, tc.i64T, true
}

var amd64CanonGP = map[string]string{
	"AX": "AX", "AL": "AX", "EAX": "AX", "RAX": "AX",
	"BX": "BX", "BL": "BX", "EBX": "BX", "RBX": "BX",
	"CX": "CX", "CL": "CX", "ECX": "CX", "RCX": "CX",
	"DX": "DX", "DL": "DX", "EDX": "DX", "RDX": "DX",
	"SI": "SI", "SIL": "SI", "ESI": "SI", "RSI": "SI",
	"DI": "DI", "DIL": "DI", "EDI": "DI", "RDI": "DI",
}

func canonicalGPReg(reg, arch string) (string, bool) {
	if arch == "amd64" {
		if c, ok := amd64CanonGP[reg]; ok {
			return c, true
		}
		if len(reg) >= 2 && reg[0] == 'R' {
			base := strings.TrimRight(reg, "BWDL")
			if len(base) >= 2 && isAllDigits(base[1:]) {
				return base, true
			}
		}
		return "", false
	}
	if len(reg) >= 2 && reg[0] == 'R' && isAllDigits(reg[1:]) {
		return reg, true
	}
	return "", false
}

func abiInternalIntRegs(arch string) []string {
	if arch == "amd64" {
		return []string{"AX", "BX", "CX", "DI", "SI", "R8", "R9", "R10", "R11"}
	}
	return []string{"R0", "R1", "R2", "R3", "R4", "R5", "R6", "R7", "R8", "R9", "R10", "R11", "R12", "R13", "R14", "R15"}
}

func isIgnoredMetadataOp(op string) bool {
	switch op {
	case "FUNCDATA", "PCDATA", "NO_LOCAL_POINTERS", "GO_ARGS", "GO_RESULTS_INITIALIZED":
		return true
	}
	return false
}

// --- Generic LIR Emitters (Zero internal/ssa Import) ---

func emitPureLIRFunc[B, V any](
	fn *lir.Func,
	sig resolvedSig,
	prog pureProgram,
	addBlock func() B,
	addVal func(B, lir.Op, lir.TypeID, int64, string, ...V) V,
	setBlock func(B, lir.BlockKind, []V, []B, ...int64),
) {
	b0 := addBlock()
	vals := make([]V, len(sig.params)+len(prog.steps))
	for i, p := range fn.Spec.Sig.Params {
		vals[i] = addVal(b0, lir.OpParam, p.TypeID, int64(i), sig.params[i].name)
	}
	for i, st := range prog.steps {
		var args []V
		if len(st.args) > 0 {
			args = make([]V, len(st.args))
			for ai, ref := range st.args {
				args[ai] = vals[ref]
			}
		}
		vals[len(sig.params)+i] = addVal(b0, st.op, st.typeID, st.auxInt, st.auxSym, args...)
	}
	var retControls []V
	if len(prog.retRefs) > 0 {
		retControls = make([]V, len(prog.retRefs))
		for i, ref := range prog.retRefs {
			retControls[i] = vals[ref]
		}
	}
	setBlock(b0, lir.BlockRet, retControls, nil)
}

type asmInputKind uint8

const (
	inputParam asmInputKind = iota + 1
	inputSymAddr
	inputAddrOfResult
)

type asmInput struct {
	kind       asmInputKind
	paramIdx   int
	sym        string
	resultIdx  int
	constraint string
}

type asmOutput struct {
	resultIdx  int
	constraint string
}

type asmPlan struct {
	template   string
	outputs    []asmOutput
	inputs     []asmInput
	clobbers   []string
	flags      int64
	addrOutSet map[int]bool
}

func emitInlineAsmFunc[B, V any](
	fn *lir.Func,
	tc *typeCache,
	sig resolvedSig,
	plan asmPlan,
	addBlock func() B,
	addVal func(B, lir.Op, lir.TypeID, int64, string, ...V) V,
	setBlock func(B, lir.BlockKind, []V, []B, ...int64),
) {
	b0 := addBlock()
	paramVals := make([]V, len(fn.Spec.Sig.Params))
	for i, p := range fn.Spec.Sig.Params {
		paramVals[i] = addVal(b0, lir.OpParam, p.TypeID, int64(i), sig.params[i].name)
	}
	stackSlots := make(map[int]V, len(plan.addrOutSet))
	for i, r := range sig.results {
		if plan.addrOutSet[i] {
			stackSlots[i] = addVal(b0, lir.OpStackAlloc, tc.ptrT, r.size, r.name)
		}
	}

	var asmArgs []V
	if len(plan.inputs) > 0 {
		asmArgs = make([]V, len(plan.inputs))
		for i, in := range plan.inputs {
			switch in.kind {
			case inputParam:
				asmArgs[i] = paramVals[in.paramIdx]
			case inputSymAddr:
				asmArgs[i] = addVal(b0, lir.OpSymAddr, tc.ptrT, 0, in.sym)
			case inputAddrOfResult:
				asmArgs[i] = stackSlots[in.resultIdx]
			}
		}
	}

	constraints := make([]string, 0, len(plan.outputs)+len(plan.inputs)+len(plan.clobbers))
	for _, out := range plan.outputs {
		constraints = append(constraints, out.constraint)
	}
	for _, in := range plan.inputs {
		constraints = append(constraints, in.constraint)
	}
	clobbers := slices.Clone(plan.clobbers)
	slices.Sort(clobbers)
	constraints = append(constraints, slices.Compact(clobbers)...)

	asmRetTID := tc.voidT
	switch len(plan.outputs) {
	case 0:
	case 1:
		asmRetTID = sig.results[plan.outputs[0].resultIdx].typeID
	default:
		fields := make([]lir.TypeID, len(plan.outputs))
		var off, maxAlign int64 = 0, 1
		for i, out := range plan.outputs {
			rt := tc.cgu.Type(sig.results[out.resultIdx].typeID)
			fields[i] = rt.ID()
			al := max(rt.Align(), 1)
			maxAlign = max(maxAlign, al)
			off = alignUp(off, al) + rt.Size()
		}
		asmRetTID = tc.cgu.AddStructType(alignUp(off, maxAlign), maxAlign, false, fields...)
	}

	asmVal := addVal(b0, lir.OpInlineAsm, asmRetTID, plan.flags,
		joinInlineAsm(plan.template, strings.Join(constraints, ",")), asmArgs...)

	var retVals []V
	if len(sig.results) > 0 {
		retVals = make([]V, len(sig.results))
		outPos := make(map[int]int, len(plan.outputs))
		for idx, out := range plan.outputs {
			outPos[out.resultIdx] = idx
		}
		for i, r := range sig.results {
			if idx, ok := outPos[i]; ok {
				if len(plan.outputs) == 1 {
					retVals[i] = asmVal
				} else {
					retVals[i] = addVal(b0, lir.OpSelectN, r.typeID, int64(idx), "", asmVal)
				}
			} else if slotPtr, ok := stackSlots[i]; ok {
				retVals[i] = addVal(b0, lir.OpLoad, r.typeID, r.size, "", slotPtr)
			} else {
				retVals[i] = addVal(b0, lir.OpConstZero, r.typeID, 0, "")
			}
		}
	}
	setBlock(b0, lir.BlockRet, retVals, nil)
}

func localLabelPrefix(spec *target.Spec) string {
	if spec != nil && spec.IsDarwin() {
		return "L"
	}
	return ".L"
}

func collectPCRelLabels(stmts []Stmt, fnIdx int, lblPrefix string) map[int]string {
	var labels map[int]string
	instrPos := make([]int, 0, len(stmts))
	for si, st := range stmts {
		if st.Kind == StmtInstr {
			instrPos = append(instrPos, si)
		}
	}
	for ii, si := range instrPos {
		for _, op := range stmts[si].Instr.Operands {
			if op.Kind == OpMem && op.MemBase == MemPC {
				if tgt := ii + int(op.Offset); tgt >= 0 && tgt < len(instrPos) {
					if labels == nil {
						labels = make(map[int]string)
					}
					labels[instrPos[tgt]] = fmt.Sprintf("%s%d_pc_%d", lblPrefix, fnIdx, tgt)
				}
			}
		}
	}
	return labels
}
