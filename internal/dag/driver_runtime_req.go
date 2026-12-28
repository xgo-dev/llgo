package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/toolchain"
)

func isMinimalFreestandingRuntimeSym(sym string) bool {
	switch sym {
	case "runtime.writeStdout",
		"runtime.writeStderr",
		"runtime.osExit":
		return true
	}
	return strings.HasPrefix(sym, "runtime.print")
}

func isPkgOwnSym(sym, pkgPath string) bool {
	if pkgPath == "" || sym == "" {
		return false
	}
	return strings.HasPrefix(sym, pkgPath+".") ||
		strings.HasPrefix(sym, "(*"+pkgPath+".") ||
		strings.HasPrefix(sym, "("+pkgPath+".")
}

func isDiscardableRTTIFunc(fn *lir.Func, cguID string) bool {
	sym := fn.Spec.Sym
	if strings.HasSuffix(sym, ".$registerTypelinks") || strings.HasSuffix(sym, ".$registerGCRoots") {
		return true
	}
	if fn.Spec.Linkage != lir.LinkOnceODR || isPkgOwnSym(sym, cguID) {
		return false
	}
	return strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "go:itab.")
}

func isDiscardableRTTIGlobal(g *lir.Global, cguID string) bool {
	sym := g.Sym
	if strings.HasSuffix(sym, ".$typelinks") {
		return true
	}
	if g.Linkage != lir.LinkOnceODR || isPkgOwnSym(sym, cguID) {
		return false
	}
	return strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "go:itab.")
}

func requiresRuntimeSym(sym string) bool {
	if sym == "runtime.gTLS" {
		return true
	}
	return strings.HasPrefix(sym, "runtime.") && !isMinimalFreestandingRuntimeSym(sym)
}

func callHasSwiftSelfParam(v *lir.Value, caller *lir.Func, allFuncs map[string]*lir.Func) bool {
	if sig, ok := caller.CallSig(v.ID); ok && len(sig.Params) > 0 {
		return sig.Params[len(sig.Params)-1].Attr&lir.ParamSwiftSelf != 0
	}
	if v.Op == lir.OpCall {
		if callee := allFuncs[v.AuxSym]; callee != nil && len(callee.Spec.Sig.Params) > 0 {
			return callee.Spec.Sig.Params[len(callee.Spec.Sig.Params)-1].Attr&lir.ParamSwiftSelf != 0
		}
	}
	return false
}

// funcUsesSwiftSelfNonPassthrough reports whether fn accesses its hidden
// swiftself TLS parameter for anything other than forwarding it untouched as
// the hidden swiftself argument of a Go-ABI call (for example, loading from or
// taking the address of a //go:linkname runtime.gTLS symbol after
// rewriteFuncWithSwiftSelfTLS rewrote OpSymAddr("runtime.gTLS") to OpParam).
func funcUsesSwiftSelfNonPassthrough(fn *lir.Func, allFuncs map[string]*lir.Func) bool {
	tlsIdx := -1
	for i, p := range fn.Spec.Sig.Params {
		if p.Attr&lir.ParamSwiftSelf != 0 {
			tlsIdx = i
			break
		}
	}
	if tlsIdx < 0 {
		return false
	}
	var tlsVals map[ssa.ValueID]bool
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpParam && v.AuxInt == int64(tlsIdx) {
				if tlsVals == nil {
					tlsVals = make(map[ssa.ValueID]bool, 2)
				}
				tlsVals[v.ID] = true
			}
		}
	}
	if len(tlsVals) == 0 {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			nArgs := v.NumArgs()
			for k := range nArgs {
				if !tlsVals[fn.ValueArg(v.ID, k)] {
					continue
				}
				if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) &&
					k == nArgs-1 && callHasSwiftSelfParam(v, fn, allFuncs) {
					continue
				}
				return true
			}
		}
		for c := range b.NumControls() {
			if tlsVals[b.Control(c)] {
				return true
			}
		}
	}
	return false
}

