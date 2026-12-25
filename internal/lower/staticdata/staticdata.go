// Package staticdata lowers package globals, //go:embed payloads, static
// string/slice backing tables, and package init tasks into lir.Global entries
// during Stage 6 lowering (mirroring cmd/compile/internal/staticdata).
package staticdata

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// Options carries package-local init and `-ldflags -X` override decisions from
// Stage 6 lower. Zero retains all initializers with no string overrides.
// Applying `-X` string overrides here (Stage 6.1) instead of Stage 2 keeps L2
// Canonical goir 100% program-independent and shared across all entries/builds.
type Options struct {
	SkipInit            bool
	PrunedInitStmts     []uint32
	StringOverrides     map[string]string // Package-local `-ldflags -X` overrides (sym -> value)
	HideInternalSymbols bool              // Emit VisHidden for executable/archive builds to eliminate dynamic export bloat
}

// Lower converts pkg's globals, embed blobs, and init registration tables into
// physical lir.Global records inside cgu.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("staticdata: nil goir.Package")
	}
	if cgu == nil {
		return fmt.Errorf("staticdata: nil lir.CGU")
	}
	if cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("staticdata: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if pkg.AddrSize() != cgu.AddrSize {
		return fmt.Errorf("staticdata: pkg.AddrSize %d disagrees with CGU.AddrSize %d", pkg.AddrSize(), cgu.AddrSize)
	}

	b := newBuilder(pkg, cgu, opts.HideInternalSymbols)
	for i := range pkg.NumGlobals() {
		if err := b.lowerGlobal(pkg.Global(i), opts.StringOverrides); err != nil {
			return err
		}
	}
	for i := range pkg.NumEmbeds() {
		if err := b.lowerEmbed(pkg.Embed(i)); err != nil {
			return err
		}
	}
	return b.lowerInitTask(opts.SkipInit, opts.PrunedInitStmts)
}

type builder struct {
	pkg                 *goir.Package
	cgu                 *lir.CGU
	wordSize            int64
	addrSize            int64
	hideInternalSymbols bool
	seenSyms            map[string]bool

	hasBasics                                           bool
	i1T, i8T, i16T, i32T, i64T, f32T, f64T, ptrT, wordT lir.TypeID
	goPtrMemT, strHdrT, sliceHdrT, ifaceHdrT            lir.TypeID
	typeCache                                           map[goir.TypeID]lir.TypeID
}

func newBuilder(pkg *goir.Package, cgu *lir.CGU, hideInternalSymbols bool) *builder {
	seen := make(map[string]bool, len(cgu.Globals)+pkg.NumGlobals()+pkg.NumEmbeds()+1)
	for i := range cgu.Globals {
		seen[cgu.Globals[i].Sym] = true
	}
	return &builder{
		pkg:                 pkg,
		cgu:                 cgu,
		wordSize:            pkg.WordSize(),
		addrSize:            cgu.AddrSize,
		hideInternalSymbols: hideInternalSymbols,
		seenSyms:            seen,
		typeCache:           make(map[goir.TypeID]lir.TypeID),
	}
}

func (b *builder) symVis() lir.Visibility {
	if b.hideInternalSymbols {
		return lir.VisHidden
	}
	return lir.VisDefault
}

func (b *builder) ensureBasics() {
	if b.hasBasics {
		return
	}
	b.hasBasics = true
	ws, as := b.wordSize, b.addrSize
	b.i1T = b.cgu.AddType(lir.PhysI1, 1, 1)
	b.i8T = b.cgu.AddType(lir.PhysI8, 1, 1)
	b.i16T = b.cgu.AddType(lir.PhysI16, 2, 2)
	b.i32T = b.cgu.AddType(lir.PhysI32, 4, 4)
	b.i64T = b.cgu.AddType(lir.PhysI64, 8, ws)
	b.f32T = b.cgu.AddType(lir.PhysF32, 4, 4)
	b.f64T = b.cgu.AddType(lir.PhysF64, 8, ws)
	b.ptrT = b.cgu.AddType(lir.PhysPtr, as, as)
	b.wordT = b.i32T
	if ws == 8 {
		b.wordT = b.i64T
	}
	if ws == 8 && as == 4 {
		// Official Go Wasm32 model: 8-byte Go pointer slot holding 4-byte physical addr + 4B pad.
		b.goPtrMemT = b.cgu.AddStructType(8, 8, false, b.ptrT, b.i32T)
		b.ifaceHdrT = b.cgu.AddStructType(16, 8, false, b.ptrT, b.i32T, b.ptrT, b.i32T)
	} else {
		b.goPtrMemT = b.ptrT
		b.ifaceHdrT = b.cgu.AddStructType(2*ws, ws, false, b.ptrT, b.ptrT)
	}
	b.strHdrT = b.cgu.AddStructType(2*ws, ws, false, b.ptrT, b.wordT)
	b.sliceHdrT = b.cgu.AddStructType(3*ws, ws, false, b.ptrT, b.wordT, b.wordT)
}

