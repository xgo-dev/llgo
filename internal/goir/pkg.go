package goir

import (
	"crypto/sha256"
	"maps"
	"slices"
	"strings"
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
func (p PkgPolicy) SeedAllFuncsInReach() bool { return p.pkgPath == "runtime" }

// GlobalRelocKind classifies how a static GlobalReloc target symbol is resolved
// during Stage 6 staticdata lowering.
type GlobalRelocKind uint8

const (
	// GlobalRelocAddr relocates directly to the address of Sym (global variable,
	// synthetic static backing table, or native //llgo:cdecl function symbol).
	GlobalRelocAddr GlobalRelocKind = iota
	// GlobalRelocFuncVal relocates to the read-only Go *funcval descriptor
	// (`<Sym>$fval`, or `<Sym>$go$fval` for defined native Go funcs) pointing to Sym.
	GlobalRelocFuncVal
)

// GlobalReloc records one static pointer relocation inside Global.data
// (e.g., nested static tables, static Go function tables, or flash-resident
// vector tables referencing handlers or global symbols without runtime init).
type GlobalReloc struct {
	Offset int64
	Sym    string
	Addend int64
	Kind   GlobalRelocKind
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
	Section   string // Optional custom object section (//llgo:section <name>)
	Weak      bool   // Weak linkage (//llgo:weak)
	Volatile  bool   // Default volatile MMIO accesses (//llgo:volatile)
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

// EscapeCallEdge records one unresolved direct-call parameter-flow edge so
// Stage 3 IPA can propagate EscapeSummary across package boundaries using
// metadata alone (zero IR decoding).
type EscapeCallEdge struct {
	Callee        string   // Direct call target symbol
	ArgParamMasks []uint64 // ArgParamMasks[j] bit k: caller param k flows into callee arg j
	RetEscapes    bool     // Callee return value escapes locally in caller
	RetMutated    bool     // Callee return value is mutated locally in caller
	RetSlotMask   uint64   // Bit r: callee return value flows into caller return slot r
}

// LocalEscape records intra-procedural parameter and closure-environment escape masks
// extracted in Stage 2 and propagated to a whole-program fixed point by Stage 3 IPA.
// ReadOnlyParamMask and RetSlotParamMasks preserve llgo2's cross-package precision
// for non-inlined calls (zero-copy `[]byte(s)` and per-return-slot pointer flow).
type LocalEscape struct {
	NoEscapeParamMask    uint64           // Bit k: param k does not locally escape
	ReadOnlyParamMask    uint64           // Bit k: callee never mutates memory reachable via param k
	RetAliasParamMask    uint64           // Bit k: param k only aliases into return values (coarse union)
	RetSlotParamMasks    []uint64         // RetSlotParamMasks[r] bit k: param k may flow into return slot r
	EnvFieldNoEscapeMask uint64           // Bit f: closure .env field f does not locally escape
	BaseNoEscapeMask     uint64           `json:",omitempty"` // NoEscapeParamMask before conservative CallEdges fallback
	BaseReadOnlyMask     uint64           `json:",omitempty"` // ReadOnlyParamMask before conservative CallEdges fallback
	BaseRetAliasMask     uint64           `json:",omitempty"` // RetAliasParamMask before conservative CallEdges fallback
	BaseRetSlotMasks     []uint64         `json:",omitempty"` // RetSlotParamMasks before conservative CallEdges fallback
	CallEdges            []EscapeCallEdge `json:",omitempty"` // Unresolved direct-call edges for Stage 3 IPA propagation
}

func cloneLocalEscape(le LocalEscape) LocalEscape {
	le.RetSlotParamMasks = slices.Clone(le.RetSlotParamMasks)
	le.BaseRetSlotMasks = slices.Clone(le.BaseRetSlotMasks)
	if len(le.CallEdges) > 0 {
		edges := make([]EscapeCallEdge, len(le.CallEdges))
		for i, e := range le.CallEdges {
			e.ArgParamMasks = slices.Clone(e.ArgParamMasks)
			edges[i] = e
		}
		le.CallEdges = edges
	}
	return le
}

// FuncSigTarget records one reachable function-value or closure target keyed
// by its canonical Go function signature so Stage 3 IPA can partition
// OpCallIndirect MaySuspend propagation by signature instead of tainting all
// indirect callers globally.
type FuncSigTarget struct {
	SigKey    string // Canonical Go function signature key (CanonicalFuncSigKey)
	TargetSym string // Concrete function or closure body symbol
}

// FuncSummary captures local per-function facts needed by Stage 3 pure-metadata IPA.
type FuncSummary struct {
	ReachUses
	Sym                 string
	MethodSlotKey       string          // Signature-qualified method key (MethodSlotKey) for defined concrete methods
	DataRefs            []string        // Referenced global, method-table and address-taken symbols
	DirectCalls         []string        // Direct static call targets
	IfaceCallSlots      []string        // Canonical interface slot keys invoked dynamically
	IfaceMethodNames    []string        // Canonical interface method keys from calls, type asserts, and conversions
	BoxedImpls          []IfaceImpl     // Concrete types boxed into interfaces inside this function
	BoxedTypes          []string        // Canonical keys of concrete types boxed via OpMakeIface
	TypeAssertTypes     []string        // Canonical keys of concrete comma-ok OpTypeAssert targets
	FuncValSigs         []FuncSigTarget // Address-taken functions and closures keyed by canonical signature
	IndirectCallSigs    []string        // Canonical Go function signatures invoked via typed OpCallIndirect
	HasIndirectCall     bool            // Invokes an unknown/untyped function value or raw code ptr; conservatively forces MaySafepoint & MaySuspend
	LocalSuspend        bool            // Contains direct suspend site (chan/select/park/yield)
	LocalSafepoint      bool            // Contains direct GC safepoint (heap alloc, blocking C call, safepoint poll)
	LocalMayPanic       bool            // Function body can locally initiate a Go panic / runtime unwind
	HasLoop             bool            // Contains a CFG cycle
	LoopsNoSuspend      bool            // Every loop in this function is small-bounded or eligible for non-suspending STW+step polling
	SuppressLoopPreempt bool            // Loop preemption suppressed (//go:nosplit, //go:nowritebarrier*, //go:systemstack, //llgo:interrupt, or runtime pkg)
	IsRoot              bool            // Entrypoint / init / exported symbol / runtime bridge
	IsDecl              bool            // Bodyless external/linkname declaration (overridden by cross-package def in IPA)
	Escape              LocalEscape     // Local parameter & closure-env escape masks
	FactoryReturnType   string          // Concrete type returned via interface (e.g. "*sha256.digest")
	InlineCost          int32           // Estimated instruction cost for inlining
	InlineCandidate     bool            // Small body eligible for cross-package inlining
	InlineBodyHash      [32]byte        // Canonical digest of inline candidate body
}

func (f FuncSummary) IsLocallyPureLeaf() bool {
	return !f.LocalSuspend && !f.LocalSafepoint && !f.HasLoop &&
		!f.HasIndirectCall && len(f.DirectCalls) == 0 && len(f.IfaceCallSlots) == 0 &&
		len(f.IndirectCallSigs) == 0 && f.RuntimeInit&UsesPanic == 0
}

// IfaceImpl records one concrete type boxed into an interface slot within the package.
type IfaceImpl struct {
	SlotKey        string // Canonical structural interface method slot key
	ConcreteMethod string // Concrete implementing method symbol
	Receiver       string // Optional canonical concrete boxed receiver type name
}

// RawSummary is the frozen, cacheable L2 per-package IPA metadata produced by Stage 2.
type RawSummary struct {
	PkgPath            string
	Hash               [32]byte
	Reach              *ReachSummary
	Funcs              []FuncSummary
	BoxedImpls         []IfaceImpl         // Concrete types converted to interfaces in this package
	HasFuncBoxedImpls  bool                // True when FuncSummary.BoxedImpls are populated for per-function RTA
	IfaceMethodSets    map[string][]string // Qualified multi-method OpIfaceCall slot key -> sorted required bare slot keys
	TypeChildren       map[string][]string // Canonical type key -> sorted direct structural child type keys
	MethodTypeChildren []MethodTypeEdge    // Defined concrete method signature param/result type edges
	StructTypes        []string            // Canonical keys of named field-bearing structs in this package
	TypelinkLeafTypes  []string            // Canonical keys of non-basic typelink leaf types (named + non-empty unnamed iface)
	HasTypelinks       bool                // True when package contains at least one complete data type descriptor
	HasCCallback       bool                // True if package exports C->Go callbacks
}

func cloneFuncSummary(fs FuncSummary) FuncSummary {
	fs.DataRefs = slices.Clone(fs.DataRefs)
	fs.DirectCalls = slices.Clone(fs.DirectCalls)
	fs.IfaceCallSlots = slices.Clone(fs.IfaceCallSlots)
	fs.IfaceMethodNames = slices.Clone(fs.IfaceMethodNames)
	fs.BoxedImpls = slices.Clone(fs.BoxedImpls)
	fs.BoxedTypes = slices.Clone(fs.BoxedTypes)
	fs.TypeAssertTypes = slices.Clone(fs.TypeAssertTypes)
	fs.FuncValSigs = slices.Clone(fs.FuncValSigs)
	fs.IndirectCallSigs = slices.Clone(fs.IndirectCallSigs)
	fs.Escape = cloneLocalEscape(fs.Escape)
	return fs
}

func cloneRawSummary(s *RawSummary) *RawSummary {
	if s == nil {
		return nil
	}
	var ims map[string][]string
	if len(s.IfaceMethodSets) > 0 {
		ims = make(map[string][]string, len(s.IfaceMethodSets))
		for k, v := range s.IfaceMethodSets {
			ims[k] = slices.Clone(v)
		}
	}
	var tc map[string][]string
	if len(s.TypeChildren) > 0 {
		tc = make(map[string][]string, len(s.TypeChildren))
		for k, v := range s.TypeChildren {
			tc[k] = slices.Clone(v)
		}
	}
	var mtc []MethodTypeEdge
	if len(s.MethodTypeChildren) > 0 {
		mtc = make([]MethodTypeEdge, len(s.MethodTypeChildren))
		for i, e := range s.MethodTypeChildren {
			mtc[i] = MethodTypeEdge{
				Receiver:  e.Receiver,
				MethodKey: e.MethodKey,
				Types:     slices.Clone(e.Types),
			}
		}
	}
	cp := &RawSummary{
		PkgPath:            s.PkgPath,
		Hash:               s.Hash,
		Reach:              s.Reach.clone(),
		Funcs:              make([]FuncSummary, len(s.Funcs)),
		BoxedImpls:         slices.Clone(s.BoxedImpls),
		HasFuncBoxedImpls:  s.HasFuncBoxedImpls,
		IfaceMethodSets:    ims,
		TypeChildren:       tc,
		MethodTypeChildren: mtc,
		StructTypes:        slices.Clone(s.StructTypes),
		TypelinkLeafTypes:  slices.Clone(s.TypelinkLeafTypes),
		HasTypelinks:       s.HasTypelinks,
		HasCCallback:       s.HasCCallback,
	}
	for i := range s.Funcs {
		cp.Funcs[i] = cloneFuncSummary(s.Funcs[i])
	}
	return cp
}

func (s *RawSummary) Func(sym string) (FuncSummary, bool) {
	if s == nil {
		return FuncSummary{}, false
	}
	for i := range s.Funcs {
		if s.Funcs[i].Sym == sym {
			return cloneFuncSummary(s.Funcs[i]), true
		}
	}
	return FuncSummary{}, false
}

// Package holds one stage's Go-semantic SSA IR snapshot.
// Functions are stored in deterministic insertion order alongside an O(1)
// symbol-to-index map. Calling Freeze() or Derive() runs full Package.Verify()
// and permanently freezes p (via atomic.Bool) so downstream stages and parallel
// build targets can safely share unmodified functions, types, globals, and embeds.
type Package struct {
	pkgPath      string
	wordSize     int64 // Target Go pointer/word storage width (4 or 8)
	addrSize     int64 // Target physical C address width (4 or 8, <= wordSize)
	frozen       atomic.Bool
	parent       *Package
	baseTypes    int
	baseSyms     int
	baseSrcFiles int
	types        []typeRecord
	tupleCache   map[string]TypeID
	symbols      []string
	symIndex     map[string]SymID
	srcFiles     []string
	srcFileIndex map[string]uint32
	globals      []Global
	funcs        []*funcData
	funcIndex    map[string]int
	initSyms     []SymID
	embeds       []EmbedBlob
	summary      *RawSummary
	pkgNames     map[string]string // import path -> declared Go package name (pkg.Name())
	coroFrames   map[string]CoroFrameMeta
	derivedFacts map[string]DerivedFuncFacts
}

// NewPackage creates a mutable root Package with the target's Go word width
// (4 or 8) and physical C address width (4 or 8, <= goWordSize). TypeID(0) is
// reserved exclusively for TypeMem.
func NewPackage(pkgPath string, goWordSize, physAddrSize int64) *Package {
	if goWordSize != 4 && goWordSize != 8 {
		panic("goir: unsupported Go word size (expected 4 or 8)")
	}
	if physAddrSize != 4 && physAddrSize != 8 || physAddrSize > goWordSize {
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

// VerifyAndFreeze runs full Package.Verify() once and permanently seals p on
// success, leaving p mutable and returning the error on failure.
func (p *Package) VerifyAndFreeze() error {
	if p == nil || p.frozen.Load() {
		return nil
	}
	if err := p.Verify(); err != nil {
		return err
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

func (p *Package) PkgPath() string { return p.pkgPath }

// SetPkgShortName records a declared Go package name for pkgPath when it
// differs from the default import-path basename (e.g. `package p` in
// `test/embed0`) so RTTI type strings match Go reflect output.
func (p *Package) SetPkgShortName(pkgPath, name string) {
	p.requireMutable()
	if pkgPath == "" || name == "" {
		return
	}
	if p.pkgNames == nil {
		p.pkgNames = make(map[string]string, 4)
	}
	p.pkgNames[pkgPath] = name
}

// PkgShortName returns the declared Go package name recorded for pkgPath, or
// the empty string when the default import-path basename applies.
func (p *Package) PkgShortName(pkgPath string) string {
	if p == nil || p.pkgNames == nil {
		return ""
	}
	return p.pkgNames[pkgPath]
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
func (p *Package) Summary() *RawSummary     { return cloneRawSummary(p.summary) }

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
// or appends sym and returns its new SymID. Use InternSymbol in Stage 4/5
// passes to avoid unbounded duplicate symbol table growth across rewrites.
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
	p.requireMutable()
	p.summary = cloneRawSummary(s)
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

// Derive freezes p and returns a new mutable output Package for Stage 4/5
// transformations retaining unmodified functions zero-clone alongside isolated
// copies of p's type, symbol, function-index, global, embed, pkgNames, and
// summary tables.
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
		pkgPath:      p.pkgPath,
		wordSize:     ws,
		addrSize:     as,
		parent:       p,
		baseTypes:    len(p.types),
		baseSyms:     len(p.symbols),
		baseSrcFiles: len(p.srcFiles),
		types:        slices.Clone(p.types),
		tupleCache:   maps.Clone(p.tupleCache),
		symbols:      slices.Clone(p.symbols),
		symIndex:     maps.Clone(p.symIndex),
		srcFiles:     slices.Clone(p.srcFiles),
		srcFileIndex: maps.Clone(p.srcFileIndex),
		globals:      slices.Clone(p.globals),
		funcs:        slices.Clone(p.funcs),
		funcIndex:    maps.Clone(p.funcIndex),
		initSyms:     slices.Clone(p.initSyms),
		embeds:       slices.Clone(p.embeds),
		summary:      cloneRawSummary(p.summary),
		pkgNames:     maps.Clone(p.pkgNames),
		coroFrames:   cloneCoroFramesMap(p.coroFrames),
		derivedFacts: cloneDerivedFactsMap(p.derivedFacts),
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
