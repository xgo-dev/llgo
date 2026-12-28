package dag

import (
	"crypto/sha256"
	"os"
	"strings"

	"github.com/xgo-dev/llgo/build"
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

// cguRequiresRuntimeStartup reports whether a lowered CGU references
// runtime.gTLS or invokes any runtime symbol outside the freestanding print/
// exit hooks. Used as a post-lowering defense-in-depth gate so minimal direct
// main can never omit runtime.init or pass dummy_tls to code that touches GC
// or runtime TLS.
func cguRequiresRuntimeStartup(cgu *lir.CGU) bool {
	if cgu == nil {
		return false
	}
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == "runtime.gTLS" {
			return true
		}
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op {
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.gTLS" {
						return true
					}
				case lir.OpCall:
					if strings.HasPrefix(v.AuxSym, "runtime.") && !isMinimalFreestandingRuntimeSym(v.AuxSym) {
						return true
					}
				}
			}
		}
	}
	return false
}

func cguRuntimeReqDiskKey(preObjKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-cgu-rtreq-v1", preObjKey)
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

func resolvePkgSaturatingFloatToInt(cfg build.Config, prep *preparedBuild, pkgPath string) (bool, error) {
	if len(cfg.GCFlags) == 0 {
		return cfg.SaturatingFloatToInt, nil
	}
	importPath := pkgPath
	pkgDir := ""
	isStd := false
	if prep != nil {
		if node := prep.nodeByPkg[pkgPath]; node != nil {
			if node.PkgPath != "" {
				importPath = node.PkgPath
			}
			pkgDir = node.Dir
			isStd = node.IsStd()
		}
	}
	isMain := prep != nil && pkgPath == prep.entryPkgPath
	workDir := cfg.Dir
	if workDir == "" && prep != nil && prep.entryNode != nil {
		workDir = prep.entryNode.Dir
	}
	return build.ResolveGCFlagsConverthash(cfg.GCFlags, build.GCFlagsPkgTarget{
		ImportPath: importPath,
		Dir:        pkgDir,
		WorkDir:    workDir,
		IsMain:     isMain,
		IsStd:      isStd,
	})
}

func computePkgCodegenConfig(baseCodegenCfg [32]byte, cfg build.Config, prep *preparedBuild, pPath string) ([32]byte, error) {
	pkgCfg := StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
	satConv, err := resolvePkgSaturatingFloatToInt(cfg, prep, pPath)
	if err != nil {
		return [32]byte{}, err
	}
	if satConv {
		pkgCfg = sha256.Sum256(append(pkgCfg[:], 'S'))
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
