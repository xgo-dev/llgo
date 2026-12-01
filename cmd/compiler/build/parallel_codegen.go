// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	gllvm "github.com/xgo-dev/llvm"
)

const (
	parallelCodegenMinFuncs    = 128
	parallelCodegenMinBBs      = 256
	parallelCodegenMaxCGUs     = 6
	parallelCodegenMaxUseDepth = 32
)

type cguGlobalAction uint8

const (
	cguGlobalKeepShard0 cguGlobalAction = iota // non-private defined global: defined in shard 0, extern decl in 1..K-1
	cguGlobalLocal                             // private/internal defined global used by <= 1 shard: stays private in ownerShard, erased elsewhere
	cguGlobalPromote                           // private/internal defined global used across shards: promoted to hidden external in shard 0
)

type cguGlobalPlan struct {
	action     cguGlobalAction
	ownerShard int
	promoteID  int
}

type cguFuncPlan struct {
	ownerShard int
	promote    bool
	eraseOther bool
	promoteID  int
}

type cguPlan struct {
	shards  int
	globals []cguGlobalPlan // indexed by defined non-llvm.* global order
	funcs   []cguFuncPlan   // indexed by module function order
}

func countNativeObjectBuffers(bufs []packageArchiveBuffer) int {
	n := 0
	for _, b := range bufs {
		if b.name != packagePCLNMember {
			n++
		}
	}
	return n
}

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
// large non-LTO native modules when the build scheduler has idle parallelism
// slots, it splits post-optimization IR into balanced codegen units and runs
// LLVM machine codegen concurrently across isolated LLVM contexts.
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
	if bufs, ok := tryExportPackageObjectsParallel(ctx, pkgPath, exportFile, pkg); ok {
		return "", bufs, nil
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

func tryExportPackageObjectsParallel(ctx *context, pkgPath, exportFile string, pkg llvmgen.Package) ([]packageArchiveBuffer, bool) {
	maxShards := parallelCodegenMaxShards(ctx, pkg)
	if maxShards <= 1 || ctx.codegenBudget == nil {
		return nil, false
	}
	extra := acquireCGUExtraSlots(ctx.codegenBudget, maxShards-1)
	if extra <= 0 {
		return nil, false
	}
	defer releaseCGUExtraSlots(ctx.codegenBudget, extra)
	bufs, err := emitPackageObjectsParallel(ctx, pkgPath, exportFile, pkg, 1+extra)
	if err != nil {
		// Fall back cleanly to single-module emission if bitcode sharding cannot run.
		return nil, false
	}
	return bufs, true
}

func acquireCGUExtraSlots(budget chan struct{}, maxExtra int) int {
	if budget == nil || maxExtra <= 0 {
		return 0
	}
	acquired := 0
	for acquired < maxExtra {
		select {
		case budget <- struct{}{}:
			acquired++
		default:
			return acquired
		}
	}
	return acquired
}

func releaseCGUExtraSlots(budget chan struct{}, count int) {
	for range count {
		<-budget
	}
}

func parallelCodegenMaxShards(ctx *context, pkg llvmgen.Package) int {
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
	if mod.IsNil() || moduleHasGlobalIndirectSymbol(mod) || moduleHasMultiMemberComdat(mod) || moduleHasEscapingBlockAddress(mod) {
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
	shards := min(parallelCodegenMaxCGUs, p)
	if definedFuncs/shards < 32 {
		shards = max(1, definedFuncs/32)
	}
	if totalBBs/shards < 64 {
		shards = max(1, totalBBs/64)
	}
	return shards
}

// moduleHasGlobalIndirectSymbol reports whether any global variable or function
// in mod is referenced by a GlobalIndirectSymbol (GlobalAlias or GlobalIFunc,
// directly or through a constant expression). Splitting such modules can leave
// an alias or IFunc resolver as a declaration in another shard, causing LLVM
// verification or linker failures.
func moduleHasGlobalIndirectSymbol(mod gllvm.Module) bool {
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if valueHasGlobalIndirectSymbolUse(g, 0) {
			return true
		}
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if valueHasGlobalIndirectSymbolUse(fn, 0) {
			return true
		}
	}
	return false
}

func valueHasGlobalIndirectSymbolUse(v gllvm.Value, depth int) bool {
	if depth > parallelCodegenMaxUseDepth {
		return true
	}
	for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
		user := u.User()
		if user.IsNil() {
			continue
		}
		// Any GlobalValue that is neither a GlobalVariable nor a Function is
		// a GlobalIndirectSymbol (GlobalAlias or GlobalIFunc).
		if !user.IsAGlobalValue().IsNil() && user.IsAGlobalVariable().IsNil() && user.IsAFunction().IsNil() {
			return true
		}
		if !user.IsAConstant().IsNil() && user.IsAGlobalValue().IsNil() {
			if valueHasGlobalIndirectSymbolUse(user, depth+1) {
				return true
			}
		}
	}
	return false
}

