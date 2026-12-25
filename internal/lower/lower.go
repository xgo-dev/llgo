// Package lower orchestrates Stage 6 strictly monotonic lowering from post-coro
// GoIR to frozen Layer-2 LIR (composing reflectdata, staticdata, C-ABI/CFence,
// defer/EH, liveness/GC shadow stack, dwarfgen, and the final cgu.Verify gate).
package lower

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/dwarfgen"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 6 monotonic lowering and target ABI/GC/DWARF settings.
// Package-local `-ldflags -X` string overrides are applied here (Stage 6.1
// staticdata) so Stage 2 L2 Canonical goir stays shared across builds with
// different `-X` values.
type Options struct {
	Target              *target.Spec
	GoVersion           string
	GCCaps              gc.GCModeCaps
	CallConv            directive.CallConv
	Cache               *ssa.Cache
	DebugInfo           bool
	StringOverrides     map[string]string
	HideInternalSymbols bool
	InlineRuntimeHooks  bool // Attach Stage 6 alwaysinline GC/TLS hooks before Verify/ShardCGU
}

// MaxScalarAggregateBytes is the Stage 6 scalar-SROA ceiling above which
// aggregate values (`PhysArray` / `PhysStruct`) must be lowered by address
// (`OpGEP`/`OpFieldPtr` + `OpMemcpy`/`OpMemmove`/`OpMemset` + sret/byval) and
// checked via (*lir.CGU).VerifyAggregateLimit(MaxScalarAggregateBytes).
const MaxScalarAggregateBytes int64 = 64

// Keep typed references to subpackage contracts explicit for arch_test boundary verification.
var (
	_ func(*goir.Package, *lir.CGU, reflectdata.Options) error                   = reflectdata.Lower
	_ func(*goir.Package, *lir.CGU, staticdata.Options) error                    = staticdata.Lower
	_ func(*lir.Func, liveness.RootInput, gc.GCModeCaps) (*liveness.Plan, error) = liveness.Analyze
	_ func(*lir.CGU, dwarfgen.Options) error                                     = dwarfgen.Emit
	_ func(*lir.CGU, int64) error                                                = (*lir.CGU).VerifyAggregateLimit
	_ bitvec.BitVec
)