// cguRequiresRuntimeStartup reports whether any executable/reachable function
// or live global in a non-runtime CGU references runtime.gTLS (including
// non-passthrough reads/writes of the rewritten swiftself TLS parameter) or
// invokes a runtime symbol outside the minimal freestanding print/exit hooks.
// Unreferenced compiler-synthesized LinkOnceODR RTTI helpers are ignored unless
// transitively reachable from an executable root or live global, while real
// user packages (even modules named rtti.*) are always preserved as roots.
func cguRequiresRuntimeStartup(cgu *lir.CGU) bool {
	if cgu == nil {
		return false
	}
	allFuncs := make(map[string]*lir.Func, len(cgu.Funcs))
	funcBySym := make(map[string]*lir.Func, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn == nil {
			continue
		}
		allFuncs[fn.Spec.Sym] = fn
		if fn.NumBlocks() > 0 {
			funcBySym[fn.Spec.Sym] = fn
		}
	}
	globalBySym := make(map[string]*lir.Global, len(cgu.Globals))
	for i := range cgu.Globals {
		globalBySym[cgu.Globals[i].Sym] = &cgu.Globals[i]
	}

	seenFunc := make(map[string]bool, len(funcBySym))
	seenGlobal := make(map[string]bool, len(globalBySym))
	funcQueue := make([]*lir.Func, 0, len(funcBySym))
	globalQueue := make([]*lir.Global, 0, len(globalBySym))

	enqueueSym := func(sym string) {
		if sym == "" {
			return
		}
		if fn := funcBySym[sym]; fn != nil && !seenFunc[sym] {
			seenFunc[sym] = true
			funcQueue = append(funcQueue, fn)
		}
		if g := globalBySym[sym]; g != nil && !seenGlobal[sym] {
			seenGlobal[sym] = true
			globalQueue = append(globalQueue, g)
		}
	}

	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || isDiscardableRTTIFunc(fn, cgu.ID) {
			continue
		}
		if !seenFunc[fn.Spec.Sym] {
			seenFunc[fn.Spec.Sym] = true
			funcQueue = append(funcQueue, fn)
		}
	}
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if g.ExternDecl || isDiscardableRTTIGlobal(g, cgu.ID) {
			continue
		}
		if !seenGlobal[g.Sym] {
			seenGlobal[g.Sym] = true
			globalQueue = append(globalQueue, g)
		}
	}

	for len(funcQueue) > 0 || len(globalQueue) > 0 {
		for len(funcQueue) > 0 {
			fn := funcQueue[0]
			funcQueue = funcQueue[1:]
			if funcUsesSwiftSelfNonPassthrough(fn, allFuncs) {
				return true
			}
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					switch v.Op {
					case lir.OpSymAddr, lir.OpCall:
						if requiresRuntimeSym(v.AuxSym) {
							return true
						}
						enqueueSym(v.AuxSym)
					}
				}
			}
		}
		for len(globalQueue) > 0 {
			g := globalQueue[0]
			globalQueue = globalQueue[1:]
			for _, rel := range g.Relocs {
				if requiresRuntimeSym(rel.Sym) {
					return true
				}
				enqueueSym(rel.Sym)
			}
		}
	}
	return false
}

func cguRuntimeReqDiskKey(preObjKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-cgu-rtreq-v3", preObjKey)
}

func loadCGURuntimeReq(dc *DiskCache, preObjKey [32]byte) (needsRT bool, ok bool) {
	if dc == nil {
		return false, false
	}
	ref, hit, err := dc.Get(cguRuntimeReqDiskKey(preObjKey))
	if err != nil || !hit {
		return false, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) != 1 {
		return false, false
	}
	return raw[0] != 0, true
}

func saveCGURuntimeReq(dc *DiskCache, preObjKey [32]byte, needsRT bool) {
	if dc == nil {
		return
	}
	var b byte
	if needsRT {
		b = 1
	}
	_, _ = dc.PutBytes(cguRuntimeReqDiskKey(preObjKey), []byte{b})
}

