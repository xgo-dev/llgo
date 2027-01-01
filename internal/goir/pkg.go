package goir

import (
	"crypto/sha256"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/types"
)

// PkgPolicy encapsulates compiling-runtime rules (matching Go's -+ flag rules).
type PkgPolicy struct {
	pkgPath string
}

// IsRuntimePkg reports whether p is package runtime or an internal/runtime/*
// runtime-support package.
func (p PkgPolicy) IsRuntimePkg() bool {
	return p.pkgPath == "runtime" || strings.HasPrefix(p.pkgPath, "internal/runtime/")
}

// SuppressLoopPreempt reports whether cooperative loop-backedge preemption
// polls must be suppressed across all functions in p (package runtime,
// internal/runtime/*, and low-level packages imported by runtime).
func (p PkgPolicy) SuppressLoopPreempt() bool {
	if p.IsRuntimePkg() {
		return true
	}
	switch p.pkgPath {
	case "internal/abi", "internal/bytealg", "internal/chacha8rand",
		"internal/cpu", "internal/goarch", "internal/goos", "internal/profilerecord":
		return true
	}
	return false
}

func (p PkgPolicy) SkipCrossPkgInline() bool  { return p.pkgPath == "runtime" }
func (p PkgPolicy) SeedAllFuncsInReach() bool { return false }

// GlobalRelocKind classifies how a static GlobalReloc target symbol is resolved
// during staticdata lowering.
type GlobalRelocKind uint8

const (
	// GlobalRelocAddr relocates directly to the address of Sym (global variable
	// or synthetic static backing table).
	GlobalRelocAddr GlobalRelocKind = iota
	// GlobalRelocFuncVal relocates to the read-only Go *funcval descriptor
	// (`<Sym>$fval`, or `<Sym>$go$fval` for defined native Go funcs) pointing to Sym.
	GlobalRelocFuncVal
	// GlobalRelocFuncAddr relocates directly to the code address of function Sym
	// (e.g. a native //llgo:cdecl or //llgo:stdcall function pointer initializer).
	GlobalRelocFuncAddr
	// GlobalRelocTypeDesc relocates to the RTTI *abi.Type descriptor for TypeID
	// (word 0 of a statically initialized empty interface value).
	GlobalRelocTypeDesc
	// GlobalRelocITab relocates to the RTTI *abi.ITab descriptor for
	// (IfaceTypeID, TypeID) (word 0 of a statically initialized non-empty interface value).
	GlobalRelocITab
)

// GlobalReloc records one static pointer relocation inside Global.data
// (e.g., nested static tables, static Go function tables, static interface boxes,
// or flash-resident vector tables referencing handlers or global symbols without runtime init).
type GlobalReloc struct {
	Offset      int64
	Sym         string
	Addend      int64
	Kind        GlobalRelocKind
	TypeID      TypeID // Concrete type for GlobalRelocTypeDesc / GlobalRelocITab
	IfaceTypeID TypeID // Interface type for GlobalRelocITab
}

// Global describes a package-level variable in Layer-1 GoIR.
// Initializer bytes and relocations are unexported so Derive() shares immutable
// payloads while setters allocate fresh copies.
type Global struct {
	Sym       string
	TypeID    TypeID
	ElemCount int64              // 0 = single TypeID object; >0 = static array of ElemCount elements of TypeID
	Storage   types.StorageClass // StorageDefault | StorageTLS (//llgointernal:tls) | StorageGLS (//llgointernal:gls)
	Const     bool
	External  bool // True for foreign C./stdcall. or linker-script variables (declared externally)
	Internal  bool // Synthetic static backing global (LinkInternal, VisHidden)
	Align     int32
	Weak      bool // Weak linkage (//llgointernal:weak)
	data      []byte
	relocs    []GlobalReloc
}

