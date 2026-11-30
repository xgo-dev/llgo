// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	gllvm "github.com/xgo-dev/llvm"
)

const (
	parallelCodegenMinFuncs = 128
	parallelCodegenMinBBs   = 256
	parallelCodegenMaxCGUs  = 6
)

var activeParallelCodegenWorkers atomic.Int32

func normalizeNativeActionBuffers(aPkg *aPackage, base string) bool {
	if len(aPkg.ObjBuffers) == 0 {
		return false
	}
	end := len(aPkg.ObjBuffers)
	if aPkg.ObjBuffers[end-1].name == packagePCLNMember {
		end--
	}
	if end == 0 {
		return false
	}
	if end == 1 && aPkg.ObjBuffers[0].name == base+".o" {
		aPkg.ObjBuffers[0].name = "_llgo_.o"
		return true
	}
	for i := range end {
		if aPkg.ObjBuffers[i].name != fmt.Sprintf("%s.%d.o", base, i) {
			return false
		}
	}
	for i := range end {
		aPkg.ObjBuffers[i].name = fmt.Sprintf("_llgo_.%d.o", i)
	}
	return true
}

// exportPackageObjects emits one or more native object buffers for pkg. For
// large non-LTO native modules when parallel workers are available, it splits
// post-optimization IR into balanced codegen units and runs LLVM machine
// codegen concurrently across isolated LLVM contexts.
func exportPackageObjects(ctx *context, pkgPath, exportFile string, pkg llvmgen.Package) (string, []packageArchiveBuffer, error) {
	prepareWasmGCGlobals(pkg.Module(), pkg.Prog.GCRootsEnabled(), pkgPath+"/"+filepath.Base(exportFile), ctx.buildConf.goGlobalDCEEnabled())
	applyWASILTOFeatures(ctx, pkg.Module())
	applyEmscriptenEHFeature(ctx, pkg.Module())
	if !useInMemoryNativeCodegen(ctx) {
		path, err := exportObjectWithClang(ctx, pkgPath, exportFile, []byte(pkg.String()))
		return path, nil, err
	}
	if ctx.buildConf.CheckLLFiles || ctx.buildConf.GenLL {
		if err := dumpLLVMIRIfNeeded(ctx, pkgPath, exportFile, pkg.String()); err != nil {
			return "", nil, err
		}
	}
	if shards := parallelCodegenShardCount(ctx, pkg); shards > 1 {
		bufs, err := emitPackageObjectsParallel(ctx, pkgPath, exportFile, pkg, shards)
		if err == nil {
			return "", bufs, nil
		}
		// Fall back cleanly to single-module emission if bitcode sharding cannot run.
	}
	buf, kind, err := emitObjectToMemoryBuffer(ctx.buildConf, ctx.prog, pkg.Module())
	if err != nil {
		return "", nil, err
	}
	name := filepath.Base(exportFile) + ".o"
	if ctx.shouldPrintCommands(false) {
		fmt.Fprintf(os.Stderr, "# compiling archive member %s for pkg: %s\n", name, pkgPath)
		fmt.Fprintf(os.Stderr, "# using %s\n", kind)
	}
	return "", []packageArchiveBuffer{{name: name, buffer: buf}}, nil
}

func parallelCodegenShardCount(ctx *context, pkg llvmgen.Package) int {
	if ctx == nil || ctx.buildConf == nil || pkg == nil {
		return 1
	}
	p := ctx.buildConf.parallelism()
	if p <= 1 || ctx.buildConf.ltoEnabled() || ctx.buildConf.Goarch == "wasm" ||
		ctx.buildConf.BuildMode != BuildModeExe || ctx.buildConf.CheckLLFiles || ctx.buildConf.GenLL ||
		pkg.HasAliases() {
		return 1
	}
	mod := pkg.Module()
	if mod.IsNil() {
		return 1
	}
	definedFuncs := 0
	totalBBs := 0
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if fn.IsDeclaration() {
			continue
		}
		l := fn.Linkage()
		if l == gllvm.AvailableExternallyLinkage {
			continue
		}
		if l == gllvm.AppendingLinkage || l == gllvm.CommonLinkage {
			return 1
		}
		definedFuncs++
		totalBBs += fn.BasicBlocksCount()
	}
	if definedFuncs < parallelCodegenMinFuncs || totalBBs < parallelCodegenMinBBs {
		return 1
	}
	// Reserve extra worker slots only when the package scheduler isn't already
	// saturating the configured parallelism budget.
	busy := int(activeParallelCodegenWorkers.Load())
	available := p - busy
	if available <= 1 {
		return 1
	}
	shards := min(parallelCodegenMaxCGUs, available)
	if definedFuncs/shards < 32 {
		shards = max(1, definedFuncs/32)
	}
	if totalBBs/shards < 64 {
		shards = max(1, totalBBs/64)
	}
	return shards
}