// moduleHasMultiMemberComdat reports whether two or more defined globals or
// functions in mod share the same COMDAT group. Splitting a multi-member COMDAT
// group across shards lets ELF linkers discard one shard's group and drop
// symbols defined only in that shard.
func moduleHasMultiMemberComdat(mod gllvm.Module) bool {
	comdatCounts := make(map[gllvm.Comdat]int)
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if g.Initializer().IsNil() || isLLVMReservedGlobal(g.Name()) {
			continue
		}
		if c := g.Comdat(); c.C != nil {
			comdatCounts[c]++
			if comdatCounts[c] > 1 {
				return true
			}
		}
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.Linkage() == gllvm.AvailableExternallyLinkage {
			continue
		}
		if c := fn.Comdat(); c.C != nil {
			comdatCounts[c]++
			if comdatCounts[c] > 1 {
				return true
			}
		}
	}
	return false
}

// moduleHasEscapingBlockAddress reports whether any blockaddress(@fn, %bb)
// constant in mod is referenced outside fn itself (for example in a global jump
// table initializer or another function). In LLVM 22, BlockAddress holds a
// single BasicBlock operand and lives in the BasicBlock's use-list rather than
// the Function's use-list. Stripping fn's basic blocks in a CGU shard that does
// not own fn replaces such blockaddress entries with inttoptr (i32 1 to ptr),
// silently corrupting runtime dispatch even though LLVMVerifyModule and linking
// still succeed. Intra-function blockaddress uses (such as LLGo's defer
// indirectbr inside fn) remain safe because fn's body and uses are kept or
// stripped together.
func moduleHasEscapingBlockAddress(mod gllvm.Module) bool {
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if fn.IsDeclaration() {
			continue
		}
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = gllvm.NextBasicBlock(bb) {
			for u := bb.AsValue().FirstUse(); !u.IsNil(); u = u.NextUse() {
				user := u.User()
				if user.IsNil() || user.IsAConstant().IsNil() {
					continue
				}
				if blockAddressEscapesFunction(user, fn, 0) {
					return true
				}
			}
		}
	}
	return false
}

func blockAddressEscapesFunction(v gllvm.Value, ownerFn gllvm.Value, depth int) bool {
	if depth > parallelCodegenMaxUseDepth {
		return true
	}
	for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
		user := u.User()
		if user.IsNil() {
			continue
		}
		if !user.IsAInstruction().IsNil() {
			if user.InstructionParent().Parent() != ownerFn {
				return true
			}
			continue
		}
		if !user.IsAConstant().IsNil() && user.IsAGlobalValue().IsNil() {
			if blockAddressEscapesFunction(user, ownerFn, depth+1) {
				return true
			}
			continue
		}
		// GlobalVariable (e.g. jump table), GlobalAlias, Function, or unknown user.
		return true
	}
	return false
}