func (g Global) IsTLS() bool               { return g.Storage == types.StorageTLS }
func (g Global) IsGLS() bool               { return g.Storage == types.StorageGLS }
func (g Global) DataLen() int              { return len(g.data) }
func (g Global) DataByte(i int) byte       { return g.data[i] }
func (g Global) DataCopy() []byte          { return slices.Clone(g.data) }
func (g *Global) SetData(b []byte)         { g.data = slices.Clone(b) }
func (g Global) RelocsLen() int            { return len(g.relocs) }
func (g Global) Reloc(i int) GlobalReloc   { return g.relocs[i] }
func (g Global) RelocsCopy() []GlobalReloc { return slices.Clone(g.relocs) }
func (g *Global) SetRelocs(r []GlobalReloc) {
	if len(r) == 0 {
		g.relocs = nil
		return
	}
	g.relocs = slices.Clone(r)
}

// EmbedBlob represents a static //go:embed file payload.
// Payload bytes and SHA-256 digest are updated together by SetData during
// single-owner construction; once the owning Package is frozen, all read
// methods are safe for concurrent reads across workers and derived packages.
type EmbedBlob struct {
	Sym       string
	Name      string
	VarSym    string // Owning Go package variable symbol (empty for standalone blobs)
	data      []byte
	digest    [32]byte
	hasDigest bool
}

func (e EmbedBlob) DataLen() int        { return len(e.data) }
func (e EmbedBlob) DataByte(i int) byte { return e.data[i] }
func (e EmbedBlob) DataCopy() []byte    { return slices.Clone(e.data) }
func (e EmbedBlob) SHA256() [32]byte {
	if !e.hasDigest {
		return sha256.Sum256(e.data)
	}
	return e.digest
}
func (e *EmbedBlob) SetData(b []byte) {
	e.data = slices.Clone(b)
	e.digest = sha256.Sum256(e.data)
	e.hasDigest = true
}

// Package holds a Go-semantic SSA IR snapshot for one compilation unit.
// Functions are stored in deterministic insertion order alongside an O(1)
// symbol-to-index map. Calling Freeze() or Derive() runs full Package.Verify()
// and permanently freezes p (via atomic.Bool) so downstream passes and parallel
// build targets can safely share unmodified functions, types, globals, and embeds.
type Package struct {
	pkgPath           string
	wordSize          int64 // Target Go pointer/word storage width (4 or 8)
	addrSize          int64 // Target physical C address width (4 or 8, <= wordSize)
	frozen            atomic.Bool
	importMu          sync.Mutex
	importCached      bool
	importUncacheable bool
	importBytes       []byte
	importErr         error
	exportOnly        bool // Selective cross-package view, missing definitions and package state.
	parent            *Package
	baseTypes         int
	baseSyms          int
	baseSrcFiles      int
	types             []typeRecord
	tupleCache        map[string]TypeID
	symbols           []string
	symIndex          map[string]SymID
	srcFiles          []string
	srcFileIndex      map[string]uint32
	globals           []Global
	funcs             []*funcData
	funcIndex         map[string]int
	initSyms          []SymID
	embeds            []EmbedBlob
	summary           *RawSummary
	summaryInline     map[string]struct{}
	pkgNames          map[string]string // import path -> declared Go package name (pkg.Name())
	coroFrames        map[string]CoroFrameMeta
	coroByResume      map[string]string
	derivedFacts      map[string]DerivedFuncFacts
	pgoHot            map[string]bool
}

// NewPackage creates a mutable root Package with the target's Go word width
// (4 or 8) and physical C address width (2, 4, or 8, <= goWordSize). TypeID(0)
// is reserved exclusively for TypeMem.
func NewPackage(pkgPath string, goWordSize, physAddrSize int64) *Package {
	if goWordSize != 4 && goWordSize != 8 {
		panic("goir: unsupported Go word size (expected 4 or 8)")
	}
	if (physAddrSize != 2 && physAddrSize != 4 && physAddrSize != 8) || physAddrSize > goWordSize {
		panic("goir: unsupported physical address size")
	}
	return &Package{
		pkgPath:  pkgPath,
		wordSize: goWordSize,
		addrSize: physAddrSize,
		types:    []typeRecord{{id: 0, kind: TypeMem, size: 0, align: 1}},
	}
}