// Run lowers frozen post-coro pkg into a verified package-level Layer-2 lir.CGU
// (treated as read-only after handoff; Stage 7 optionally shards large package CGUs
// into multiple verified shard CGUs before backend codegen).
// Stage 6 lowering owns generating balanced GC shadow-stack frames (gcPush/gcPop)
// and C-call exit transitions (clearing in_c_since and reacquiring P if detached)
// on both normal and exceptional unwind exits; CGU.Verify enforces generic physical
// LIR/CFG/SSA structural invariants.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*lir.CGU, error) {
	if pkg == nil {
		return nil, fmt.Errorf("lower: nil goir.Package")
	}
	addrSize := pkg.AddrSize()
	if addrSize != 4 && addrSize != 8 {
		return nil, fmt.Errorf("lower: unsupported package AddrSize %d (expected 4 or 8)", addrSize)
	}
	if opts.Target != nil {
		if ps := opts.Target.PtrSize(); ps != 0 && ps != addrSize {
			return nil, fmt.Errorf("lower: target PtrSize %d disagrees with package AddrSize %d", ps, addrSize)
		}
		if ws := opts.Target.WordSize(); ws != 0 && ws != pkg.WordSize() {
			return nil, fmt.Errorf("lower: target WordSize %d disagrees with package WordSize %d", ws, pkg.WordSize())
		}
	}

	cgu := lir.NewCGU(pkg.PkgPath(), addrSize)
	tm := typelayout.NewMapper(pkg, cgu, opts.Target)

	// Stage 6.1a: Lower globals, //go:embed payloads, -ldflags -X string overrides,
	// and package init tasks without mutating the frozen Stage 2/5 goir.Package.
	staticOpts := staticdata.Options{
		StringOverrides:     opts.StringOverrides,
		HideInternalSymbols: opts.HideInternalSymbols,
		Types:               tm,
	}
	if facts != nil {
		if pf, ok := facts.PkgFacts(pkg.PkgPath()); ok {
			staticOpts.SkipInit = !pf.ReachableInit
			staticOpts.PrunedInitStmts = pf.PrunedInitStmts
		}
	}
	if err := staticdata.Lower(pkg, cgu, staticOpts); err != nil {
		return nil, fmt.Errorf("lower staticdata: %w", err)
	}

	// Stage 6.1b: Materialize RTTI type descriptors, synthesized Eq/Hash helpers,
	// and interface itables.
	reflectOpts := reflectdata.Options{
		PruneMethodTables:   facts != nil && !facts.NeedsAllMethodTablesForPkg(pkg.PkgPath()),
		Target:              opts.Target,
		GoVersion:           opts.GoVersion,
		CallConv:            opts.CallConv,
		HideInternalSymbols: opts.HideInternalSymbols,
		Types:               tm,
	}
	if err := reflectdata.Lower(pkg, cgu, reflectOpts); err != nil {
		return nil, fmt.Errorf("lower reflectdata: %w", err)
	}

	// Stage 6.2 & 6.3: Physical type & function lowering, large-aggregate by-address
	// lowering, write barriers, open-coded defer/EH, and C-call boundary + unwind cleanup.
	tl := newTypeLowerer(pkg, cgu, tm)
	pl := newPkgLowerer(pkg, cgu, facts, opts, tl)
	liveFuncs := computeLowerLiveFuncs(pkg, cgu, facts)
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if fn.IsDefined() && liveFuncs != nil && !liveFuncs[fn.Sym()] {
			continue
		}
		fnIdx, meta, err := pl.lowerFunc(fn)
		if err != nil {
			return nil, err
		}
		// Stage 6.4: precise-shadow GC lowering (liveness.Analyze + cold-branch
		// shrink-wrapping) and single-dominating TLS hoisting.
		if fnIdx >= 0 && meta != nil {
			fnCaps := opts.GCCaps
			if pkg.PkgPath() == "runtime" && fn.IsNoSplit() {
				// Low-level //go:nosplit runtime primitives (tlsPtr, gcPush*,
				// gcPop, gcAlloc*) must never recursively push shadow frames.
				fnCaps.NeedsShadowRoots = false
			} else if pkg.PkgPath() == "internal/runtime/maps" && rtcontract.IsNoAllocMapsLookupSym(fn.Sym()) && !lirFuncCallsAlloc(cgu.Funcs[fnIdx]) {
				// Read-only fast{str,64,32} SwissMap lookup routines proven free of
				// allocation calls never trigger GC; skipping shadow frames and
				// frame-pointer preservation eliminates nested gcPush/gcPop and
				// DWARF cleanup landingpads on hot map lookups.
				fnCaps.NeedsShadowRoots = false
				cgu.Funcs[fnIdx].Spec.Attr &^= lir.AttrPreserveFP
			}
			if err := applyShadowAndTLS(cgu, fnIdx, tl, meta, fnCaps, opts.Cache); err != nil {
				return nil, err
			}
		}
	}

	// Stage 6.4b: Emit static global GC root table and O(1) registration helper
	// for packages with mutable pointer-bearing globals under precise-shadow GC.
	if err := emitGlobalGCRoots(pkg, cgu, pl, tl, opts.GCCaps); err != nil {
		return nil, fmt.Errorf("lower gcroots: %w", err)
	}

	// Stage 6.4c: Attach external declarations with cold/noreturn or readonly/nounwind
	// attributes for called runtime helpers so LLVM can shrink-wrap and hoist loads.
	attachRuntimeDeclAttrs(cgu, pl)

	// Stage 6.4d: Attach Stage 6 alwaysinline runtime GC/TLS hooks before
	// finalizing and freezing the package CGU (lir.ShardCGU replicates them on
	// demand into each referencing shard without mutating frozen CGUs).
	if opts.InlineRuntimeHooks && pkg.PkgPath() != "runtime" {
		if err := AttachRuntimeInlineHooks(cgu, pkg.WordSize()); err != nil {
			return nil, fmt.Errorf("lower inline runtime hooks: %w", err)
		}
	}

	// Stage 6.5a: Target-aware DWARF debug metadata.
	if opts.DebugInfo {
		if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: opts.Target}); err != nil {
			return nil, fmt.Errorf("lower dwarfgen: %w", err)
		}
	}

	// Stage 6.5b: Final structural & large-aggregate verification gates.
	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("lower verify: %w", err)
	}
	if err := cgu.VerifyAggregateLimit(MaxScalarAggregateBytes); err != nil {
		return nil, fmt.Errorf("lower aggregate limit: %w", err)
	}

	cgu.Hash = cgu.ComputeHash()
	return cgu, nil
}