func writeBitcodeFile(mod gllvm.Module, path string) error {
	buf := gllvm.WriteBitcodeToMemoryBuffer(mod)
	defer buf.Dispose()
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func emitPackageObjectsParallel(ctx *context, pkgPath, exportFile string, pkg llvmgen.Package, shards int) ([]packageArchiveBuffer, error) {
	mod := pkg.Module()
	plan := planCGUShards(mod, shards)

	tmpFile, err := os.CreateTemp("", "llgo-cgu-*.bc")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return nil, err
	}
	defer os.Remove(tmpPath)
	if err := writeBitcodeFile(mod, tmpPath); err != nil {
		return nil, err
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
			bufs[shard], errs[shard] = emitCGUShard(tmpPath, target, prefix, shard, plan)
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

func planCGUShards(mod gllvm.Module, shards int) cguPlan {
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
	return planCGUShardsWithAssign(mod, shards, assign)
}

func planCGUShardsWithAssign(mod gllvm.Module, shards int, assign []int) cguPlan {
	allShardsMask := uint64((1 << uint(shards)) - 1)
	fnShard := make(map[gllvm.Value]int)
	var funcs []gllvm.Value
	fIdx := 0
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		funcs = append(funcs, fn)
		if fIdx < len(assign) && assign[fIdx] >= 0 {
			fnShard[fn] = assign[fIdx]
		}
		fIdx++
	}

	var defGlobals []gllvm.Value
	var privGlobals []gllvm.Value
	privIdxOf := make(map[gllvm.Value]int)
	privToDefIdx := make([]int, 0)
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if isLLVMReservedGlobal(g.Name()) || g.Initializer().IsNil() {
			continue
		}
		defIdx := len(defGlobals)
		defGlobals = append(defGlobals, g)
		l := g.Linkage()
		if l == gllvm.PrivateLinkage || l == gllvm.InternalLinkage {
			privIdxOf[g] = len(privGlobals)
			privGlobals = append(privGlobals, g)
			privToDefIdx = append(privToDefIdx, defIdx)
		}
	}

	// Collect direct shard uses and private-global user edges for each private global.
	directMask := make([]uint64, len(privGlobals))
	privUsers := make([][]int, len(privGlobals))
	var collectPrivateGlobalUses func(v gllvm.Value, target int, depth int)
	collectPrivateGlobalUses = func(v gllvm.Value, target int, depth int) {
		if depth > parallelCodegenMaxUseDepth {
			directMask[target] |= allShardsMask
			return
		}
		for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
			user := u.User()
			if user.IsNil() {
				continue
			}
			switch {
			case !user.IsAInstruction().IsNil():
				parentFn := user.InstructionParent().Parent()
				if s, ok := fnShard[parentFn]; ok {
					directMask[target] |= 1 << uint(s)
				} else if parentFn.IsNil() || parentFn.Linkage() != gllvm.AvailableExternallyLinkage {
					directMask[target] |= allShardsMask
				}
			case !user.IsAFunction().IsNil():
				if s, ok := fnShard[user]; ok {
					directMask[target] |= 1 << uint(s)
				} else if user.Linkage() != gllvm.AvailableExternallyLinkage {
					directMask[target] |= allShardsMask
				}
			case !user.IsAGlobalVariable().IsNil():
				if j, ok := privIdxOf[user]; ok {
					privUsers[target] = append(privUsers[target], j)
				} else {
					// Non-private and llvm.* globals keep their initializers in shard 0.
					directMask[target] |= 1 << 0
				}
			case !user.IsAConstant().IsNil() && user.IsAGlobalValue().IsNil():
				collectPrivateGlobalUses(user, target, depth+1)
			default:
				directMask[target] |= allShardsMask
			}
		}
	}
	for i, g := range privGlobals {
		collectPrivateGlobalUses(g, i, 0)
	}

	// Monotone fixed-point propagation over private-global reference chains.
	// A private global owned by a single shard s keeps its initializer only in s;
	// a cross-shard promoted or dead private global keeps its initializer in shard 0.
	mask := make([]uint64, len(privGlobals))
	copy(mask, directMask)
	for {
		changed := false
		for i := range privGlobals {
			next := mask[i]
			for _, j := range privUsers[i] {
				mj := mask[j]
				switch bits.OnesCount64(mj) {
				case 0:
					// Not yet reached by any active shard.
				case 1:
					next |= mj
				default:
					next |= 1 << 0
				}
			}
			if next != mask[i] {
				mask[i] = next
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	// Dead private globals (mask == 0) retain their initializers in shard 0, so
	// propagate shard 0 to any private global referenced by them.
	for {
		changed := false
		for i := range privGlobals {
			next := mask[i]
			for _, j := range privUsers[i] {
				mj := mask[j]
				if bits.OnesCount64(mj) == 1 {
					next |= mj
				} else {
					next |= 1 << 0
				}
			}
			if next != mask[i] {
				mask[i] = next
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	globalPlans := make([]cguGlobalPlan, len(defGlobals))
	for i := range globalPlans {
		globalPlans[i] = cguGlobalPlan{action: cguGlobalKeepShard0, ownerShard: 0}
	}
	globalOwner := make(map[gllvm.Value]int, len(privGlobals))
	promoteGID := 0
	for i, g := range privGlobals {
		defIdx := privToDefIdx[i]
		m := mask[i]
		switch bits.OnesCount64(m) {
		case 0:
			globalPlans[defIdx] = cguGlobalPlan{action: cguGlobalLocal, ownerShard: 0}
			globalOwner[g] = 0
		case 1:
			owner := bits.TrailingZeros64(m)
			globalPlans[defIdx] = cguGlobalPlan{action: cguGlobalLocal, ownerShard: owner}
			globalOwner[g] = owner
		default:
			globalPlans[defIdx] = cguGlobalPlan{action: cguGlobalPromote, ownerShard: 0, promoteID: promoteGID}
			globalOwner[g] = 0
			promoteGID++
		}
	}

	var collectFuncUses func(v gllvm.Value, depth int) uint64
	collectFuncUses = func(v gllvm.Value, depth int) uint64 {
		if depth > parallelCodegenMaxUseDepth {
			return allShardsMask
		}
		var m uint64
		for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
			user := u.User()
			if user.IsNil() {
				continue
			}
			switch {
			case !user.IsAInstruction().IsNil():
				parentFn := user.InstructionParent().Parent()
				if s, ok := fnShard[parentFn]; ok {
					m |= 1 << uint(s)
				} else if parentFn.IsNil() || parentFn.Linkage() != gllvm.AvailableExternallyLinkage {
					m |= allShardsMask
				}
			case !user.IsAFunction().IsNil():
				if s, ok := fnShard[user]; ok {
					m |= 1 << uint(s)
				} else if user.Linkage() != gllvm.AvailableExternallyLinkage {
					m |= allShardsMask
				}
			case !user.IsAGlobalVariable().IsNil():
				if owner, ok := globalOwner[user]; ok {
					m |= 1 << uint(owner)
				} else {
					m |= 1 << 0
				}
			case !user.IsAConstant().IsNil() && user.IsAGlobalValue().IsNil():
				m |= collectFuncUses(user, depth+1)
			default:
				m |= allShardsMask
			}
		}
		return m
	}

	funcPlans := make([]cguFuncPlan, len(funcs))
	promoteFID := 0
	for i, fn := range funcs {
		owner := -1
		if i < len(assign) {
			owner = assign[i]
		}
		fp := cguFuncPlan{ownerShard: owner}
		if owner >= 0 && !fn.IsDeclaration() {
			l := fn.Linkage()
			if (l == gllvm.PrivateLinkage || l == gllvm.InternalLinkage) && !strings.HasPrefix(fn.Name(), "llvm.") {
				m := collectFuncUses(fn, 0)
				if m&^(1<<uint(owner)) != 0 {
					fp.promote = true
					fp.promoteID = promoteFID
					promoteFID++
				} else {
					fp.eraseOther = true
				}
			}
		}
		funcPlans[i] = fp
	}

	return cguPlan{
		shards:  shards,
		globals: globalPlans,
		funcs:   funcPlans,
	}
}

func emitCGUShard(bcPath string, target llvmgen.Target, prefix string, shard int, plan cguPlan) (gllvm.MemoryBuffer, error) {
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	mod, err := lctx.ParseBitcodeFile(bcPath)
	if err != nil {
		return gllvm.MemoryBuffer{}, err
	}
	defer mod.Dispose()

	if err := prepareCGUShardModule(mod, prefix, shard, plan); err != nil {
		return gllvm.MemoryBuffer{}, err
	}

	tm := target.NewTargetMachine()
	defer tm.Dispose()
	return tm.EmitToMemoryBuffer(mod, gllvm.ObjectFile)
}

func prepareCGUShardModule(mod gllvm.Module, prefix string, shard int, plan cguPlan) error {
	if shard > 0 {
		mod.SetInlineAsm("")
	}

	// Strip non-owned functions first so any references from stripped bodies are
	// dropped before erasing non-owned local globals/functions.
	fIdx := 0
	var eraseFuncs []gllvm.Value
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		var fp cguFuncPlan
		if fIdx < len(plan.funcs) {
			fp = plan.funcs[fIdx]
		} else {
			fp.ownerShard = -1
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
		if fp.promote {
			fn.SetName(fmt.Sprintf("%sf%d", prefix, fp.promoteID))
			fn.SetLinkage(gllvm.ExternalLinkage)
			fn.SetVisibility(gllvm.HiddenVisibility)
			fn.SetUnnamedAddr(false)
		}
		if fp.ownerShard != shard {
			stripLLVMFunctionBody(fn)
			if fp.eraseOther {
				eraseFuncs = append(eraseFuncs, fn)
			}
		}
	}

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
		var gp cguGlobalPlan
		if gIdx < len(plan.globals) {
			gp = plan.globals[gIdx]
		}
		gIdx++
		switch gp.action {
		case cguGlobalLocal:
			if shard != gp.ownerShard {
				eraseGlobals = append(eraseGlobals, g)
			}
		case cguGlobalPromote:
			g.SetName(fmt.Sprintf("%sg%d", prefix, gp.promoteID))
			g.SetLinkage(gllvm.ExternalLinkage)
			g.SetVisibility(gllvm.HiddenVisibility)
			g.SetUnnamedAddr(false)
			if shard > 0 {
				g.SetInitializer(gllvm.Value{})
				g.SetComdat(gllvm.Comdat{})
				g.SetSection("")
				g.SetLinkage(gllvm.ExternalLinkage)
			}
		default:
			if shard > 0 {
				g.SetInitializer(gllvm.Value{})
				g.SetComdat(gllvm.Comdat{})
				g.SetSection("")
				g.SetLinkage(gllvm.ExternalLinkage)
			}
		}
	}

	// Clear initializers on all globals slated for erasure first to break any
	// reference chains or cycles between erased private globals.
	for _, g := range eraseGlobals {
		g.SetInitializer(gllvm.Value{})
		g.SetComdat(gllvm.Comdat{})
		g.SetSection("")
	}
	for _, g := range eraseGlobals {
		if valueHasLiveModuleUse(g, 0) {
			return fmt.Errorf("cgu shard %d: unexpected live use of erased global %q", shard, g.Name())
		}
		if !g.FirstUse().IsNil() {
			g.ReplaceAllUsesWith(gllvm.Undef(g.Type()))
		}
		g.EraseFromParentAsGlobal()
	}
	for _, fn := range eraseFuncs {
		if valueHasLiveModuleUse(fn, 0) {
			return fmt.Errorf("cgu shard %d: unexpected live use of erased function %q", shard, fn.Name())
		}
		if !fn.FirstUse().IsNil() {
			fn.ReplaceAllUsesWith(gllvm.Undef(fn.Type()))
		}
		fn.EraseFromParentAsFunction()
	}
	return nil
}

func valueHasLiveModuleUse(v gllvm.Value, depth int) bool {
	if depth > parallelCodegenMaxUseDepth {
		return true
	}
	for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
		user := u.User()
		if user.IsNil() {
			continue
		}
		switch {
		case !user.IsAInstruction().IsNil():
			return true
		case !user.IsAFunction().IsNil():
			return true
		case !user.IsAGlobalAlias().IsNil():
			return true
		case !user.IsAGlobalVariable().IsNil():
			if !user.Initializer().IsNil() {
				return true
			}
		case !user.IsAConstant().IsNil() && user.IsAGlobalValue().IsNil():
			if valueHasLiveModuleUse(user, depth+1) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func isLLVMReservedGlobal(name string) bool {
	return strings.HasPrefix(name, "llvm.")
}

func stripLLVMFunctionBody(fn gllvm.Value) {
	if !fn.FirstBasicBlock().IsNil() {
		// Redirect intra-function block references to a temporary empty block
		// and erase each original BasicBlock directly (without erasing
		// instructions one-by-one). In LLVM 22, erasing instructions
		// individually moves attached DbgRecords into
		// LLVMContextImpl::TrailingDbgRecords, which ~BasicBlock() does not
		// clear; erasing populated BasicBlocks directly invokes
		// DbgMarker::eraseFromParent() on every instruction and leaks nothing.
		deadBB := fn.GlobalParent().Context().AddBasicBlock(fn, "")
		var oldBBs []gllvm.BasicBlock
		for bb := fn.FirstBasicBlock(); !bb.IsNil() && bb != deadBB; bb = gllvm.NextBasicBlock(bb) {
			oldBBs = append(oldBBs, bb)
			for ins := bb.FirstInstruction(); !ins.IsNil(); ins = gllvm.NextInstruction(ins) {
				if ins.Type().TypeKind() != gllvm.VoidTypeKind {
					ins.ReplaceAllUsesWith(gllvm.Undef(ins.Type()))
				}
			}
		}
		deadVal := deadBB.AsValue()
		for _, bb := range oldBBs {
			bb.AsValue().ReplaceAllUsesWith(deadVal)
		}
		for _, bb := range oldBBs {
			bb.EraseFromParent()
		}
		deadBB.EraseFromParent()
	}
	fn.SetPersonality(gllvm.Value{})
	fn.SetComdat(gllvm.Comdat{})
	fn.SetSubprogram(gllvm.Metadata{})
	fn.SetSection("")
	fn.SetGC("")
	fn.SetLinkage(gllvm.ExternalLinkage)
}
