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
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/target"
)

// Options carries package-local init and `-ldflags -X` override decisions from
// Stage 6 lower. Zero retains all initializers with no string overrides.
// Applying `-X` string overrides here (Stage 6.1) instead of Stage 2 keeps L2
// Canonical goir 100% program-independent and shared across all entries/builds.
type Options struct {
	SkipInit            bool
	PrunedInitStmts     []uint32
	PrunedGlobals       map[string]bool    // Unreachable pure static globals pruned by Stage 3 IPA
	StringOverrides     map[string]string  // Package-local `-ldflags -X` overrides (sym -> value)
	HideInternalSymbols bool               // Emit VisHidden for executable/archive builds to eliminate dynamic export bloat
	Types               *typelayout.Mapper // Optional shared Stage 6 physical type mapper
	Target              *target.Spec       // Used to build a target-aware mapper when Types is nil
	DisableTLS          bool               // Downgrade //llgointernal:tls globals to plain globals on targets without native TLS (Wasm/baremetal)
	ResolveTypeSym      func(goir.Type) string
	ResolveITabSym      func(iface, concrete goir.Type) string
}

// NewFuncValGlobal constructs the canonical read-only Go *funcval descriptor
// (`<fnSym>$fval`) with LinkOnceODR + VisHidden + Const + UnnamedAddr so LLVM
// GlobalDCE can delete it when indirect calls fold and ShardCGU keeps it local.
func NewFuncValGlobal(sym, targetSym string, ptrMemT lir.TypeID, wordSize int64) lir.Global {
	return lir.Global{
		Sym:         sym,
		TypeID:      ptrMemT,
		Linkage:     lir.LinkOnceODR,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       int32(wordSize),
		Data:        make([]byte, wordSize),
		Relocs:      []lir.Reloc{{Offset: 0, Sym: targetSym, Kind: lir.RelocAbsFuncPtr}},
	}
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
	if cgu.AddrSize != 2 && cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("staticdata: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if pkg.AddrSize() != cgu.AddrSize {
		return fmt.Errorf("staticdata: pkg.AddrSize %d disagrees with CGU.AddrSize %d", pkg.AddrSize(), cgu.AddrSize)
	}

	b := newBuilder(pkg, cgu, opts.Types, opts.Target, opts.HideInternalSymbols, opts.DisableTLS, opts.ResolveTypeSym, opts.ResolveITabSym)
	embedsByVar := make(map[string][]goir.EmbedBlob)
	for i := range pkg.NumEmbeds() {
		eb := pkg.Embed(i)
		if eb.VarSym != "" {
			embedsByVar[eb.VarSym] = append(embedsByVar[eb.VarSym], eb)
		}
	}
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if opts.PrunedGlobals[g.Sym] {
			continue
		}
		if err := b.lowerGlobal(g, opts.StringOverrides, embedsByVar[g.Sym]); err != nil {
			return err
		}
	}
	for i := range pkg.NumEmbeds() {
		eb := pkg.Embed(i)
		if eb.VarSym != "" {
			continue
		}
		if err := b.lowerEmbed(eb); err != nil {
			return err
		}
	}
	return b.lowerInitTask(opts.SkipInit, opts.PrunedInitStmts)
}

type builder struct {
	pkg                 *goir.Package
	cgu                 *lir.CGU
	tm                  *typelayout.Mapper
	target              *target.Spec
	wordSize            int64
	addrSize            int64
	hideInternalSymbols bool
	disableTLS          bool
	resolveTypeSym      func(goir.Type) string
	resolveITabSym      func(iface, concrete goir.Type) string
	seenSyms            map[string]bool
}

func newBuilder(pkg *goir.Package, cgu *lir.CGU, tm *typelayout.Mapper, spec *target.Spec, hideInternalSymbols, disableTLS bool, resolveTypeSym func(goir.Type) string, resolveITabSym func(iface, concrete goir.Type) string) *builder {
	seen := make(map[string]bool, len(cgu.Globals)+pkg.NumGlobals()+pkg.NumEmbeds()+1)
	for i := range cgu.Globals {
		seen[cgu.Globals[i].Sym] = true
	}
	return &builder{
		pkg:                 pkg,
		cgu:                 cgu,
		tm:                  tm,
		target:              spec,
		wordSize:            pkg.WordSize(),
		addrSize:            cgu.AddrSize,
		hideInternalSymbols: hideInternalSymbols,
		disableTLS:          disableTLS,
		resolveTypeSym:      resolveTypeSym,
		resolveITabSym:      resolveITabSym,
		seenSyms:            seen,
	}
}