func cachedCGURequiresRuntime(dc *DiskCache, preObjKey [32]byte) bool {
	if req, ok := loadCGURuntimeReq(dc, preObjKey); ok {
		return req
	}
	return true
}

func cleanTestMainDir(dir string) string {
	if dir == "" {
		return ""
	}
	clean := filepath.Clean(dir)
	if filepath.Base(clean) == "__llgo_testmain__.test" {
		return filepath.Dir(clean)
	}
	return clean
}

func resolveGCFlagsWorkDir(cfg build.Config) string {
	workDir := strings.TrimSpace(cfg.Dir)
	if workDir == "" {
		if wd, err := os.Getwd(); err == nil {
			workDir = wd
		}
	}
	if workDir != "" {
		if abs, err := filepath.Abs(workDir); err == nil {
			workDir = abs
		}
	}
	return workDir
}

func isCmdLinePkg(cfg build.Config, prep *preparedBuild, pkgPath, importPath string) bool {
	if len(cfg.CmdLinePkgs) > 0 {
		return slices.Contains(cfg.CmdLinePkgs, pkgPath) || slices.Contains(cfg.CmdLinePkgs, importPath)
	}
	if prep != nil {
		if pkgPath == prep.entryPkgPath {
			return true
		}
		if prep.graph != nil {
			for _, root := range prep.graph.Roots {
				if root != nil && (root.PkgPath == pkgPath || root.PkgPath == importPath) {
					return true
				}
			}
		}
	}
	return false
}

func resolvePkgGCFlags(cfg build.Config, prep *preparedBuild, pkgPath string) (build.GCFlagsPkgOptions, error) {
	if len(cfg.GCFlags) == 0 {
		return build.GCFlagsPkgOptions{
			SaturatingFloatToInt: cfg.SaturatingFloatToInt,
		}, nil
	}
	importPath := pkgPath
	pkgDir := ""
	isStd := false
	if prep != nil {
		if node := prep.nodeByPkg[pkgPath]; node != nil {
			if node.PkgPath != "" {
				importPath = node.PkgPath
			}
			pkgDir = cleanTestMainDir(node.Dir)
			isStd = node.IsStd()
		}
	}
	isMain := prep != nil && pkgPath == prep.entryPkgPath
	isCmdLine := isCmdLinePkg(cfg, prep, pkgPath, importPath)
	return build.ResolveGCFlagsPkg(cfg.GCFlags, build.GCFlagsPkgTarget{
		ImportPath: importPath,
		Dir:        pkgDir,
		WorkDir:    resolveGCFlagsWorkDir(cfg),
		IsCmdLine:  isCmdLine,
		IsMain:     isMain,
		IsStd:      isStd,
	})
}

func resolveRuntimeUnitGCFlags(cfg build.Config, goTC *toolchain.GoToolchain) (build.GCFlagsPkgOptions, error) {
	if len(cfg.GCFlags) == 0 {
		return build.GCFlagsPkgOptions{
			SaturatingFloatToInt: cfg.SaturatingFloatToInt,
		}, nil
	}
	rtDir := ""
	if goTC != nil && goTC.GOROOT != "" {
		rtDir = filepath.Join(goTC.GOROOT, "src", "runtime")
	}
	return build.ResolveGCFlagsPkg(cfg.GCFlags, build.GCFlagsPkgTarget{
		ImportPath: "runtime",
		Dir:        rtDir,
		WorkDir:    resolveGCFlagsWorkDir(cfg),
		IsCmdLine:  slices.Contains(cfg.CmdLinePkgs, "runtime"),
		IsStd:      true,
	})
}

func resolvePkgSaturatingFloatToInt(cfg build.Config, prep *preparedBuild, pkgPath string) (bool, error) {
	opts, err := resolvePkgGCFlags(cfg, prep, pkgPath)
	if err != nil {
		return false, err
	}
	return opts.SaturatingFloatToInt, nil
}