// MemType returns the reserved TypeMem TypeID (0) for SSA memory-state tokens.
func (p *Package) MemType() TypeID {
	if len(p.types) == 0 || p.types[0].kind != TypeMem {
		panic("goir: Package must be constructed via NewPackage so TypeMem is reserved at TypeID 0")
	}
	return 0
}

// VerifyAndFreeze runs full Package.Verify() once when VerifyEnabled() holds
// and permanently seals p on success, leaving p mutable on failure. In default
// production builds it seals p directly without repeating the O(N) IR walk.
func (p *Package) VerifyAndFreeze() error {
	if p == nil || p.frozen.Load() {
		return nil
	}
	if VerifyEnabled() {
		if err := p.Verify(); err != nil {
			return err
		}
	}
	p.frozen.Store(true)
	return nil
}

// Freeze runs full Package.Verify() and permanently seals p ONLY if all checks
// succeed. Panics (leaving p mutable) if any invariant is violated.
func (p *Package) Freeze() {
	if err := p.VerifyAndFreeze(); err != nil {
		panic("goir: cannot freeze Package: " + err.Error())
	}
}

func (p *Package) IsFrozen() bool { return p != nil && p.frozen.Load() }

func (p *Package) requireMutable() {
	if p == nil {
		panic("goir: nil Package")
	}
	if p.frozen.Load() {
		panic("goir: cannot mutate frozen Package")
	}
}

func (p *Package) layoutWidths() (wordSize, addrSize int64) {
	ws := p.wordSize
	if ws == 0 {
		ws = 8
	}
	as := p.addrSize
	if as == 0 {
		as = ws
	}
	return ws, as
}

func (p *Package) WordSize() int64 {
	ws, _ := p.layoutWidths()
	return ws
}

func (p *Package) AddrSize() int64 {
	_, as := p.layoutWidths()
	return as
}

// maxAlign returns the target's maximum natural Go scalar alignment:
// 1 byte on 16-bit-address targets (AVR, I64Align=1), wordSize otherwise.
func (p *Package) maxAlign() int64 {
	ws, as := p.layoutWidths()
	if as == 2 {
		return 1
	}
	return ws
}

// ptrAlign returns the alignment of Go pointer-bearing storage slots (*T,
// unsafe.Pointer, string, slice, interface, map, chan, Go funcval). Keeping
// Go pointer slots aligned to wordSize ensures every pointer field lands at an
// exact word boundary for goir.VisitPtrWords and GC pointer bitmaps, even on
// AVR where scalar alignment (maxAlign) is 1 byte.
func (p *Package) ptrAlign() int64 {
	ws, _ := p.layoutWidths()
	return ws
}

func (p *Package) PkgPath() string { return p.pkgPath }

// SetPkgShortName records a declared Go package name for pkgPath when it
// differs from the default import-path basename (e.g. `package p` in
// `test/embed0`) so RTTI type strings match Go reflect output.
func (p *Package) SetPkgShortName(pkgPath, name string) { p.SetPkgName(pkgPath, name) }

// PkgShortName returns the declared Go package name recorded for pkgPath, or
// the empty string when the default import-path basename applies.
func (p *Package) PkgShortName(pkgPath string) string {
	name, _ := p.PkgName(pkgPath)
	return name
}
func (p *Package) NumTypes() int              { return len(p.types) }
func (p *Package) validTypeID(id TypeID) bool { return uint64(id) < uint64(len(p.types)) }
func (p *Package) Type(id TypeID) Type {
	if !p.validTypeID(id) {
		panic("goir: Package.Type TypeID out of range")
	}
	return Type{pkg: p, id: id}
}
func (p *Package) NumSymbols() int          { return len(p.symbols) }
func (p *Package) validSymID(id SymID) bool { return uint64(id) < uint64(len(p.symbols)) }
func (p *Package) Symbol(id SymID) string   { return p.symbols[id] }
func (p *Package) Policy() PkgPolicy        { return PkgPolicy{pkgPath: p.pkgPath} }
func (p *Package) NumFuncs() int            { return len(p.funcs) }
func (p *Package) FuncAt(i int) Func        { return Func{rec: p.funcs[i]} }
func (p *Package) OwnsFunc(f Func) bool     { return p != nil && f.rec != nil && f.rec.pkg == p }
func (p *Package) NumGlobals() int          { return len(p.globals) }
func (p *Package) Global(i int) Global      { return p.globals[i] }
func (p *Package) NumEmbeds() int           { return len(p.embeds) }
func (p *Package) Embed(i int) EmbedBlob    { return p.embeds[i] }
func (p *Package) NumInitSyms() int         { return len(p.initSyms) }
func (p *Package) InitSym(i int) SymID      { return p.initSyms[i] }
func (p *Package) Summary() *RawSummary     { return p.summary.Clone() }