func (b *builder) addGlobal(g lir.Global) error {
	if g.Sym == "" {
		return fmt.Errorf("staticdata: global has empty symbol")
	}
	if b.seenSyms[g.Sym] {
		return fmt.Errorf("staticdata: duplicate global symbol %q", g.Sym)
	}
	b.seenSyms[g.Sym] = true
	b.cgu.Globals = append(b.cgu.Globals, g)
	return nil
}

func (b *builder) putWord(dst []byte, v uint64) {
	if b.wordSize == 8 {
		binary.LittleEndian.PutUint64(dst, v)
	} else {
		binary.LittleEndian.PutUint32(dst, uint32(v))
	}
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func (b *builder) lowerType(tid goir.TypeID) (lir.TypeID, error) {
	if uint64(tid) >= uint64(b.pkg.NumTypes()) {
		return 0, fmt.Errorf("staticdata: invalid goir.TypeID %d", tid)
	}
	if phys, ok := b.typeCache[tid]; ok {
		return phys, nil
	}
	b.ensureBasics()
	t := b.pkg.Type(tid)
	if !t.IsComplete() {
		return 0, fmt.Errorf("staticdata: incomplete goir type %q (TypeID %d)", t.Name(), tid)
	}

	var phys lir.TypeID
	var err error
	switch t.Kind() {
	case goir.TypeBool:
		phys = b.i1T
	case goir.TypeInt8, goir.TypeUint8:
		phys = b.i8T
	case goir.TypeInt16, goir.TypeUint16:
		phys = b.i16T
	case goir.TypeInt32, goir.TypeUint32:
		phys = b.i32T
	case goir.TypeInt64, goir.TypeUint64:
		phys = b.i64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		phys = b.wordT
	case goir.TypeFloat32:
		phys = b.f32T
	case goir.TypeFloat64:
		phys = b.f64T
	case goir.TypeComplex64:
		phys = b.cgu.AddStructType(8, 4, false, b.f32T, b.f32T)
	case goir.TypeComplex128:
		phys = b.cgu.AddStructType(16, b.wordSize, false, b.f64T, b.f64T)
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		phys = b.goPtrMemT
	case goir.TypeFunc:
		phys = b.goPtrMemT
		if t.IsNativeFunc() {
			phys = b.ptrT
		}
	case goir.TypeString:
		phys = b.strHdrT
	case goir.TypeSlice:
		phys = b.sliceHdrT
	case goir.TypeInterface:
		phys = b.ifaceHdrT
	case goir.TypeArray:
		var elem lir.TypeID
		if elem, err = b.lowerType(t.Elem().ID()); err == nil {
			phys = b.cgu.AddArrayType(elem, t.ArrayLen())
		}
	case goir.TypeVector:
		var elem lir.TypeID
		if elem, err = b.lowerType(t.Elem().ID()); err == nil {
			phys = b.cgu.AddVecType(elem, t.ArrayLen())
		}
	case goir.TypeStruct:
		phys, err = b.lowerStructType(t)
	default:
		err = fmt.Errorf("staticdata: unsupported global type kind %s", t.Kind())
	}
	if err != nil {
		return 0, err
	}
	b.typeCache[tid] = phys
	return phys, nil
}

func (b *builder) lowerStructType(t goir.Type) (lir.TypeID, error) {
	align := max(t.Align(), 1)
	if t.NumFields() == 0 {
		return b.cgu.AddStructType(t.Size(), align, false), nil
	}
	fields := make([]lir.TypeID, t.NumFields())
	naturalOK := !t.HasHostLayout()
	var natOff, maxFA int64 = 0, 1
	for i := range t.NumFields() {
		f := t.Field(i)
		ftID, err := b.lowerType(f.TypeID)
		if err != nil {
			return 0, err
		}
		fields[i] = ftID
		ft := b.cgu.Type(ftID)
		fa := max(ft.Align(), 1)
		maxFA = max(maxFA, fa)
		aligned := alignUp(natOff, fa)
		if aligned != f.Offset {
			naturalOK = false
		}
		natOff = aligned + ft.Size()
	}
	if naturalOK && align >= maxFA && alignUp(natOff, align) <= t.Size() && t.Size()%align == 0 {
		return b.cgu.AddStructType(t.Size(), align, false, fields...), nil
	}

	packed := make([]lir.TypeID, 0, len(fields)*2)
	var curOff int64
	for i := range t.NumFields() {
		f := t.Field(i)
		if f.Offset > curOff {
			packed = append(packed, b.cgu.AddArrayType(b.i8T, f.Offset-curOff))
			curOff = f.Offset
		}
		packed = append(packed, fields[i])
		curOff += b.cgu.Type(fields[i]).Size()
	}
	if t.Size() > curOff {
		packed = append(packed, b.cgu.AddArrayType(b.i8T, t.Size()-curOff))
	}
	return b.cgu.AddStructType(t.Size(), align, true, packed...), nil
}

func (b *builder) globalLinkage(sym string, hasStaticData, isConst bool) lir.Linkage {
	pkgPath := b.pkg.PkgPath()
	if pkgPath != "" && !hasStaticData && !isConst && sym != "__llgo_cfence_safe_token" && !strings.HasPrefix(sym, pkgPath+".") {
		// Cross-package //go:linkname variable alias (e.g. math/bits -> runtime.divideError,
		// runtime -> internal/runtime/maps.errNilAssign): emit as weak so the owning package's
		// strong definition wins without duplicate-symbol link errors.
		return lir.LinkWeak
	}
	return lir.LinkExternal
}

func (b *builder) lowerGlobal(g goir.Global, overrides map[string]string) error {
	if g.Sym == "" {
		return fmt.Errorf("staticdata: global has empty symbol")
	}
	if uint64(g.TypeID) >= uint64(b.pkg.NumTypes()) {
		return fmt.Errorf("staticdata: global %q has invalid TypeID %d", g.Sym, g.TypeID)
	}
	if g.Align < 0 || (g.Align > 0 && g.Align&(g.Align-1) != 0) {
		return fmt.Errorf("staticdata: global %q has invalid align %d", g.Sym, g.Align)
	}

	goType := b.pkg.Type(g.TypeID)
	tlsModel, section := lir.TLSNone, ""
	if g.IsTLS() {
		tlsModel = lir.TLSInitialExec
	} else if g.IsGLS() {
		section = ".llgo.gls"
	}

	if overrideVal, ok := overrides[g.Sym]; ok {
		if goType.Kind() != goir.TypeString {
			return fmt.Errorf("staticdata: -X string override for %q requires string global, got %s", g.Sym, goType.Kind())
		}
		return b.emitStringGlobal(g.Sym, []byte(overrideVal), g.Const, g.Align, tlsModel, section)
	}
	switch goType.Kind() {
	case goir.TypeString:
		return b.emitStringGlobal(g.Sym, g.DataCopy(), g.Const, g.Align, tlsModel, section)
	case goir.TypeSlice:
		return b.emitSliceGlobal(g, goType, tlsModel, section)
	}

	physTID, err := b.lowerType(g.TypeID)
	if err != nil {
		return fmt.Errorf("staticdata: global %q: %w", g.Sym, err)
	}
	pt := b.cgu.Type(physTID)
	data := g.DataCopy()
	if int64(len(data)) > pt.Size() {
		return fmt.Errorf("staticdata: global %q data len %d exceeds type size %d", g.Sym, len(data), pt.Size())
	}
	align := g.Align
	if align == 0 {
		align = int32(pt.Align())
	}
	return b.addGlobal(lir.Global{
		Sym: g.Sym, TypeID: physTID, Linkage: b.globalLinkage(g.Sym, len(data) > 0, g.Const), Vis: b.symVis(),
		TLSModel: tlsModel, Const: g.Const, Align: align, Section: section, Data: data,
	})
}

func (b *builder) emitStringGlobal(sym string, content []byte, isConst bool, align int32, tls lir.TLSModel, section string) error {
	b.ensureBasics()
	if align == 0 {
		align = int32(b.wordSize)
	}
	var hdr []byte
	var relocs []lir.Reloc
	if len(content) > 0 {
		dataSym := sym + "$strdata"
		if err := b.addGlobal(lir.Global{
			Sym: dataSym, TypeID: b.cgu.AddArrayType(b.i8T, int64(len(content))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: content,
		}); err != nil {
			return err
		}
		hdr = make([]byte, 2*b.wordSize)
		b.putWord(hdr[b.wordSize:], uint64(len(content)))
		relocs = []lir.Reloc{{Offset: 0, Sym: dataSym, Kind: lir.RelocAbsPtr}}
	}
	return b.addGlobal(lir.Global{
		Sym: sym, TypeID: b.strHdrT, Linkage: b.globalLinkage(sym, len(content) > 0, isConst), Vis: b.symVis(),
		TLSModel: tls, Const: isConst, Align: align, Section: section, Data: hdr, Relocs: relocs,
	})
}

func (b *builder) emitSliceGlobal(g goir.Global, goType goir.Type, tls lir.TLSModel, section string) error {
	b.ensureBasics()
	align := g.Align
	if align == 0 {
		align = int32(b.wordSize)
	}
	content := g.DataCopy()
	var hdr []byte
	var relocs []lir.Reloc
	if len(content) > 0 {
		elem := goType.Elem()
		var elemCount uint64
		if es := elem.Size(); es > 0 {
			if int64(len(content))%es != 0 {
				return fmt.Errorf("staticdata: slice global %q backing data len %d is not a multiple of elem size %d",
					g.Sym, len(content), es)
			}
			elemCount = uint64(int64(len(content)) / es)
		}
		dataSym := g.Sym + "$slicedata"
		if err := b.addGlobal(lir.Global{
			Sym: dataSym, TypeID: b.cgu.AddArrayType(b.i8T, int64(len(content))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: g.Const,
			Align: int32(max(elem.Align(), 1)), Data: content,
		}); err != nil {
			return err
		}
		hdr = make([]byte, 3*b.wordSize)
		b.putWord(hdr[b.wordSize:2*b.wordSize], elemCount)
		b.putWord(hdr[2*b.wordSize:3*b.wordSize], elemCount)
		relocs = []lir.Reloc{{Offset: 0, Sym: dataSym, Kind: lir.RelocAbsPtr}}
	}
	return b.addGlobal(lir.Global{
		Sym: g.Sym, TypeID: b.sliceHdrT, Linkage: lir.LinkExternal, Vis: b.symVis(),
		TLSModel: tls, Const: g.Const, Align: align, Section: section, Data: hdr, Relocs: relocs,
	})
}

func (b *builder) lowerEmbed(eb goir.EmbedBlob) error {
	if eb.Sym == "" {
		return fmt.Errorf("staticdata: embed blob %q has empty symbol", eb.Name)
	}
	b.ensureBasics()
	payload := eb.DataCopy()
	return b.addGlobal(lir.Global{
		Sym: eb.Sym, TypeID: b.cgu.AddArrayType(b.i8T, int64(len(payload))),
		Linkage: lir.LinkInternal, Vis: lir.VisHidden, Const: true, Align: 1, Data: payload,
	})
}

func (b *builder) lowerInitTask(skipInit bool, prunedStmts []uint32) error {
	if skipInit || b.pkg.NumInitSyms() == 0 {
		return nil
	}
	pruned := make(map[uint32]bool, len(prunedStmts))
	for _, idx := range prunedStmts {
		pruned[idx] = true
	}
	retained := make([]string, 0, b.pkg.NumInitSyms())
	for i := range b.pkg.NumInitSyms() {
		if pruned[uint32(i)] {
			continue
		}
		sym := b.pkg.Symbol(b.pkg.InitSym(i))
		if sym == "" {
			return fmt.Errorf("staticdata: init symbol[%d] is empty", i)
		}
		retained = append(retained, sym)
	}
	if len(retained) == 0 {
		return nil
	}

	b.ensureBasics()
	n := int64(len(retained))
	taskSize := 8 + n*b.wordSize
	taskT := b.cgu.AddStructType(taskSize, b.wordSize, false, b.i32T, b.i32T, b.cgu.AddArrayType(b.goPtrMemT, n))
	data := make([]byte, taskSize)
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(retained)))
	relocs := make([]lir.Reloc, len(retained))
	for i, sym := range retained {
		relocs[i] = lir.Reloc{Offset: 8 + int64(i)*b.wordSize, Sym: sym, Kind: lir.RelocAbsPtr}
	}
	return b.addGlobal(lir.Global{
		Sym: b.pkg.PkgPath() + "..inittask", TypeID: taskT,
		Linkage: lir.LinkExternal, Vis: b.symVis(), Align: int32(b.wordSize), Data: data, Relocs: relocs,
	})
}
