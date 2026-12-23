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

func isIgnoredMetadataOp(op string) bool {
	switch op {
	case "FUNCDATA", "PCDATA", "NO_LOCAL_POINTERS", "GO_ARGS", "GO_RESULTS_INITIALIZED":
		return true
	}
	return false
}

// --- Generic LIR Emitters (Zero internal/ssa Import) ---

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