func (b *builder) symVis() lir.Visibility {
	if b.hideInternalSymbols {
		return lir.VisHidden
	}
	return lir.VisDefault
}

func (b *builder) ensureTypes() *typelayout.Mapper {
	if b.tm == nil {
		b.tm = typelayout.NewMapper(b.pkg, b.cgu, b.target)
	}
	return b.tm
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

func (b *builder) internFuncVal(fnSym string) string {
	targetSym := fnSym
	if callee := b.pkg.Func(targetSym); callee.Valid() && callee.Sig().IsNativeFunc() &&
		callee.IsDefined() && !callee.IsWeak() {
		targetSym = targetSym + "$go"
	}
	sym := targetSym + "$fval"
	if !b.seenSyms[sym] {
		b.seenSyms[sym] = true
		b.cgu.Globals = append(b.cgu.Globals, NewFuncValGlobal(sym, targetSym, b.ensureTypes().GoPtrMemT, b.wordSize))
	}
	return sym
}

func (b *builder) toLIRRelocs(rs []goir.GlobalReloc) ([]lir.Reloc, error) {
	if len(rs) == 0 {
		return nil, nil
	}
	out := make([]lir.Reloc, len(rs))
	for i, r := range rs {
		sym := r.Sym
		kind := lir.RelocAbsPtr
		switch r.Kind {
		case goir.GlobalRelocFuncVal:
			sym = b.internFuncVal(r.Sym)
		case goir.GlobalRelocFuncAddr:
			kind = lir.RelocAbsFuncPtr
		case goir.GlobalRelocTypeDesc:
			if b.resolveTypeSym == nil {
				return nil, fmt.Errorf("staticdata: missing ResolveTypeSym for GlobalRelocTypeDesc (TypeID %d)", r.TypeID)
			}
			sym = b.resolveTypeSym(b.pkg.Type(r.TypeID))
		case goir.GlobalRelocITab:
			if b.resolveITabSym == nil {
				return nil, fmt.Errorf("staticdata: missing ResolveITabSym for GlobalRelocITab (IfaceTypeID %d, TypeID %d)", r.IfaceTypeID, r.TypeID)
			}
			sym = b.resolveITabSym(b.pkg.Type(r.IfaceTypeID), b.pkg.Type(r.TypeID))
		}
		out[i] = lir.Reloc{Offset: r.Offset, Sym: sym, Addend: r.Addend, Kind: kind}
	}
	return out, nil
}

func (b *builder) globalLinkage(sym string, hasStaticData, isConst, isInternal bool) lir.Linkage {
	if sym == "runtime.rtLocalSymProbeAnchor" {
		return lir.LinkInternal
	}
	if isInternal {
		return lir.LinkPrivate
	}
	pkgPath := b.pkg.PkgPath()
	if pkgPath != "" && !hasStaticData && !isConst && sym != "__llgo_cfence_safe_token" && !strings.HasPrefix(sym, pkgPath+".") {
		// Cross-package //go:linkname variable alias (e.g. math/bits -> runtime.divideError,
		// runtime -> internal/runtime/maps.errNilAssign): emit as weak so the owning package's
		// strong definition wins without duplicate-symbol link errors.
		return lir.LinkWeak
	}
	return lir.LinkExternal
}

func (b *builder) lowerGlobal(g goir.Global, overrides map[string]string, varEmbeds []goir.EmbedBlob) error {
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
		if !b.disableTLS {
			tlsModel = lir.TLSInitialExec
		}
	} else if g.IsGLS() {
		section = ".llgo.gls"
	}

	isExternal := g.External
	if g.Sym == "runtime.gTLS" && b.pkg.PkgPath() != "runtime" {
		// Cross-package //go:linkname aliases to runtime.gTLS always refer to
		// runtime's thread-local definition; emit an external TLS declaration
		// so ELF linkers never reject a non-TLS weak definition mismatch and
		// swiftself rewriting can prune unused declarations cleanly.
		isExternal = true
		if !b.disableTLS {
			tlsModel = lir.TLSInitialExec
		}
	}
	if isExternal {
		physTID, err := b.ensureTypes().LowerMemType(g.TypeID)
		if err != nil {
			return fmt.Errorf("staticdata: extern global %q: %w", g.Sym, err)
		}
		pt := b.cgu.Type(physTID)
		align := g.Align
		if align == 0 {
			align = int32(pt.Align())
		}
		linkage := lir.LinkExternal
		if g.Weak {
			linkage = lir.LinkExternWeak
		}
		return b.addGlobal(lir.Global{
			Sym:        g.Sym,
			TypeID:     physTID,
			Linkage:    linkage,
			Vis:        lir.VisDefault,
			TLSModel:   tlsModel,
			ExternDecl: true,
			Const:      g.Const,
			Align:      align,
			Section:    section,
		})
	}

	if g.ElemCount < 0 {
		return fmt.Errorf("staticdata: global %q has negative ElemCount %d", g.Sym, g.ElemCount)
	}
	if !b.disableTLS {
		for i := range g.RelocsLen() {
			if rel := g.Reloc(i); rel.Sym == "runtime.gTLS" {
				return fmt.Errorf("staticdata: global %q cannot hold static relocation to thread-local symbol %q", g.Sym, rel.Sym)
			}
		}
	}
	if overrideVal, ok := overrides[g.Sym]; ok {
		if goType.Kind() != goir.TypeString || g.ElemCount > 0 {
			return fmt.Errorf("staticdata: -X string override for %q requires string global, got %s", g.Sym, goType.Kind())
		}
		return b.emitStringGlobal(g.Sym, []byte(overrideVal), g.Const, g.Weak, g.Align, tlsModel, section)
	}
	if g.ElemCount == 0 && !g.Internal {
		switch goType.Kind() {
		case goir.TypeString:
			if g.RelocsLen() == 0 {
				return b.emitStringGlobal(g.Sym, g.DataCopy(), g.Const, g.Weak, g.Align, tlsModel, section)
			}
		case goir.TypeSlice:
			return b.emitSliceGlobal(g, goType, tlsModel, section)
		case goir.TypeStruct:
			if len(varEmbeds) > 0 && isEmbedFSStruct(goType, b.wordSize) {
				return b.emitEmbedFSGlobal(g, varEmbeds, tlsModel, section)
			}
		}
	}

	physTID, err := b.ensureTypes().LowerMemType(g.TypeID)
	if err != nil {
		return fmt.Errorf("staticdata: global %q: %w", g.Sym, err)
	}
	if g.ElemCount > 0 {
		physTID = b.ensureTypes().InternArrayType(physTID, g.ElemCount)
	}
	pt := b.cgu.Type(physTID)
	data := g.DataCopy()
	relocs, err := b.toLIRRelocs(g.RelocsCopy())
	if err != nil {
		return fmt.Errorf("staticdata: global %q: %w", g.Sym, err)
	}
	if int64(len(data)) > pt.Size() {
		return fmt.Errorf("staticdata: global %q data len %d exceeds type size %d", g.Sym, len(data), pt.Size())
	}
	if len(data) == 0 && len(relocs) > 0 {
		data = make([]byte, pt.Size())
	}
	align := g.Align
	if align == 0 {
		align = int32(pt.Align())
	}
	if g.Sym == "runtime.rtNumCgoCalls" && align < 8 {
		align = 8
	}
	linkage := b.globalLinkage(g.Sym, len(data) > 0 || len(relocs) > 0, g.Const, g.Internal)
	vis := b.symVis()
	if g.Internal || g.Sym == "runtime.rtLocalSymProbeAnchor" {
		vis = lir.VisHidden
	}
	if g.Weak {
		linkage = lir.LinkWeak
		vis = lir.VisDefault
	}
	if section != "" {
		vis = lir.VisDefault
	}
	return b.addGlobal(lir.Global{
		Sym: g.Sym, TypeID: physTID, Linkage: linkage, Vis: vis,
		TLSModel: tlsModel, Const: g.Const, Align: align, Section: section, Data: data, Relocs: relocs,
	})
}