// SummaryView returns a read-only pointer to p's RawSummary without cloning.
// Callers must treat the returned summary and all nested slices/maps as
// strictly immutable.
func (p *Package) SummaryView() *RawSummary {
	if p == nil {
		return nil
	}
	return p.summary
}

// IsSummaryInlineCandidate reports whether sym is marked InlineCandidate in
// p's immutable RawSummary without cloning the summary.
func (p *Package) IsSummaryInlineCandidate(sym string) bool {
	if p == nil || sym == "" || len(p.summaryInline) == 0 {
		return false
	}
	_, ok := p.summaryInline[sym]
	return ok
}

// SummaryInlineSyms returns the set of symbols eligible for cross-package
// export from p's RawSummary without cloning the summary.
func (p *Package) SummaryInlineSyms(includeRuntimeHelpers bool) map[string]bool {
	if p == nil || p.summary == nil || len(p.summary.Funcs) == 0 {
		return nil
	}
	var out map[string]bool
	for i := range p.summary.Funcs {
		fs := &p.summary.Funcs[i]
		if fs.InlineCandidate || (includeRuntimeHelpers && IsRuntimeInlineHelper(fs.Sym)) {
			if out == nil {
				out = make(map[string]bool, max(len(p.summaryInline), 8))
			}
			out[fs.Sym] = true
		}
	}
	return out
}

func (p *Package) AddSymbol(sym string) SymID {
	p.requireMutable()
	id := SymID(len(p.symbols))
	p.symbols = append(p.symbols, sym)
	if p.symIndex != nil {
		if _, exists := p.symIndex[sym]; !exists {
			p.symIndex[sym] = id
		}
	}
	return id
}

// InternSymbol returns the existing SymID for sym if already registered in p,
// or appends sym and returns its new SymID. Use InternSymbol in optimization
// and coroutine passes to avoid unbounded duplicate symbol table growth.
func (p *Package) InternSymbol(sym string) SymID {
	p.requireMutable()
	if p.symIndex == nil {
		p.symIndex = make(map[string]SymID, len(p.symbols)+8)
		for i, existing := range p.symbols {
			if _, ok := p.symIndex[existing]; !ok {
				p.symIndex[existing] = SymID(i)
			}
		}
	}
	if id, ok := p.symIndex[sym]; ok {
		return id
	}
	id := SymID(len(p.symbols))
	p.symbols = append(p.symbols, sym)
	p.symIndex[sym] = id
	return id
}

func (p *Package) AddGlobal(g Global) int {
	p.requireMutable()
	p.globals = append(p.globals, g)
	return len(p.globals) - 1
}

func (p *Package) SetGlobal(i int, g Global) {
	p.requireMutable()
	p.globals[i] = g
}

func (p *Package) AddEmbed(e EmbedBlob) int {
	p.requireMutable()
	p.embeds = append(p.embeds, e)
	return len(p.embeds) - 1
}

func (p *Package) SetEmbed(i int, e EmbedBlob) {
	p.requireMutable()
	p.embeds[i] = e
}

func (p *Package) AddInitSym(id SymID) {
	p.requireMutable()
	if !p.validSymID(id) {
		panic("goir: AddInitSym SymID out of range")
	}
	p.initSyms = append(p.initSyms, id)
}