// targetHasNoReturnTrap reports whether the runtime overlay's osExit/panic
// path on spec is guaranteed never to return normally. Targets using
// os_freestanding_other.go (no-op osExit) must not mark trap decls noreturn.
func targetHasNoReturnTrap(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	switch spec.GOOS {
	case "darwin", "linux", "windows", "wasip1":
		return true
	}
	return false
}

func isNoReturnTrapSym(sym string) bool {
	switch sym {
	case "runtime.panicdivide", "runtime.panicshift",
		"runtime.gopanic", "internal/runtime/maps.fatal":
		return true
	}
	return false
}

func isColdCheckSym(sym string) bool {
	switch sym {
	case "runtime.checkNil", "runtime.checkBounds", "runtime.checkSliceBounds":
		return true
	}
	return false
}

func isReadOnlyNoUnwindSym(sym string) bool {
	switch sym {
	case "runtime.memequal", "runtime.memequal8", "runtime.memequal16",
		"runtime.memequal32", "runtime.memequal64", "runtime.memequal128",
		"runtime.memequal_varlen",
		"internal/bytealg.Equal", "internal/bytealg.Compare",
		"internal/bytealg.IndexByte", "internal/bytealg.IndexByteString",
		"internal/bytealg.Count", "internal/bytealg.CountString",
		"internal/runtime/maps.memHashAES", "internal/runtime/maps.memHash64AES",
		"internal/runtime/maps.memHash32AES", "internal/runtime/maps.memHashFallback",
		"internal/runtime/maps.memHash64Fallback", "internal/runtime/maps.memHash32Fallback":
		return true
	}
	return false
}

func runtimeDeclAttrs(sym string, spec *target.Spec) (lir.FuncAttr, bool) {
	if isNoReturnTrapSym(sym) {
		if targetHasNoReturnTrap(spec) {
			return lir.AttrCold | lir.AttrNoReturn, true
		}
		return lir.AttrCold, true
	}
	if isColdCheckSym(sym) {
		return lir.AttrCold, true
	}
	if isReadOnlyNoUnwindSym(sym) {
		return lir.AttrReadOnly | lir.AttrNoUnwind, true
	}
	return 0, false
}

func attachRuntimeDeclAttrs(cgu *lir.CGU, pl *pkgLowerer) {
	type declCall struct {
		ret    lir.TypeID
		cc     lir.CallConv
		params []lir.ParamSpec
		attr   lir.FuncAttr
	}
	found := make(map[string]declCall)
	mismatched := make(map[string]bool)
	var order []string
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op != lir.OpCall {
					continue
				}
				attr, ok := runtimeDeclAttrs(v.AuxSym, pl.opts.Target)
				if !ok || pl.seenFuncs[v.AuxSym] || mismatched[v.AuxSym] {
					continue
				}
				cc := lir.CallConv(v.AuxInt)
				var params []lir.ParamSpec
				if cs, hasSig := fn.CallSig(v.ID); hasSig {
					if cs.CallConv != lir.CCGo {
						cc = cs.CallConv
					}
					if len(cs.Params) == v.NumArgs() {
						params = slices.Clone(cs.Params)
					}
				}
				if params == nil {
					params = make([]lir.ParamSpec, v.NumArgs())
					for ai := range v.NumArgs() {
						params[ai] = lir.ParamSpec{TypeID: v.Arg(ai).TypeID}
					}
				}
				if prev, exists := found[v.AuxSym]; exists {
					if !lirTypesEqual(cgu, prev.ret, v.TypeID) || prev.cc != cc || !lirParamSpecsEqual(cgu, prev.params, params) {
						mismatched[v.AuxSym] = true
					}
					continue
				}
				found[v.AuxSym] = declCall{ret: v.TypeID, cc: cc, params: params, attr: attr}
				order = append(order, v.AuxSym)
			}
		}
	}
	for _, sym := range order {
		if mismatched[sym] {
			continue
		}
		dc := found[sym]
		var results []lir.TypeID
		if cgu.Type(dc.ret).Kind() != lir.PhysVoid {
			results = []lir.TypeID{dc.ret}
		}
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    dc.attr,
			Sig: lir.FuncSig{
				CallConv: dc.cc,
				Params:   dc.params,
				Results:  results,
			},
		})
		pl.seenFuncs[sym] = true
	}
}

func lirParamSpecsEqual(cgu *lir.CGU, a, b []lir.ParamSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Attr != b[i].Attr || a[i].ByValSize != b[i].ByValSize || !lirTypesEqual(cgu, a[i].TypeID, b[i].TypeID) {
			return false
		}
	}
	return true
}

