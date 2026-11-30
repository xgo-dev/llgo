// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	llvm "github.com/xgo-dev/llvm"
)

// A dependency source edit invalidates the frontend's input closure, even when
// the caller ultimately lowers to exactly the same LLVM module. Certify the
// backend action after lowering, before running LLVM optimization or emission.
// Only ordinary native workspace packages with no auxiliary objects qualify.
func (c *context) nativeArchiveAction(task *packageBuildTask) string {
	p := task.pkg
	if !task.parallel || task.kind != cl.PkgNormal || c.mode != ModeBuild || c.buildConf.BuildMode != BuildModeExe ||
		c.frontend == nil || p.frontendOpaque != nil ||
		!c.cacheNativeLinkInputs() || p.Name == "main" || isRuntimePkg(p.PkgPath) || p.AltPkg != nil || p.ForTest != "" ||
		p.Module == nil || moduleVersion(p.Module) != "" || p.ExportFile == "" ||
		c.buildConf.deadcodeDropEnabled() || c.frontend.ctx.packageCacheDisabled(p.ID) {
		return ""
	}
	local := c.frontend.locals[p.ID]
	input := p.cachedPkgInputs
	if local == "" || input == nil || len(input.OtherFiles)+len(input.LLGoFiles)+len(input.CgoLDFlags) != 0 ||
		len(p.ObjFiles)+len(p.ObjBuffers)+len(p.LinkArgs) != 0 {
		return ""
	}
	if flags, imports := collectGoCgoPragmas(p.Syntax); len(flags)+len(imports) != 0 {
		return ""
	}
	// Populate a second cache only after a prior archive exists for this
	// package. A first build cannot reuse any object and ordinary archive
	// publication already covers subsequent builds with no invalidations.
	cm := c.ensureCacheManager()
	target := c.targetTriple()
	dir := filepath.Join(cm.packageDir(target, p.PkgPath), ".native-actions")
	if _, err := os.Stat(dir); err != nil {
		prior, err := cm.listCachedPackages(target, p.PkgPath)
		if err != nil || len(prior) == 0 {
			return ""
		}
	}
	prog := p.LPkg.Prog
	config, err := json.Marshal([]any{"native-archive-v1", local, llvm.Version, prog.Target(), prog.Target().Spec(),
		prog.DataLayout(), c.passOpt, c.buildConf.ltoMode(), c.buildConf.PCLNMode, c.crossCompile.TargetABI,
		prog.DebugInfoOptimized(), prog.GCRootsEnabled(), prog.FuncInfoMetadataEnabled(),
		shouldEmitRuntimeEntrySites(c), darwinSymbolEntries(c), c.dispatchInlineBudgetEnabled()})
	if err != nil {
		return ""
	}
	bc := llvm.WriteBitcodeToMemoryBuffer(p.LPkg.Module())
	defer bc.Dispose()
	key := digestBytes(append(config, digestBytes(bc.Bytes())...))
	return filepath.Join(dir, key)
}

// Each descriptor names exactly the members that normal archive publication
// would write. Store the bytes independently of their archive member names:
// the latter incorporate the current package fingerprint.
type nativeArchiveResult struct {
	Object   string
	PCLN     string
	Globals  []string // defined symbols after optimization, used by the linker
	LinkArgs []string
}

func storeNativeArchiveAction(p *aPackage, action string) {
	if len(p.ObjFiles) != 0 || len(p.ObjBuffers) == 0 || len(p.ObjBuffers) > 2 {
		return
	}
	var result nativeArchiveResult
	for i, member := range p.ObjBuffers {
		if (i == 0 && member.name != filepath.Base(p.ExportFile)+".o") || (i == 1 && member.name != packagePCLNMember) {
			return
		}
		raw := member.buffer.Bytes()
		digest := digestBytes(raw)
		if err := writeFileAtomicBytes(filepath.Join(filepath.Dir(action), digest+".o"), raw); err != nil {
			return
		}
		if i == 0 {
			result.Object = digest
		} else {
			result.PCLN = digest
		}
	}
	for name := range linkedModuleGlobals([]Package{p}) {
		result.Globals = append(result.Globals, name)
	}
	slices.Sort(result.Globals)
	result.LinkArgs = p.LinkArgs
	payload, _ := json.Marshal(result)
	// Bind the small result manifest to its input key and verify both the
	// manifest and the immutable object bytes before attaching any buffers.
	raw := append([]byte(digestBytes(append([]byte(filepath.Base(action)), payload...))), payload...)
	_ = writeFileAtomicBytes(action+".result", raw)
}

func restoreNativeArchiveAction(c *context, p *aPackage, action string) bool {
	raw, err := os.ReadFile(action + ".result")
	if err != nil || len(raw) <= 64 || string(raw[:64]) != digestBytes(append([]byte(filepath.Base(action)), raw[64:]...)) {
		return false
	}
	var r nativeArchiveResult
	if json.Unmarshal(raw[64:], &r) != nil || (r.PCLN == "") != (c.buildConf.PCLNMode == PCLNNone) {
		return false
	}
	load := func(digest, name string) bool {
		if len(digest) != 64 {
			return false
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return false
		}
		buf, err := llvm.NewMemoryBufferFromFile(filepath.Join(filepath.Dir(action), digest+".o"))
		if err != nil {
			return false
		}
		if digestBytes(buf.Bytes()) != digest {
			buf.Dispose()
			return false
		}
		p.ObjBuffers = append(p.ObjBuffers, packageArchiveBuffer{name, buf})
		return true
	}
	if !load(r.Object, filepath.Base(p.ExportFile)+".o") || (r.PCLN != "" && !load(r.PCLN, packagePCLNMember)) {
		p.disposeArchiveBuffers()
		return false
	}
	// Go type and method identities belong to this invocation. Only the set
	// of globals surviving LLVM optimization comes from the cached result.
	c.snapshotBackendPackage(p)
	p.linkSnapshot.abiSymbols = make(map[string]none, len(r.Globals))
	for _, name := range r.Globals {
		p.linkSnapshot.abiSymbols[name] = none{}
	}
	p.LinkArgs = r.LinkArgs
	return true
}