func (p *Package) SetSummary(s *RawSummary) {
	p.setOwnedSummary(s.Clone())
}

func (p *Package) setOwnedSummary(s *RawSummary) {
	p.requireMutable()
	p.summary = s
	p.summaryInline = nil
	if p.summary == nil || len(p.summary.Funcs) == 0 {
		return
	}
	for i := range p.summary.Funcs {
		fs := &p.summary.Funcs[i]
		if fs.InlineCandidate && fs.Sym != "" {
			if p.summaryInline == nil {
				p.summaryInline = make(map[string]struct{}, 32)
			}
			p.summaryInline[fs.Sym] = struct{}{}
		}
	}
}

// SetPkgName records the declared Go package name (go/types.Package.Name) for
// import path pkgPath so downstream RTTI formatting uses the exact declared
// package qualifier rather than approximating from the import path.
func (p *Package) SetPkgName(pkgPath, name string) {
	p.requireMutable()
	if pkgPath == "" || name == "" {
		return
	}
	if p.pkgNames == nil {
		p.pkgNames = make(map[string]string, 4)
	}
	p.pkgNames[pkgPath] = name
}

// PkgName returns the declared Go package name recorded for pkgPath, if present.
func (p *Package) PkgName(pkgPath string) (string, bool) {
	if p == nil || len(p.pkgNames) == 0 {
		return "", false
	}
	name, ok := p.pkgNames[pkgPath]
	return name, ok
}

// PkgNames returns a defensive copy of the pkgPath -> declared package name
// mapping (or nil when empty).
func (p *Package) PkgNames() map[string]string {
	if p == nil || len(p.pkgNames) == 0 {
		return nil
	}
	return maps.Clone(p.pkgNames)
}

func (p *Package) isCompatibleDescendantOf(anc *Package) bool {
	if p == nil || anc == nil {
		return false
	}
	pWS, pAS := p.layoutWidths()
	aWS, aAS := anc.layoutWidths()
	if pWS != aWS || pAS != aAS {
		return false
	}
	minTypes := len(p.types)
	minSyms := len(p.symbols)
	minSrcFiles := len(p.srcFiles)
	for cur := p; cur != nil; cur = cur.parent {
		if cur == anc {
			return len(anc.types) <= minTypes && len(anc.symbols) <= minSyms && len(anc.srcFiles) <= minSrcFiles
		}
		minTypes = min(minTypes, cur.baseTypes)
		minSyms = min(minSyms, cur.baseSyms)
		minSrcFiles = min(minSrcFiles, cur.baseSrcFiles)
	}
	return false
}

// Derive freezes p and returns a new mutable output Package for optimization
// and coroutine transformations retaining unmodified functions zero-clone
// alongside isolated copies of p's type, symbol, function-index, global,
// embed, pkgNames, and summary tables.
func (p *Package) Derive() *Package {
	if p == nil {
		return &Package{}
	}
	p.Freeze()
	return p.DeriveScratch()
}

// DeriveScratch returns a mutable derivative sharing p's current type, symbol,
// and function prefix WITHOUT freezing p. Intended for read-only analysis views
// (such as coro.AnalyzeFrame / coro.FrameAnalyzer) while p is not mutated.
func (p *Package) DeriveScratch() *Package {
	if p == nil {
		return &Package{}
	}
	ws, as := p.layoutWidths()
	return &Package{
		pkgPath:       p.pkgPath,
		wordSize:      ws,
		addrSize:      as,
		parent:        p,
		baseTypes:     len(p.types),
		baseSyms:      len(p.symbols),
		baseSrcFiles:  len(p.srcFiles),
		types:         slices.Clone(p.types),
		tupleCache:    maps.Clone(p.tupleCache),
		symbols:       slices.Clone(p.symbols),
		symIndex:      maps.Clone(p.symIndex),
		srcFiles:      slices.Clone(p.srcFiles),
		srcFileIndex:  maps.Clone(p.srcFileIndex),
		globals:       slices.Clone(p.globals),
		funcs:         slices.Clone(p.funcs),
		funcIndex:     maps.Clone(p.funcIndex),
		initSyms:      slices.Clone(p.initSyms),
		embeds:        slices.Clone(p.embeds),
		summary:       p.summary,
		summaryInline: p.summaryInline,
		pkgNames:      maps.Clone(p.pkgNames),
		coroFrames:    cloneCoroFramesMap(p.coroFrames),
		coroByResume:  maps.Clone(p.coroByResume),
		derivedFacts:  cloneDerivedFactsMap(p.derivedFacts),
		pgoHot:        maps.Clone(p.pgoHot),
	}
}