func gcFlagsOptionsByte(opts build.GCFlagsPkgOptions) byte {
	var b byte
	if opts.SaturatingFloatToInt {
		b |= 1
	}
	if opts.DisableInline {
		b |= 2
	}
	if opts.DisableOpt {
		b |= 4
	}
	return b
}

// wrapCrossPkgBodyReader blocks cross-package inlining whenever the callee
// package is compiled with -gcflags=-l or uses a different converthash mode
// than the caller package.
func wrapCrossPkgBodyReader(
	cfg build.Config,
	prep *preparedBuild,
	callerPkg string,
	callerGC build.GCFlagsPkgOptions,
	baseRead func(string) (goir.Func, bool),
) func(string) (goir.Func, bool) {
	if baseRead == nil || len(cfg.GCFlags) == 0 || prep == nil {
		return baseRead
	}
	pkgPaths := make([]string, 0, len(prep.l2ByPkg))
	for p := range prep.l2ByPkg {
		pkgPaths = append(pkgPaths, p)
	}
	slices.SortFunc(pkgPaths, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return func(sym string) (goir.Func, bool) {
		for _, p := range pkgPaths {
			if isPkgOwnSym(sym, p) {
				if p != callerPkg {
					calleeGC, err := resolvePkgGCFlags(cfg, prep, p)
					if err != nil || calleeGC.DisableInline || calleeGC.SaturatingFloatToInt != callerGC.SaturatingFloatToInt {
						return goir.Func{}, false
					}
				}
				break
			}
		}
		return baseRead(sym)
	}
}

// wrapRuntimeBodyReader applies the same caller/callee -l and converthash
// compatibility gate to ReadRuntimeBody inline helpers from "runtime".
func wrapRuntimeBodyReader(
	cfg build.Config,
	prep *preparedBuild,
	callerGC build.GCFlagsPkgOptions,
	baseRead func(string) (goir.Func, bool),
) func(string) (goir.Func, bool) {
	if baseRead == nil || len(cfg.GCFlags) == 0 || prep == nil {
		return baseRead
	}
	rtGC, err := resolvePkgGCFlags(cfg, prep, "runtime")
	if err != nil || rtGC.DisableInline || rtGC.SaturatingFloatToInt != callerGC.SaturatingFloatToInt {
		return nil
	}
	return baseRead
}

// inlineCandidateCalleePkgs collects every reachable codegen package whose
// bodies can be read into pPath during midend devirtualization/inlining:
// reachable transitive imports, //go:linkname / direct-call / devirtualized
// callee packages (transitively closed), and "runtime" when ReadRuntimeBody
// is enabled. Unrelated callers (e.g. main when compiling lib) and pruned
// type-only packages outside reachableOrder are excluded.
func inlineCandidateCalleePkgs(prep *preparedBuild, diskCache *DiskCache, pPath string) []string {
	if prep == nil {
		return nil
	}
	reachableSet := make(map[string]bool, len(prep.reachableOrder))
	reachPkgs := make([]string, 0, len(prep.reachableOrder))
	for _, rp := range prep.reachableOrder {
		if !reachableSet[rp] {
			reachableSet[rp] = true
			reachPkgs = append(reachPkgs, rp)
		}
	}
	slices.SortFunc(reachPkgs, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	seen := map[string]bool{pPath: true}
	var out []string
	queue := []string{pPath}
	addPkg := func(dep string) {
		if dep == "" || seen[dep] || !reachableSet[dep] {
			return
		}
		seen[dep] = true
		out = append(out, dep)
		queue = append(queue, dep)
	}
	addSym := func(sym string) {
		if sym == "" {
			return
		}
		for _, rp := range reachPkgs {
			if isPkgOwnSym(sym, rp) {
				addPkg(rp)
				return
			}
		}
	}

	if pkgUsesRuntimeInlineHelpers(prep, pPath) {
		addPkg("runtime")
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range prep.transDepsByPkg[cur] {
			addPkg(dep)
		}
		sum := loadL2RawSummary(prep.l2ByPkg[cur], diskCache)
		if sum == nil {
			continue
		}
		for i := range sum.Funcs {
			fs := &sum.Funcs[i]
			for _, sym := range fs.DirectCalls {
				addSym(sym)
			}
			for _, sym := range fs.DataRefs {
				addSym(sym)
			}
			if prep.facts != nil {
				for _, slot := range fs.IfaceCallSlots {
					sf := prep.facts.IfaceSlot(slot)
					if mono, ok := sf.MonomorphicTarget(); ok {
						addSym(mono)
					}
					if bi, ok := sf.BimorphicTargets(); ok {
						addSym(bi[0])
						addSym(bi[1])
					}
				}
			}
		}
	}

	slices.Sort(out)
	return out
}

func computePkgCodegenConfig(baseCodegenCfg [32]byte, cfg build.Config, prep *preparedBuild, diskCache *DiskCache, pPath string) ([32]byte, error) {
	pkgCfg := StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pPath)
	if err != nil {
		return [32]byte{}, err
	}
	var depChanges []string
	var depBytes []byte
	if len(cfg.GCFlags) > 0 && prep != nil {
		for _, dep := range inlineCandidateCalleePkgs(prep, diskCache, pPath) {
			depGC, depErr := resolvePkgGCFlags(cfg, prep, dep)
			if depErr != nil {
				return [32]byte{}, depErr
			}
			if depGC.DisableInline || depGC.SaturatingFloatToInt != pkgGC.SaturatingFloatToInt {
				depChanges = append(depChanges, dep)
				depBytes = append(depBytes, gcFlagsOptionsByte(depGC))
			}
		}
	}
	if pkgGC.SaturatingFloatToInt || pkgGC.DisableInline || pkgGC.DisableOpt || len(depChanges) > 0 {
		h := sha256.New()
		h.Write([]byte("llgo-pkg-gcflags-v2\x00"))
		h.Write(pkgCfg[:])
		h.Write([]byte{gcFlagsOptionsByte(pkgGC)})
		for i, dep := range depChanges {
			h.Write([]byte(dep))
			h.Write([]byte{0, depBytes[i]})
		}
		h.Sum(pkgCfg[:0])
	}
	if cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground && !prep.facts.IsSharedStdPkg(pPath) {
		pkgCfg = sha256.Sum256(append(pkgCfg[:], 'B'))
	}
	if pPath == prep.entryPkgPath {
		pkgCfg = StartupConfig(pkgCfg, prep.facts.ProgramCaps().RuntimeInitFlags)
	}
	if cfg.OptLevel != build.OptO0 && !pkgGC.DisableOpt && !pkgGC.DisableInline && pkgUsesRuntimeInlineHelpers(prep, pPath) {
		pkgCfg = runtimeInlineConfig(pkgCfg, prep.l2ByPkg["runtime"].l2Key)
	}
	return pkgCfg, nil
}

func pkgUsesRuntimeInlineHelpers(prep *preparedBuild, pkgPath string) bool {
	if prep == nil || pkgPath == "" || pkgPath == "runtime" || prep.l2ByPkg["runtime"] == nil {
		return false
	}
	switch pkgPath {
	case "sync", "sync/atomic", "reflect", "internal/abi", "crypto/subtle", "internal/runtime/sys":
		return true
	}
	if node := prep.nodeByPkg[pkgPath]; node != nil {
		for _, imp := range node.Imports {
			switch imp {
			case "runtime", "internal/abi", "internal/runtime/sys":
				return true
			}
		}
	}
	return false
}

func runtimeInlineConfig(config [32]byte, rtL2Key [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-rt-inline-v1\x00"))
	h.Write(config[:])
	h.Write(rtL2Key[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}
