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
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	llvm "github.com/xgo-dev/llvm"
)

func (c *context) nativeArchiveActionDir(task *packageBuildTask) (dir, local string) {
	p := task.pkg
	if !task.parallel || task.kind != cl.PkgNormal || c.mode != ModeBuild || c.buildConf.BuildMode != BuildModeExe ||
		c.frontend == nil || p.frontendOpaque != nil ||
		!c.cacheNativeLinkInputs() || p.Name == "main" || isRuntimePkg(p.PkgPath) || p.AltPkg != nil || p.ForTest != "" ||
		p.Module == nil || moduleVersion(p.Module) != "" || p.ExportFile == "" ||
		c.buildConf.deadcodeDropEnabled() || c.frontend.ctx.packageCacheDisabled(p.ID) {
		return "", ""
	}
	local = c.frontend.locals[p.ID]
	input := p.cachedPkgInputs
	if local == "" || input == nil || len(input.OtherFiles)+len(input.LLGoFiles)+len(input.CgoLDFlags) != 0 ||
		len(p.ObjFiles)+len(p.ObjBuffers)+len(p.LinkArgs) != 0 {
		return "", ""
	}
	if flags, imports := collectGoCgoPragmas(p.Syntax); len(flags)+len(imports) != 0 {
		return "", ""
	}
	return filepath.Join(c.ensureCacheManager().packageDir(c.targetTriple(), p.PkgPath), ".native-actions"), local
}

// A dependency source edit invalidates the frontend's input closure, even when
// the caller ultimately lowers to exactly the same LLVM module. Certify the
// backend action after lowering, before running LLVM optimization or emission.
// Only ordinary native workspace packages with no auxiliary objects qualify.
func (c *context) nativeArchiveAction(task *packageBuildTask) string {
	dir, local := c.nativeArchiveActionDir(task)
	if dir == "" {
		return ""
	}
	prog := task.pkg.LPkg.Prog
	config, err := json.Marshal([]any{"native-archive-v2", local, llvm.Version, prog.Target(), prog.Target().Spec(),
		prog.DataLayout(), c.passOpt, c.buildConf.ltoMode(), c.buildConf.PCLNMode, c.crossCompile.TargetABI,
		prog.DebugInfoOptimized(), prog.GCRootsEnabled(), prog.FuncInfoMetadataEnabled(),
		shouldEmitRuntimeEntrySites(c), darwinSymbolEntries(c), c.dispatchInlineBudgetEnabled()})
	if err != nil {
		return ""
	}
	bc := llvm.WriteBitcodeToMemoryBuffer(task.pkg.LPkg.Module())
	defer bc.Dispose()
	key := digestBytes(append(config, digestBytes(bc.Bytes())...))
	return filepath.Join(dir, key)
}

func (c *context) nativeArchiveActionSharded(task *packageBuildTask, prog llvmgen.Program, shardDigests []string) string {
	dir, local := c.nativeArchiveActionDir(task)
	if dir == "" || prog == nil || len(shardDigests) == 0 {
		return ""
	}
	config, err := json.Marshal([]any{"native-archive-cgu-v1", local, len(shardDigests), llvm.Version, prog.Target(), prog.Target().Spec(),
		prog.DataLayout(), c.passOpt, c.buildConf.ltoMode(), c.buildConf.PCLNMode, c.crossCompile.TargetABI,
		prog.DebugInfoOptimized(), prog.GCRootsEnabled(), prog.FuncInfoMetadataEnabled(),
		shouldEmitRuntimeEntrySites(c), darwinSymbolEntries(c), c.dispatchInlineBudgetEnabled()})
	if err != nil {
		return ""
	}
	payload := append([]byte(nil), config...)
	for _, digest := range shardDigests {
		payload = append(payload, digest...)
	}
	key := digestBytes(payload)
	return filepath.Join(dir, key)
}

// The canonical member name makes a package archive content-addressable even
// when a dependency edit changes its input fingerprint. Reuse the published
// archive, including its PCLN, without retaining a second copy of its objects.
type nativeArchiveResult struct {
	Producer, ArchiveHash string
	Globals, LinkArgs     []string
}

func storeNativeArchiveAction(p *aPackage, action string) {
	if p.ArchiveFile != filepath.Join(filepath.Dir(filepath.Dir(action)), p.Fingerprint+cacheArchiveExt) {
		return
	}
	digest, err := digestFile(p.ArchiveFile)
	if err != nil {
		return
	}
	result := nativeArchiveResult{Producer: p.Fingerprint, ArchiveHash: digest, LinkArgs: p.LinkArgs}
	for name := range linkedModuleGlobals([]Package{p}) {
		result.Globals = append(result.Globals, name)
	}
	slices.Sort(result.Globals)
	payload, _ := json.Marshal(result)
	raw := append([]byte(digestBytes(append([]byte(filepath.Base(action)), payload...))), payload...)
	_ = writeFileAtomicBytes(action+".result", raw)
}

func loadNativeArchiveActionResult(action string) (nativeArchiveResult, string, bool) {
	raw, err := os.ReadFile(action + ".result")
	if err != nil || len(raw) <= 64 || string(raw[:64]) != digestBytes(append([]byte(filepath.Base(action)), raw[64:]...)) {
		return nativeArchiveResult{}, "", false
	}
	var r nativeArchiveResult
	if json.Unmarshal(raw[64:], &r) != nil || len(r.Producer) != 64 {
		return nativeArchiveResult{}, "", false
	}
	if _, err := hex.DecodeString(r.Producer); err != nil {
		return nativeArchiveResult{}, "", false
	}
	path := filepath.Join(filepath.Dir(filepath.Dir(action)), r.Producer+cacheArchiveExt)
	if digest, err := digestFile(path); err != nil || digest != r.ArchiveHash {
		return nativeArchiveResult{}, "", false
	}
	return r, path, true
}

func restoreNativeArchiveAction(c *context, p *aPackage, action string) bool {
	r, path, ok := loadNativeArchiveActionResult(action)
	if !ok {
		return false
	}
	c.snapshotBackendPackage(p)
	p.linkSnapshot.abiSymbols = make(map[string]none, len(r.Globals))
	for _, name := range r.Globals {
		p.linkSnapshot.abiSymbols[name] = none{}
	}
	p.LinkArgs, p.ArchiveFile = r.LinkArgs, path
	return true
}

func restoreNativeArchiveActionSharded(p *aPackage, action string, snaps []*packageLinkSnapshot) bool {
	r, path, ok := loadNativeArchiveActionResult(action)
	if !ok {
		return false
	}
	merged := mergePackageLinkSnapshots(snaps)
	merged.abiSymbols = make(map[string]none, len(r.Globals))
	for _, name := range r.Globals {
		merged.abiSymbols[name] = none{}
	}
	p.linkSnapshot = merged
	p.LinkArgs, p.ArchiveFile = r.LinkArgs, path
	return true
}