func (b *builder) emitStringGlobal(sym string, content []byte, isConst, isWeak bool, align int32, tls lir.TLSModel, section string) error {
	tm := b.ensureTypes()
	if align == 0 {
		align = int32(b.wordSize)
	}
	var hdr []byte
	var relocs []lir.Reloc
	if len(content) > 0 {
		dataSym := sym + "$strdata"
		if err := b.addGlobal(lir.Global{
			Sym: dataSym, TypeID: tm.InternArrayType(tm.I8T, int64(len(content))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: content,
		}); err != nil {
			return err
		}
		hdr = make([]byte, 2*b.wordSize)
		b.putWord(hdr[b.wordSize:], uint64(len(content)))
		relocs = []lir.Reloc{{Offset: 0, Sym: dataSym, Kind: lir.RelocAbsPtr}}
	}
	linkage := b.globalLinkage(sym, len(content) > 0, isConst, false)
	vis := b.symVis()
	if isWeak {
		linkage = lir.LinkWeak
		vis = lir.VisDefault
	}
	if section != "" {
		vis = lir.VisDefault
	}
	return b.addGlobal(lir.Global{
		Sym: sym, TypeID: tm.StrHdrT, Linkage: linkage, Vis: vis,
		TLSModel: tls, Const: isConst, Align: align, Section: section, Data: hdr, Relocs: relocs,
	})
}

func (b *builder) emitSliceGlobal(g goir.Global, goType goir.Type, tls lir.TLSModel, section string) error {
	tm := b.ensureTypes()
	align := g.Align
	if align == 0 {
		align = int32(b.wordSize)
	}
	content := g.DataCopy()
	elemRelocs, err := b.toLIRRelocs(g.RelocsCopy())
	if err != nil {
		return fmt.Errorf("staticdata: slice global %q: %w", g.Sym, err)
	}
	var hdr []byte
	var relocs []lir.Reloc
	if len(elemRelocs) == 1 && elemRelocs[0].Offset == 0 && int64(len(content)) == 3*b.wordSize {
		// Pre-encoded 3-word slice header relocating to an explicit backing array
		// or shared $zerobase sentinel (empty []T{} / pointer-bearing top-level slices).
		hdr = content
		relocs = elemRelocs
	} else if len(content) > 0 {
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
			Sym: dataSym, TypeID: tm.InternArrayType(tm.I8T, int64(len(content))),
			Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: g.Const,
			Align: int32(max(elem.Align(), 1)), Data: content, Relocs: elemRelocs,
		}); err != nil {
			return err
		}
		hdr = make([]byte, 3*b.wordSize)
		b.putWord(hdr[b.wordSize:2*b.wordSize], elemCount)
		b.putWord(hdr[2*b.wordSize:3*b.wordSize], elemCount)
		relocs = []lir.Reloc{{Offset: 0, Sym: dataSym, Kind: lir.RelocAbsPtr}}
	}
	linkage := b.globalLinkage(g.Sym, len(content) > 0, g.Const, g.Internal)
	vis := b.symVis()
	if g.Internal {
		vis = lir.VisHidden
	}
	if g.Weak {
		linkage = lir.LinkWeak
		vis = lir.VisDefault
	}
	if section != "" {
		vis = lir.VisDefault
	}
	return b.addGlobal(lir.Global{
		Sym: g.Sym, TypeID: tm.SliceHdrT, Linkage: linkage, Vis: vis,
		TLSModel: tls, Const: g.Const, Align: align, Section: section, Data: hdr, Relocs: relocs,
	})
}

