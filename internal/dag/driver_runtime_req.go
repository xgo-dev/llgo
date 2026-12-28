package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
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
			if fn.UsesSwiftSelfNonPassthrough(allFuncs) {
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

// resolveGCFlagsWorkDir returns the absolute working directory matching the
// package loader, preserving significant leading/trailing whitespace in cfg.Dir.
func resolveGCFlagsWorkDir(cfg build.Config) string {
	workDir := cfg.Dir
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

func resolveEffectiveRuntimeGCFlags(cfg build.Config, prep *preparedBuild) (build.GCFlagsPkgOptions, error) {
	if prep != nil && prep.nodeByPkg["runtime"] != nil {
		return resolvePkgGCFlags(cfg, prep, "runtime")
	}
	var goTC *toolchain.GoToolchain
	if prep != nil {
		goTC = prep.goTC
	}
	return resolveRuntimeUnitGCFlags(cfg, goTC)
}

func resolveRuntimeHooksDisabled(cfg build.Config, prep *preparedBuild) (bool, error) {
	if len(cfg.GCFlags) == 0 {
		return false, nil
	}
	rtGC, err := resolveEffectiveRuntimeGCFlags(cfg, prep)
	if err != nil {
		if prep != nil && slices.Contains(prep.reachableOrder, "runtime") {
			return false, err
		}
		return false, nil
	}
	return rtGC.DisableInline || rtGC.DisableOpt, nil
}

func resolvePkgSaturatingFloatToInt(cfg build.Config, prep *preparedBuild, pkgPath string) (bool, error) {
	opts, err := resolvePkgGCFlags(cfg, prep, pkgPath)
	if err != nil {
		return false, err
	}
	return opts.SaturatingFloatToInt, nil
}

func pkgBackendOptions(base backend.Options, cfg build.Config, prep *preparedBuild, pkgPath string) (backend.Options, error) {
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pkgPath)
	if err != nil {
		return backend.Options{}, err
	}
	if pkgGC.DisableOpt {
		base.OptLevel = backend.OptO0
	}
	return base, nil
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
	pkgSet := make(map[string]bool, len(prep.l2ByPkg))
	for p := range prep.l2ByPkg {
		pkgSet[p] = true
	}
	return func(sym string) (goir.Func, bool) {
		if p, ok := resolveSymOwnerPkg(sym, nil, pkgSet); ok && p != callerPkg {
			calleeGC, err := resolvePkgGCFlags(cfg, prep, p)
			if err != nil || calleeGC.DisableInline || calleeGC.DisableOpt || calleeGC.SaturatingFloatToInt != callerGC.SaturatingFloatToInt {
				return goir.Func{}, false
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
	rtGC, err := resolveEffectiveRuntimeGCFlags(cfg, prep)
	if err != nil || rtGC.DisableInline || rtGC.DisableOpt || rtGC.SaturatingFloatToInt != callerGC.SaturatingFloatToInt {
		return nil
	}
	return baseRead
}

// resolveSymOwnerPkg maps an LLGo symbol to its owning package in O(1) expected
// time using the prebuilt symbol table and right-to-left dot prefix probes.
func resolveSymOwnerPkg(sym string, symOwner map[string]string, pkgSet map[string]bool) (string, bool) {
	if sym == "" {
		return "", false
	}
	if symOwner != nil {
		if p, ok := symOwner[sym]; ok {
			return p, true
		}
	}
	s := sym
	if strings.HasPrefix(s, "(*") {
		if closeIdx := strings.IndexByte(s, ')'); closeIdx > 2 {
			s = s[2:closeIdx]
		}
	} else if strings.HasPrefix(s, "(") {
		if closeIdx := strings.IndexByte(s, ')'); closeIdx > 1 {
			s = s[1:closeIdx]
		}
	}
	slashIdx := strings.LastIndexByte(s, '/')
	for idx := strings.LastIndexByte(s, '.'); idx > slashIdx && idx > 0; idx = strings.LastIndexByte(s[:idx], '.') {
		cand := s[:idx]
		if pkgSet[cand] {
			return cand, true
		}
	}
	return "", false
}

// gcFlagsDepIndex precomputes O(P+S) cross-package inline dependency adjacency
// once per preparedBuild so computePkgCodegenConfig never rescans all packages
// per caller. When any reachable package's L2 summary is missing/unreadable on
// disk (warm IPA-plan hit with evicted l2sum sidecar), queries fail closed by
// keying on all reachable packages.
type gcFlagsDepIndex struct {
	allReachable []string
	adj          map[string][]string
	missingSum   map[string]bool
	mu           sync.Mutex
	closureCache map[string][]string
}

func buildGCFlagsDepIndex(prep *preparedBuild, diskCache *DiskCache) *gcFlagsDepIndex {
	idx := &gcFlagsDepIndex{
		adj:          make(map[string][]string, len(prep.reachableOrder)),
		missingSum:   make(map[string]bool),
		closureCache: make(map[string][]string, len(prep.reachableOrder)),
	}
	if prep == nil {
		return idx
	}
	reachSet := make(map[string]bool, len(prep.reachableOrder))
	for _, rp := range prep.reachableOrder {
		if !reachSet[rp] {
			reachSet[rp] = true
			idx.allReachable = append(idx.allReachable, rp)
		}
	}
	slices.Sort(idx.allReachable)

	// Pass 1: load each reachable package's summary once and index defined syms.
	sums := make(map[string]*goir.RawSummary, len(idx.allReachable))
	symOwner := make(map[string]string, len(idx.allReachable)*16)
	for _, rp := range idx.allReachable {
		sum := loadL2RawSummary(prep.l2ByPkg[rp], diskCache)
		if sum == nil {
			idx.missingSum[rp] = true
			continue
		}
		sums[rp] = sum
		for i := range sum.Funcs {
			if sym := sum.Funcs[i].Sym; sym != "" {
				symOwner[sym] = rp
			}
		}
	}

	// Pass 2: build direct package adjacency using O(1) owner lookup and
	// package-scoped IfaceSlotForPkg (preventing shared stdlib cache pollution).
	for _, rp := range idx.allReachable {
		edgeSet := make(map[string]bool)
		var edges []string
		addEdge := func(dep string) {
			if dep == "" || dep == rp || !reachSet[dep] || edgeSet[dep] {
				return
			}
			edgeSet[dep] = true
			edges = append(edges, dep)
		}
		for _, dep := range prep.transDepsByPkg[rp] {
			addEdge(dep)
		}
		if pkgUsesRuntimeInlineHelpers(prep, rp) {
			addEdge("runtime")
		}
		sum := sums[rp]
		if sum != nil {
			for i := range sum.Funcs {
				fs := &sum.Funcs[i]
				for _, sym := range fs.DirectCalls {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, reachSet); ok {
						addEdge(dep)
					}
				}
				for _, sym := range fs.DataRefs {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, reachSet); ok {
						addEdge(dep)
					}
				}
				if prep.facts != nil {
					for _, slot := range fs.IfaceCallSlots {
						sf := prep.facts.IfaceSlotForPkg(rp, slot)
						if mono, ok := sf.MonomorphicTarget(); ok {
							if dep, ok := resolveSymOwnerPkg(mono, symOwner, reachSet); ok {
								addEdge(dep)
							}
						}
						if bi, ok := sf.BimorphicTargets(); ok {
							if dep, ok := resolveSymOwnerPkg(bi[0], symOwner, reachSet); ok {
								addEdge(dep)
							}
							if dep, ok := resolveSymOwnerPkg(bi[1], symOwner, reachSet); ok {
								addEdge(dep)
							}
						}
					}
				}
			}
		}
		idx.adj[rp] = edges
	}
	return idx
}

func (idx *gcFlagsDepIndex) candidatesFor(pPath string) []string {
	idx.mu.Lock()
	if cached, ok := idx.closureCache[pPath]; ok {
		idx.mu.Unlock()
		return cached
	}
	idx.mu.Unlock()

	seen := map[string]bool{pPath: true}
	var out []string
	queue := []string{pPath}
	failClosed := false
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if idx.missingSum[cur] {
			failClosed = true
			break
		}
		for _, dep := range idx.adj[cur] {
			if !seen[dep] {
				seen[dep] = true
				out = append(out, dep)
				queue = append(queue, dep)
			}
		}
	}
	if failClosed {
		out = make([]string, 0, len(idx.allReachable))
		for _, rp := range idx.allReachable {
			if rp != pPath {
				out = append(out, rp)
			}
		}
	} else {
		slices.Sort(out)
	}

	idx.mu.Lock()
	idx.closureCache[pPath] = out
	idx.mu.Unlock()
	return out
}

func (p *preparedBuild) getGCFlagsDepIndex(diskCache *DiskCache) *gcFlagsDepIndex {
	p.gcDepIdxOnce.Do(func() {
		p.gcDepIdx = buildGCFlagsDepIndex(p, diskCache)
	})
	return p.gcDepIdx
}

func inlineCandidateCalleePkgs(prep *preparedBuild, diskCache *DiskCache, pPath string) []string {
	if prep == nil {
		return nil
	}
	return prep.getGCFlagsDepIndex(diskCache).candidatesFor(pPath)
}

func computePkgCodegenConfig(baseCodegenCfg [32]byte, cfg build.Config, prep *preparedBuild, diskCache *DiskCache, pPath string) ([32]byte, error) {
	pkgCfg := StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pPath)
	if err != nil {
		return [32]byte{}, err
	}
	rtHooksDisabled := false
	if len(cfg.GCFlags) > 0 && pPath != "runtime" && cfg.OptLevel != build.OptO0 && !pkgGC.DisableOpt && !pkgGC.DisableInline {
		rtHooksDisabled, err = resolveRuntimeHooksDisabled(cfg, prep)
		if err != nil {
			return [32]byte{}, err
		}
	}
	var depChanges []string
	var depBytes []byte
	if len(cfg.GCFlags) > 0 && prep != nil {
		for _, dep := range inlineCandidateCalleePkgs(prep, diskCache, pPath) {
			depGC, depErr := resolvePkgGCFlags(cfg, prep, dep)
			if depErr != nil {
				return [32]byte{}, depErr
			}
			if depGC.DisableInline || depGC.DisableOpt || depGC.SaturatingFloatToInt != pkgGC.SaturatingFloatToInt {
				depChanges = append(depChanges, dep)
				depBytes = append(depBytes, gcFlagsOptionsByte(depGC))
			}
		}
	}
	if pkgGC.SaturatingFloatToInt || pkgGC.DisableInline || pkgGC.DisableOpt || rtHooksDisabled || len(depChanges) > 0 {
		h := sha256.New()
		h.Write([]byte("llgo-pkg-gcflags-v3\x00"))
		h.Write(pkgCfg[:])
		var extra byte
		if rtHooksDisabled {
			extra = 1
		}
		h.Write([]byte{gcFlagsOptionsByte(pkgGC), extra})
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
	if cfg.OptLevel != build.OptO0 && !pkgGC.DisableOpt && !pkgGC.DisableInline && !rtHooksDisabled && pkgUsesRuntimeInlineHelpers(prep, pPath) {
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
