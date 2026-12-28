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

func isDiscardableRTTISym(sym string) bool {
	return strings.HasPrefix(sym, "rtti.") ||
		strings.HasPrefix(sym, "go:itab.") ||
		strings.HasSuffix(sym, ".$registerTypelinks") ||
		strings.HasSuffix(sym, ".$registerGCRoots") ||
		strings.HasSuffix(sym, ".$typelinks")
}

func requiresRuntimeSym(sym string) bool {
	if sym == "runtime.gTLS" {
		return true
	}
	return strings.HasPrefix(sym, "runtime.") && !isMinimalFreestandingRuntimeSym(sym)
}

// cguRequiresRuntimeStartup reports whether any executable/reachable function
// or live global in a non-runtime CGU references runtime.gTLS or invokes a
// runtime symbol outside the minimal freestanding print/exit hooks.
// Unreferenced discardable RTTI helpers (such as rtti.hash.str calling
// runtime.strhash) are ignored unless transitively reachable from an executable
// root or live global, preserving minimal direct main DCE while catching every
// lowered GC/runtime call.
func cguRequiresRuntimeStartup(cgu *lir.CGU) bool {
	if cgu == nil {
		return false
	}
	funcBySym := make(map[string]*lir.Func, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.NumBlocks() > 0 {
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
		if fn == nil || fn.NumBlocks() == 0 || isDiscardableRTTISym(fn.Spec.Sym) {
			continue
		}
		if !seenFunc[fn.Spec.Sym] {
			seenFunc[fn.Spec.Sym] = true
			funcQueue = append(funcQueue, fn)
		}
	}
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if g.ExternDecl || isDiscardableRTTISym(g.Sym) {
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
	return deriveDiskKey("llgo-cgu-rtreq-v2", preObjKey)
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
	workDir := cfg.Dir
	if workDir == "" && prep != nil && prep.entryNode != nil {
		workDir = cleanTestMainDir(prep.entryNode.Dir)
	}
	return build.ResolveGCFlagsPkg(cfg.GCFlags, build.GCFlagsPkgTarget{
		ImportPath: importPath,
		Dir:        pkgDir,
		WorkDir:    workDir,
		IsCmdLine:  isCmdLine,
		IsMain:     isMain,
		IsStd:      isStd,
	})
}

func resolvePkgSaturatingFloatToInt(cfg build.Config, prep *preparedBuild, pkgPath string) (bool, error) {
	opts, err := resolvePkgGCFlags(cfg, prep, pkgPath)
	if err != nil {
		return false, err
	}
	return opts.SaturatingFloatToInt, nil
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
			if strings.HasPrefix(sym, p+".") ||
				strings.HasPrefix(sym, "(*"+p+".") ||
				strings.HasPrefix(sym, "("+p+".") {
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

func computePkgCodegenConfig(baseCodegenCfg [32]byte, cfg build.Config, prep *preparedBuild, pPath string) ([32]byte, error) {
	pkgCfg := StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pPath)
	if err != nil {
		return [32]byte{}, err
	}
	var depChanges []string
	var depBytes []byte
	if len(cfg.GCFlags) > 0 && prep != nil {
		deps := slices.Clone(prep.transDepsByPkg[pPath])
		slices.Sort(deps)
		for _, dep := range deps {
			depGC, depErr := resolvePkgGCFlags(cfg, prep, dep)
			if depErr != nil {
				return [32]byte{}, depErr
			}
			if depGC.DisableInline || depGC.SaturatingFloatToInt != pkgGC.SaturatingFloatToInt {
				depChanges = append(depChanges, dep)
				var db byte
				if depGC.SaturatingFloatToInt {
					db |= 1
				}
				if depGC.DisableInline {
					db |= 2
				}
				depBytes = append(depBytes, db)
			}
		}
	}
	if pkgGC.SaturatingFloatToInt || pkgGC.DisableInline || len(depChanges) > 0 {
		h := sha256.New()
		h.Write([]byte("llgo-pkg-gcflags-v1\x00"))
		h.Write(pkgCfg[:])
		var flagsByte byte
		if pkgGC.SaturatingFloatToInt {
			flagsByte |= 1
		}
		if pkgGC.DisableInline {
			flagsByte |= 2
		}
		h.Write([]byte{flagsByte})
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
	if cfg.OptLevel != build.OptO0 && pkgUsesRuntimeInlineHelpers(prep, pPath) {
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