func (b *builder) lowerEmbed(eb goir.EmbedBlob) error {
	if eb.Sym == "" {
		return fmt.Errorf("staticdata: embed blob %q has empty symbol", eb.Name)
	}
	tm := b.ensureTypes()
	payload := eb.DataCopy()
	return b.addGlobal(lir.Global{
		Sym: eb.Sym, TypeID: tm.InternArrayType(tm.I8T, int64(len(payload))),
		Linkage: lir.LinkPrivate, Vis: lir.VisHidden, Const: true, Align: 1, Data: payload,
	})
}

func (b *builder) lowerInitTask(skipInit bool, prunedStmts []uint32) error {
	if skipInit || b.pkg.NumInitSyms() == 0 {
		return nil
	}
	isSingleCanonicalInit := b.pkg.NumInitSyms() == 1 && b.pkg.Symbol(b.pkg.InitSym(0)) == b.pkg.PkgPath()+".init"
	var pruned map[uint32]bool
	if !isSingleCanonicalInit && len(prunedStmts) > 0 {
		pruned = make(map[uint32]bool, len(prunedStmts))
		for _, idx := range prunedStmts {
			pruned[idx] = true
		}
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

	tm := b.ensureTypes()
	n := int64(len(retained))
	taskSize := 8 + n*b.wordSize
	taskT := tm.InternStructType(taskSize, tm.GoPtrAlign, false, tm.I32T, tm.I32T, tm.InternArrayType(tm.GoPtrMemT, n))
	data := make([]byte, taskSize)
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(retained)))
	relocs := make([]lir.Reloc, len(retained))
	for i, sym := range retained {
		relocs[i] = lir.Reloc{Offset: 8 + int64(i)*b.wordSize, Sym: sym, Kind: lir.RelocAbsFuncPtr}
	}
	taskSym := b.pkg.PkgPath() + "..inittask"
	if b.seenSyms[taskSym] {
		return nil
	}
	return b.addGlobal(lir.Global{
		Sym: taskSym, TypeID: taskT,
		Linkage: lir.LinkExternal, Vis: b.symVis(), Align: int32(tm.GoPtrAlign), Data: data, Relocs: relocs,
	})
}
