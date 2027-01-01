package dag

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/linker"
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
	if strings.HasSuffix(sym, ".$typelinks") || strings.HasSuffix(sym, "$gcCoroNode") || strings.HasSuffix(sym, ".$gcCoroBitmaps") {
		return true
	}
	if g.Linkage != lir.LinkOnceODR || isPkgOwnSym(sym, cguID) {
		return false
	}
	return strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "go:itab.")
}

const (
	cguRTReqStartup    uint8 = 1 << 0
	cguRTReqMinimalIO  uint8 = 1 << 1
	cguRTReqPrintFloat uint8 = 1 << 2
	cguRTReqAll        uint8 = cguRTReqStartup | cguRTReqMinimalIO | cguRTReqPrintFloat
)

func isMinimalPrintFloatSym(sym string) bool {
	return strings.HasPrefix(sym, "runtime.printfloat") ||
		strings.HasPrefix(sym, "runtime.printcomplex")
}

func requiresRuntimeSym(sym string) bool {
	if sym == "runtime.gTLS" || sym == "__llgo_cfence_safe_token" {
		return true
	}
	return strings.HasPrefix(sym, "runtime.") && !isMinimalFreestandingRuntimeSym(sym)
}

// analyzeCGURuntimeReq classifies the runtime symbols required by any
// executable/reachable function or live global in a non-runtime CGU:
//   - cguRTReqStartup: non-passthrough swiftself TLS, runtime.gTLS, any
//     non-minimal runtime.* symbol, __llgo_cfence_safe_token, or a bodyless
//     own-package CCGo linkname declaration satisfied by runtime.
//   - cguRTReqMinimalIO: minimal freestanding print/stdout/exit hooks.
//   - cguRTReqPrintFloat: float/complex builtin print helpers (print_float.go).
//
// Unreferenced compiler-synthesized LinkOnceODR RTTI helpers are ignored unless
// transitively reachable from an executable root or live global, while real
// user packages (even modules named rtti.*) are always preserved as roots.
func analyzeCGURuntimeReq(cgu *lir.CGU) uint8 {
	if cgu == nil {
		return 0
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

	var req uint8
	noteSym := func(sym string) {
		if sym == "" {
			return
		}
		if isMinimalFreestandingRuntimeSym(sym) {
			req |= cguRTReqMinimalIO
			if isMinimalPrintFloatSym(sym) {
				req |= cguRTReqPrintFloat
			}
			return
		}
		if requiresRuntimeSym(sym) {
			req |= cguRTReqStartup
			return
		}
		// A bodyless CCGo declaration owned by this package (e.g.
		// internal/cpu.doinit pushed via //go:linkname from runtime) requires
		// the full runtime unit when not satisfied by package assembly.
		if fn := allFuncs[sym]; fn != nil && fn.NumBlocks() == 0 && fn.Spec.Sig.CallConv == lir.CCGo && isPkgOwnSym(sym, cgu.ID) {
			req |= cguRTReqStartup
		}
	}

	for len(funcQueue) > 0 || len(globalQueue) > 0 {
		for len(funcQueue) > 0 {
			fn := funcQueue[0]
			funcQueue = funcQueue[1:]
			if req&cguRTReqStartup == 0 && fn.UsesSwiftSelfNonPassthrough(allFuncs) {
				req |= cguRTReqStartup
			}
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					switch v.Op {
					case lir.OpSymAddr, lir.OpCall, lir.OpLandingPad:
						noteSym(v.AuxSym)
						if req == cguRTReqAll {
							return req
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
				noteSym(rel.Sym)
				if req == cguRTReqAll {
					return req
				}
				enqueueSym(rel.Sym)
			}
		}
	}
	return req
}

// cguRequiresRuntimeStartup reports whether any executable/reachable function
// or live global in a non-runtime CGU references runtime.gTLS (including
// non-passthrough reads/writes of the rewritten swiftself TLS parameter) or
// invokes a runtime symbol outside the minimal freestanding print/exit hooks.
func cguRequiresRuntimeStartup(cgu *lir.CGU) bool {
	return analyzeCGURuntimeReq(cgu)&cguRTReqStartup != 0
}

func cguRuntimeReqDiskKey(preObjKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-cgu-rtreq-v4", preObjKey)
}

func loadCGURuntimeReqMask(dc *DiskCache, preObjKey [32]byte) (uint8, bool) {
	if dc == nil {
		return 0, false
	}
	ref, hit, err := dc.Get(cguRuntimeReqDiskKey(preObjKey))
	if err != nil || !hit {
		return 0, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) != 1 {
		return 0, false
	}
	return raw[0], true
}

func saveCGURuntimeReqMask(dc *DiskCache, preObjKey [32]byte, mask uint8) {
	if dc == nil {
		return
	}
	_, _ = dc.PutBytes(cguRuntimeReqDiskKey(preObjKey), []byte{mask})
}

func cachedCGURuntimeReqMask(dc *DiskCache, preObjKey [32]byte) uint8 {
	if mask, ok := loadCGURuntimeReqMask(dc, preObjKey); ok {
		return mask
	}
	return cguRTReqAll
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

func shouldDisableShrinkWrap(prep *preparedBuild) bool {
	return prep != nil && prep.spec != nil && prep.spec.IsDarwin() &&
		prep.facts != nil && prep.facts.HasPanicOnFault()
}

func shouldEnableAsyncUnwind(prep *preparedBuild) bool {
	return prep != nil && prep.facts != nil && prep.facts.HasPanicOnFault()
}

func applyPreparedFaultBackendOpts(opts *backend.Options, prep *preparedBuild) {
	if shouldDisableShrinkWrap(prep) {
		opts.DisableShrinkWrap = true
	}
	if shouldEnableAsyncUnwind(prep) {
		opts.AsyncUnwind = true
	}
}

// effectiveLTOForShrinkWrap disables LTO for Darwin c-archive builds when
// DisableShrinkWrap is active so the resulting archive ships shrink-wrap-safe
// native object files instead of bitcode linked without our LTO flags.
func effectiveLTOForShrinkWrap(cfg build.Config, ltoEnabled, disableShrinkWrap bool) bool {
	if disableShrinkWrap && cfg.Mode == build.ModeCArchive {
		return false
	}
	return ltoEnabled
}

func effectiveLinkerLTOMode(cfg build.Config, ltoEnabled bool) linker.LTOMode {
	if !ltoEnabled {
		return linker.LTOOff
	}
	return toLinkerLTOMode(cfg.LTO)
}

// shouldForceNativeNoLTO reports whether native C/C++ companion objects must
// append -fno-lto (overriding any -flto in Spec.CFlags/CGO_CFLAGS) so Darwin
// builds with DisableShrinkWrap and Go LTO disabled never feed bitcode into a
// link or c-archive that lacks LTO shrink-wrap disabling.
func shouldForceNativeNoLTO(ltoEnabled, disableShrinkWrap bool) bool {
	return disableShrinkWrap && !ltoEnabled
}

func nativeDisableShrinkWrapFlags(srcPath string, disableShrinkWrap, forceNoLTO bool) []string {
	if !disableShrinkWrap && !forceNoLTO {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(srcPath))
	if ext == ".s" {
		return nil
	}
	var flags []string
	if forceNoLTO {
		flags = append(flags, "-fno-lto")
	}
	if disableShrinkWrap {
		flags = append(flags, "-mllvm", "-enable-shrink-wrap=false")
	}
	return flags
}

func mixCodegenDisableShrinkWrap(base [32]byte, disable bool) [32]byte {
	if !disable {
		return base
	}
	return deriveDiskKey("llgo-no-shrink-wrap-v1", base)
}

func mixCodegenFaultOpts(base [32]byte, disableShrinkWrap, asyncUnwind bool) [32]byte {
	key := mixCodegenDisableShrinkWrap(base, disableShrinkWrap)
	if asyncUnwind {
		key = deriveDiskKey("llgo-uwtable-async-v1", key)
	}
	return key
}

func mixNativeShrinkWrapAndNoLTO(base [32]byte, disableShrinkWrap, forceNoLTO bool) [32]byte {
	key := mixCodegenDisableShrinkWrap(base, disableShrinkWrap)
	if forceNoLTO {
		key = deriveDiskKey("llgo-native-no-lto-v1", key)
	}
	return key
}

func pkgBackendOptions(base backend.Options, cfg build.Config, prep *preparedBuild, pkgPath string) (backend.Options, error) {
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pkgPath)
	if err != nil {
		return backend.Options{}, err
	}
	if pkgGC.DisableOpt {
		base.OptLevel = backend.OptO0
	}
	applyPreparedFaultBackendOpts(&base, prep)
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

// Resolve per-package -gcflags in the driver. Both compiler modes receive
// the same restrictions, including the boundary between converthash modes.
// Keep blocked paths in the symbol lookup so a longer path such as foo.v2
// cannot accidentally fall back to the shorter package prefix foo.
func blockedInlinePackages(cfg build.Config, prep *preparedBuild, callerPkg string, callerGC build.GCFlagsPkgOptions) map[string]bool {
	if len(cfg.GCFlags) == 0 || prep == nil {
		return nil
	}
	var blocked map[string]bool
	for p := range prep.l2ByPkg {
		if p == callerPkg {
			continue
		}
		calleeGC, err := resolvePkgGCFlags(cfg, prep, p)
		if err != nil || calleeGC.DisableInline || calleeGC.DisableOpt || calleeGC.SaturatingFloatToInt != callerGC.SaturatingFloatToInt {
			if blocked == nil {
				blocked = make(map[string]bool)
			}
			blocked[p] = true
		}
	}
	return blocked
}

// Runtime helpers use the effective runtime flags, including standalone units.
func allowRuntimeBody(cfg build.Config, prep *preparedBuild, callerGC build.GCFlagsPkgOptions) bool {
	if len(cfg.GCFlags) == 0 || prep == nil {
		return true
	}
	rtGC, err := resolveEffectiveRuntimeGCFlags(cfg, prep)
	return err == nil && !rtGC.DisableInline && !rtGC.DisableOpt && rtGC.SaturatingFloatToInt == callerGC.SaturatingFloatToInt
}