func (p *Package) sharesPrefixAt(other *Package, id TypeID) bool {
	if p == nil || other == nil {
		return false
	}
	if p == other {
		return true
	}
	check := func(desc, anc *Package) bool {
		minTypes := len(desc.types)
		for cur := desc; cur != nil; cur = cur.parent {
			if cur == anc {
				return uint64(id) < uint64(minTypes) && uint64(id) < uint64(len(anc.types))
			}
			minTypes = min(minTypes, cur.baseTypes)
		}
		return false
	}
	return check(p, other) || check(other, p)
}

func (p *Package) NewFuncBuilder(sym string, sigID TypeID) *FuncBuilder {
	p.requireMutable()
	if sym == "" {
		panic("goir: NewFuncBuilder requires a non-empty symbol name")
	}
	if !p.validTypeID(sigID) || p.types[sigID].kind != TypeFunc {
		panic("goir: NewFuncBuilder requires a valid TypeFunc SigID in target Package")
	}
	return &FuncBuilder{
		rec: &funcData{
			sym:   sym,
			sigID: sigID,
			pkg:   p,
		},
	}
}

func (p *Package) NewFunc(sym string, sigID TypeID) Func {
	return p.AddFunc(p.NewFuncBuilder(sym, sigID))
}

func (p *Package) AddFunc(fb *FuncBuilder) Func {
	p.requireMutable()
	if fb == nil || fb.rec == nil {
		panic("goir: AddFunc requires a non-nil FuncBuilder")
	}
	if fb.rec.committed {
		panic("goir: FuncBuilder already committed")
	}
	if fb.rec.sym == "" {
		panic("goir: AddFunc requires a non-empty Func symbol")
	}
	if fb.rec.pkg != p {
		panic("goir: FuncBuilder must be bound to target Package via NewFuncBuilder/CloneVariantInto before AddFunc")
	}
	if p.funcIndex == nil {
		p.funcIndex = make(map[string]int)
	}
	if _, exists := p.funcIndex[fb.rec.sym]; exists {
		panic("goir: duplicate Func symbol in AddFunc (use ReplaceFunc to substitute an existing function)")
	}
	fb.rec.committed = true
	p.funcIndex[fb.rec.sym] = len(p.funcs)
	p.funcs = append(p.funcs, fb.rec)
	return Func{rec: fb.rec}
}

func (p *Package) ReplaceFunc(fb *FuncBuilder) Func {
	p.requireMutable()
	if fb == nil || fb.rec == nil {
		panic("goir: ReplaceFunc requires a non-nil FuncBuilder")
	}
	if fb.rec.committed {
		panic("goir: FuncBuilder already committed")
	}
	if fb.rec.pkg != p {
		panic("goir: FuncBuilder must be bound to target Package via CloneInto before ReplaceFunc")
	}
	idx, ok := p.funcIndex[fb.rec.sym]
	if !ok {
		panic("goir: ReplaceFunc symbol not found in Package")
	}
	fb.rec.committed = true
	p.funcs[idx] = fb.rec
	return Func{rec: fb.rec}
}

func (p *Package) Func(sym string) Func {
	if p == nil || p.funcIndex == nil {
		return Func{}
	}
	idx, ok := p.funcIndex[sym]
	if !ok {
		return Func{}
	}
	return Func{rec: p.funcs[idx]}
}