func lirTypesEqual(cgu *lir.CGU, a, b lir.TypeID) bool {
	if a == b {
		return true
	}
	ta, tb := cgu.Type(a), cgu.Type(b)
	if ta.Kind() != tb.Kind() || ta.Size() != tb.Size() || ta.Align() != tb.Align() {
		return false
	}
	switch ta.Kind() {
	case lir.PhysArray, lir.PhysVec:
		return ta.ArrayLen() == tb.ArrayLen() && lirTypesEqual(cgu, ta.Elem().ID(), tb.Elem().ID())
	case lir.PhysStruct:
		if ta.IsPacked() != tb.IsPacked() || ta.NumFields() != tb.NumFields() {
			return false
		}
		for i := range ta.NumFields() {
			if !lirTypesEqual(cgu, ta.FieldID(i), tb.FieldID(i)) {
				return false
			}
		}
	}
	return true
}
func lirFuncCallsAlloc(fn *lir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && rtcontract.IsAllocRuntimeSym(v.AuxSym) {
				return true
			}
		}
	}
	return false
}

func isLowerInitSym(pkgPath, sym string) bool {
	if sym == pkgPath+".init" {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.'
	}
	return false
}

func isLowerExportedMethodSym(sym string) bool {
	if !strings.HasPrefix(sym, "(") {
		return false
	}
	idx := strings.LastIndex(sym, ").")
	if idx < 0 || idx+2 >= len(sym) {
		return false
	}
	mname := sym[idx+2:]
	if strings.ContainsAny(mname, "$./()") {
		return false
	}
	c := mname[0]
	return c >= 'A' && c <= 'Z'
}

// computeLowerLiveFuncs computes the intra-package live defined-function set
// when closed-world IPA facts allow omitting provably dead unreachable bodies.
// Any symbol referenced by staticdata/reflectdata relocations or transitively
// reachable from a live function or exported method (under NeedsAllMethodTables)
// is retained so link-time symbol resolution and reflection remain 100% sound.
func computeLowerLiveFuncs(pkg *goir.Package, cgu *lir.CGU, facts *ipa.ProgramFacts) map[string]bool {
	if pkg == nil || facts == nil || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkgPath == "runtime" || pkg.Policy().SeedAllFuncsInReach() || facts.IsSharedStdPkg(pkgPath) {
		return nil
	}
	pf, ok := facts.PkgFacts(pkgPath)
	if !ok || !pf.Reachable || facts.NeedsAllMethodTablesForPkg(pkgPath) {
		return nil
	}
	relocRefs := make(map[string]bool, len(cgu.Globals))
	for i := range cgu.Globals {
		for _, r := range cgu.Globals[i].Relocs {
			if r.Sym != "" {
				relocRefs[r.Sym] = true
			}
		}
	}
	// Also retain any symbol referenced by already-emitted reflectdata/staticdata helper functions.
	for _, lf := range cgu.Funcs {
		for bi := range lf.NumBlocks() {
			b := lf.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := lf.Value(b.ValueID(vi))
				if v.AuxSym != "" {
					relocRefs[v.AuxSym] = true
				}
			}
		}
	}

	needsAllMT := facts.NeedsAllMethodTablesForPkg(pkgPath)
	defined := make(map[string]goir.Func, pkg.NumFuncs())
	live := make(map[string]bool, pkg.NumFuncs())
	var queue []string
	enqueue := func(sym string) {
		if live[sym] {
			return
		}
		live[sym] = true
		queue = append(queue, sym)
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		defined[sym] = fn
		if !facts.HasFunc(sym) || facts.Func(sym).Reachable() ||
			relocRefs[sym] ||
			fn.IsExported() || fn.WasmExportName() != "" ||
			isLowerInitSym(pkgPath, sym) ||
			sym == "main.main" || sym == pkgPath+".main" ||
			(needsAllMT && isLowerExportedMethodSym(sym)) {
			enqueue(sym)
		}
	}
	if len(live) == len(defined) {
		return nil
	}
	for head := 0; head < len(queue); head++ {
		fn := defined[queue[head]]
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				switch v.Op() {
				case goir.OpCall, goir.OpFuncAddr, goir.OpMakeClosure, goir.OpGoSpawn, goir.OpDeferPush:
					if sym := v.SymName(); sym != "" {
						if _, isDef := defined[sym]; isDef {
							enqueue(sym)
						}
					}
				}
			}
		}
	}
	return live
}