func emitPackageObjectsParallel(ctx *context, pkgPath, exportFile string, pkg llvmgen.Package, shards int) ([]packageArchiveBuffer, error) {
	extra := int32(shards - 1)
	activeParallelCodegenWorkers.Add(extra)
	defer activeParallelCodegenWorkers.Add(-extra)

	mod := pkg.Module()
	tmpFile, err := os.CreateTemp("", "llgo-cgu-*.bc")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)
	if err := gllvm.WriteBitcodeToFile(mod, tmpFile); err != nil {
		tmpFile.Close()
		return nil, err
	}
	if err := tmpFile.Close(); err != nil {
		return nil, err
	}

	// Build a deterministic balanced assignment of defined function indices to shards.
	type funcWeight struct {
		idx int
		bbs int
	}
	var weights []funcWeight
	idx := 0
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if !fn.IsDeclaration() && fn.Linkage() != gllvm.AvailableExternallyLinkage {
			weights = append(weights, funcWeight{idx: idx, bbs: max(1, fn.BasicBlocksCount())})
		}
		idx++
	}
	sort.Slice(weights, func(i, j int) bool {
		if weights[i].bbs != weights[j].bbs {
			return weights[i].bbs > weights[j].bbs
		}
		return weights[i].idx < weights[j].idx
	})
	assign := make([]int, idx)
	for i := range assign {
		assign[i] = -1
	}
	loads := make([]int, shards)
	for _, w := range weights {
		best := 0
		for s := 1; s < shards; s++ {
			if loads[s] < loads[best] {
				best = s
			}
		}
		assign[w.idx] = best
		loads[best] += w.bbs
	}

	prefix := "__llgo_cgu_" + digestBytes([]byte(pkgPath + "\x00" + exportFile))[:12] + "_"
	target := *ctx.prog.Target()
	baseName := filepath.Base(exportFile)

	bufs := make([]gllvm.MemoryBuffer, shards)
	errs := make([]error, shards)
	var wg sync.WaitGroup
	for s := range shards {
		wg.Add(1)
		go func(shard int) {
			defer wg.Done()
			bufs[shard], errs[shard] = emitCGUShard(tmpPath, target, prefix, shard, assign)
		}(s)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			for _, b := range bufs {
				if b.C != nil {
					b.Dispose()
				}
			}
			return nil, err
		}
	}
	out := make([]packageArchiveBuffer, shards)
	for s := range shards {
		out[s] = packageArchiveBuffer{
			name:   fmt.Sprintf("%s.%d.o", baseName, s),
			buffer: bufs[s],
		}
	}
	return out, nil
}

func emitCGUShard(bcPath string, target llvmgen.Target, prefix string, shard int, assign []int) (gllvm.MemoryBuffer, error) {
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	mod, err := lctx.ParseBitcodeFile(bcPath)
	if err != nil {
		return gllvm.MemoryBuffer{}, err
	}
	defer mod.Dispose()

	prepareCGUShardModule(mod, prefix, shard, assign)

	tm := target.NewTargetMachine()
	defer tm.Dispose()
	return tm.EmitToMemoryBuffer(mod, gllvm.ObjectFile)
}

func prepareCGUShardModule(mod gllvm.Module, prefix string, shard int, assign []int) {
	// Promote private/internal definitions deterministically across every shard
	// so cross-shard references link cleanly without exporting to dyld.
	gIdx := 0
	var eraseGlobals []gllvm.Value
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		name := g.Name()
		if isLLVMReservedGlobal(name) {
			if shard > 0 {
				eraseGlobals = append(eraseGlobals, g)
			}
			continue
		}
		if g.Initializer().IsNil() {
			continue
		}
		l := g.Linkage()
		if l == gllvm.PrivateLinkage || l == gllvm.InternalLinkage {
			g.SetName(fmt.Sprintf("%sg%d", prefix, gIdx))
			g.SetLinkage(gllvm.ExternalLinkage)
			g.SetVisibility(gllvm.HiddenVisibility)
			g.SetUnnamedAddr(false)
		}
		gIdx++
		if shard > 0 {
			g.SetInitializer(gllvm.Value{})
			g.SetComdat(gllvm.Comdat{})
			g.SetSection("")
			g.SetLinkage(gllvm.ExternalLinkage)
		}
	}
	for _, g := range eraseGlobals {
		g.EraseFromParentAsGlobal()
	}
	if shard > 0 {
		mod.SetInlineAsm("")
	}

	fIdx := 0
	privIdx := 0
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		owner := -1
		if fIdx < len(assign) {
			owner = assign[fIdx]
		}
		fIdx++
		if fn.IsDeclaration() {
			continue
		}
		l := fn.Linkage()
		if l == gllvm.AvailableExternallyLinkage {
			stripLLVMFunctionBody(fn)
			continue
		}
		if (l == gllvm.PrivateLinkage || l == gllvm.InternalLinkage) && !strings.HasPrefix(fn.Name(), "llvm.") {
			fn.SetName(fmt.Sprintf("%sf%d", prefix, privIdx))
			fn.SetLinkage(gllvm.ExternalLinkage)
			fn.SetVisibility(gllvm.HiddenVisibility)
			fn.SetUnnamedAddr(false)
			privIdx++
		}
		if owner != shard {
			stripLLVMFunctionBody(fn)
		}
	}
}

func isLLVMReservedGlobal(name string) bool {
	return strings.HasPrefix(name, "llvm.")
}

func stripLLVMFunctionBody(fn gllvm.Value) {
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = gllvm.NextBasicBlock(bb) {
		for ins := bb.FirstInstruction(); !ins.IsNil(); ins = gllvm.NextInstruction(ins) {
			if ins.Type().TypeKind() != gllvm.VoidTypeKind {
				ins.ReplaceAllUsesWith(gllvm.Undef(ins.Type()))
			}
		}
	}
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = gllvm.NextBasicBlock(bb) {
		for ins := bb.FirstInstruction(); !ins.IsNil(); {
			next := gllvm.NextInstruction(ins)
			ins.EraseFromParentAsInstruction()
			ins = next
		}
	}
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); {
		next := gllvm.NextBasicBlock(bb)
		bb.EraseFromParent()
		bb = next
	}
	fn.SetPersonality(gllvm.Value{})
	fn.SetComdat(gllvm.Comdat{})
	fn.SetSubprogram(gllvm.Metadata{})
	fn.SetSection("")
	fn.SetGC("")
	fn.SetLinkage(gllvm.ExternalLinkage)
}
