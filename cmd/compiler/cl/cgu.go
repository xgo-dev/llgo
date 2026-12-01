// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package cl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/genmethod"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
	"github.com/xgo-dev/llvm"
)

const (
	// CGUAnchorPrefix identifies the per-package hidden archive anchor symbol
	// defined in shard 0 and referenced by shards 1..K-1.
	CGUAnchorPrefix = "__llgo_cgu_anchor_"

	cguDefaultMinFuncs          = 48
	cguDefaultMinInstrs         = 2500
	cguDefaultMinFuncsPerShard  = 16
	cguDefaultMinInstrsPerShard = 1000
)

// CGUConfig controls SSA-level codegen unit partitioning thresholds.
type CGUConfig struct {
	MaxShards         int
	MinFuncs          int
	MinInstrs         int
	MinFuncsPerShard  int
	MinInstrsPerShard int
}

// CGUPlan partitions a package's SSA functions into ShardCount disjoint shards
// before LLVM IR lowering. It is immutable once built and safe for concurrent
// read-only use across shard workers.
type CGUPlan struct {
	ShardCount int
	AnchorSym  string
	TotalFuncs int
	TotalInstr int
	owners     map[*ssa.Function]int
}

// CGUShard selects one shard of a CGUPlan for a single cl compilation pass.
type CGUShard struct {
	Plan  *CGUPlan
	Index int
}

// CGUAnchorSymbol returns a deterministic, package-unique archive anchor symbol.
func CGUAnchorSymbol(pkgPath string) string {
	sum := sha256.Sum256([]byte(pkgPath))
	return CGUAnchorPrefix + hex.EncodeToString(sum[:6])
}

// OwnerOf returns the shard index that owns fn (walking nested closures to
// their enclosing root function). Returns (0, false) if fn is not owned by the
// plan (e.g., an on-demand LinkOnce generic or synthetic wrapper).
func (p *CGUPlan) OwnerOf(fn *ssa.Function) (int, bool) {
	if p == nil || fn == nil {
		return 0, false
	}
	root := rootEnclosingFunc(fn)
	owner, ok := p.owners[root]
	return owner, ok
}

// HasFunc reports whether fn (or its enclosing root function) is assigned to a
// shard in this plan.
func (p *CGUPlan) HasFunc(fn *ssa.Function) bool {
	_, ok := p.OwnerOf(fn)
	return ok
}

func rootEnclosingFunc(fn *ssa.Function) *ssa.Function {
	for fn != nil && fn.Parent() != nil {
		fn = fn.Parent()
	}
	return fn
}

// PlanCGUShards partitions pkg's functions into up to maxShards codegen units
// using hybrid file-clustered + SSA-instruction balanced packing. Returns nil
// if the package is below the sharding threshold or cannot form >= 2 shards.
func PlanCGUShards(pkg *ssa.Package, fset *token.FileSet, maxShards int) *CGUPlan {
	return PlanCGUShardsWithConfig(pkg, fset, CGUConfig{
		MaxShards:         maxShards,
		MinFuncs:          cguDefaultMinFuncs,
		MinInstrs:         cguDefaultMinInstrs,
		MinFuncsPerShard:  cguDefaultMinFuncsPerShard,
		MinInstrsPerShard: cguDefaultMinInstrsPerShard,
	})
}

type cguFuncEntry struct {
	fn      *ssa.Function
	key     string
	file    string
	cost    int
	pinZero bool
}

type cguPackItem struct {
	key   string
	cost  int
	funcs []*ssa.Function
}

// PlanCGUShardsWithConfig builds a CGUPlan using explicit threshold overrides.
func PlanCGUShardsWithConfig(pkg *ssa.Package, fset *token.FileSet, cfg CGUConfig) *CGUPlan {
	if pkg == nil || pkg.Pkg == nil || cfg.MaxShards <= 1 {
		return nil
	}
	entries := collectCGUFuncEntries(pkg, fset)
	totalFuncs := len(entries)
	totalInstr := 0
	for _, e := range entries {
		totalInstr += e.cost
	}
	if totalFuncs < cfg.MinFuncs || totalInstr < cfg.MinInstrs {
		return nil
	}
	shards := cfg.MaxShards
	if cfg.MinFuncsPerShard > 0 {
		shards = min(shards, totalFuncs/cfg.MinFuncsPerShard)
	}
	if cfg.MinInstrsPerShard > 0 {
		shards = min(shards, totalInstr/cfg.MinInstrsPerShard)
	}
	if shards <= 1 {
		return nil
	}

	owners := make(map[*ssa.Function]int, len(entries))
	shardLoads := make([]int, shards)
	shardCounts := make([]int, shards)

	movable := make([]cguFuncEntry, 0, len(entries))
	movableCost := 0
	for _, e := range entries {
		if e.pinZero {
			owners[e.fn] = 0
			shardLoads[0] += e.cost
			shardCounts[0]++
			continue
		}
		movable = append(movable, e)
		movableCost += e.cost
	}
	if len(movable) < 2 {
		return nil
	}

	// Group movable functions by source file to preserve intra-file inlining
	// and string/constant sharing under -Os.
	fileOrder := make([]string, 0)
	byFile := make(map[string][]cguFuncEntry)
	for _, e := range movable {
		if _, exists := byFile[e.file]; !exists {
			fileOrder = append(fileOrder, e.file)
		}
		byFile[e.file] = append(byFile[e.file], e)
	}
	sort.Strings(fileOrder)

	items := make([]cguPackItem, 0, len(fileOrder))
	for _, file := range fileOrder {
		group := byFile[file]
		fileCost := 0
		for _, e := range group {
			fileCost += e.cost
		}
		// Split a single huge file (>50% of movable instructions, or any
		// oversized file when there are fewer files than target shards) at
		// function granularity so single-file packages still parallelize.
		splitFile := len(group) > 1 && (fileCost*2 > movableCost || (len(fileOrder) < shards && fileCost*shards > movableCost))
		if splitFile {
			for _, e := range group {
				items = append(items, cguPackItem{
					key:   e.key,
					cost:  e.cost,
					funcs: []*ssa.Function{e.fn},
				})
			}
		} else {
			fns := make([]*ssa.Function, len(group))
			for i, e := range group {
				fns[i] = e.fn
			}
			items = append(items, cguPackItem{
				key:   file,
				cost:  fileCost,
				funcs: fns,
			})
		}
	}

	// Longest-Processing-Time (LPT) greedy packing onto the lightest shard.
	sort.Slice(items, func(i, j int) bool {
		if items[i].cost != items[j].cost {
			return items[i].cost > items[j].cost
		}
		return items[i].key < items[j].key
	})
	for _, item := range items {
		best := 0
		for s := 1; s < shards; s++ {
			if shardLoads[s] < shardLoads[best] {
				best = s
			}
		}
		for _, fn := range item.funcs {
			owners[fn] = best
		}
		shardLoads[best] += item.cost
		shardCounts[best] += len(item.funcs)
	}

	// Compact any empty shards while keeping shard 0 fixed at index 0.
	remap := make([]int, shards)
	nextShard := 1
	remap[0] = 0
	for s := 1; s < shards; s++ {
		if shardCounts[s] == 0 {
			remap[s] = -1
			continue
		}
		remap[s] = nextShard
		nextShard++
	}
	if nextShard <= 1 {
		return nil
	}
	if nextShard != shards {
		for fn, s := range owners {
			owners[fn] = remap[s]
		}
	}

	return &CGUPlan{
		ShardCount: nextShard,
		AnchorSym:  CGUAnchorSymbol(llvmgen.PathOf(pkg.Pkg)),
		TotalFuncs: totalFuncs,
		TotalInstr: totalInstr,
		owners:     owners,
	}
}

func collectCGUFuncEntries(pkg *ssa.Package, fset *token.FileSet) []cguFuncEntry {
	type namedMember struct {
		name string
		val  ssa.Member
	}
	members := make([]namedMember, 0, len(pkg.Members))
	for name, val := range pkg.Members {
		members = append(members, namedMember{name: name, val: val})
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].name < members[j].name
	})

	seen := make(map[*ssa.Function]struct{})
	entries := make([]cguFuncEntry, 0, len(members))

	addFunc := func(fn *ssa.Function, fallbackPos token.Pos, pinZero bool) {
		if fn == nil || len(fn.Blocks) == 0 {
			return
		}
		if _, dup := seen[fn]; dup {
			return
		}
		if hasGenericInstantiation(fn) {
			return
		}
		seen[fn] = struct{}{}
		pos := fn.Pos()
		if !pos.IsValid() {
			pos = fallbackPos
		}
		file := ""
		if fset != nil && pos.IsValid() {
			if tf := fset.File(pos); tf != nil {
				file = tf.Name()
			}
		}
		entries = append(entries, cguFuncEntry{
			fn:      fn,
			key:     fn.String(),
			file:    file,
			cost:    cguFuncCost(fn),
			pinZero: pinZero,
		})
	}

	for _, m := range members {
		switch member := m.val.(type) {
		case *ssa.Function:
			if strings.HasSuffix(member.Name(), "_trampoline") {
				continue
			}
			if member.TypeParams() != nil || member.TypeArgs() != nil {
				continue
			}
			isInit := member.Name() == "init" && member.Signature.Recv() == nil
			pinZero := isInit || strings.HasPrefix(member.Name(), "init#")
			addFunc(member, token.NoPos, pinZero)
			if isInit {
				// Pin init#1, init#2, ... called directly from the synthetic init.
				for _, blk := range member.Blocks {
					for _, instr := range blk.Instrs {
						call, ok := instr.(*ssa.Call)
						if !ok {
							continue
						}
						callee, ok := call.Call.Value.(*ssa.Function)
						if ok && callee.Pkg == pkg && strings.HasPrefix(callee.Name(), "init#") {
							addFunc(callee, token.NoPos, true)
						}
					}
				}
			}
		case *ssa.Type:
			tn := member.Object().(*types.TypeName)
			if tn.IsAlias() {
				continue
			}
			typ := tn.Type()
			for _, recvType := range [...]types.Type{typ, types.NewPointer(typ)} {
				mthds := pkg.Prog.MethodSets.MethodSet(recvType)
				for i, n := 0, mthds.Len(); i < n; i++ {
					mthd := mthds.At(i)
					if genmethod.SupportsGenericMethods && genmethod.IsGenericMethod(mthd.Type()) {
						continue
					}
					ssaMthd := pkg.Prog.MethodValue(mthd)
					if ssaMthd == nil || len(ssaMthd.Blocks) == 0 {
						continue
					}
					if ssaMthd.Pkg != nil && ssaMthd.Pkg != pkg {
						continue
					}
					addFunc(ssaMthd, tn.Pos(), false)
				}
			}
		}
	}
	return entries
}

func cguFuncCost(fn *ssa.Function) int {
	cost := 1
	for _, blk := range fn.Blocks {
		cost += len(blk.Instrs)
	}
	for _, af := range fn.AnonFuncs {
		cost += cguFuncCost(af)
	}
	return cost
}

// cguDefinesGlobals reports whether this compilation pass owns package-level
// globals, static initializers, and init functions.
func (p *context) cguDefinesGlobals() bool {
	return p.options.CGUShard == nil || p.options.CGUShard.Index == 0
}

// cguOwnsFunc reports whether this compilation pass should emit the body of f
// (as opposed to an external prototype declaration).
func (p *context) cguOwnsFunc(f *ssa.Function) bool {
	shard := p.options.CGUShard
	if shard == nil || shard.Plan == nil || f == nil {
		return true
	}
	if p.inlineImports[f] != 0 {
		return true
	}
	if owner, ok := shard.Plan.OwnerOf(f); ok {
		return owner == shard.Index
	}
	if p.needsLinkOnce(f) {
		return true
	}
	// Any remaining package-owned function not in the plan (such as a synthetic
	// init helper) defaults to shard 0.
	return shard.Index == 0
}

// isCGULocalSynthetic reports whether f is a package-local synthetic wrapper
// (such as a bound method closure, method value thunk, or anonymous struct
// promoted method) synthesized lazily inside function bodies when sharding.
// Such wrappers use LinkOnce linkage so multiple shards can emit them safely
// without duplicate symbols.
func (p *context) isCGULocalSynthetic(f *ssa.Function) bool {
	if p.options.CGUShard == nil || p.options.CGUShard.Plan == nil || f == nil || f.Pkg != nil {
		return false
	}
	if p.options.CGUShard.Plan.HasFunc(f) {
		return false
	}
	if recv := f.Signature.Recv(); recv != nil {
		if named := recvNamedOk(recv.Type()); named != nil && !hasTypeArgs(named) {
			if obj := named.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg() != p.goTyps && obj.Parent() == obj.Pkg().Scope() {
				return false
			}
		}
	}
	return true
}

// emitCGUArchiveAnchor defines a 1-byte hidden anchor symbol in shard 0 and
// emits a retained reference to it in shards 1..K-1. Whenever a linker extracts
// any shard s >= 1 from a package archive (.a), the undefined reference pulls
// shard 0 (which holds package globals, init, and package-level state) into the
// link atomically across ELF, Mach-O, and COFF.
func emitCGUArchiveAnchor(pkg llvmgen.Package, shard *CGUShard) {
	if pkg == nil || shard == nil || shard.Plan == nil || shard.Plan.AnchorSym == "" {
		return
	}
	mod := pkg.Module()
	lc := mod.Context()
	i8 := lc.Int8Type()
	isWindows := pkg.Prog.Target().GOOS == "windows"

	anchor := mod.NamedGlobal(shard.Plan.AnchorSym)
	if anchor.IsNil() {
		anchor = llvm.AddGlobal(mod, i8, shard.Plan.AnchorSym)
	}
	anchor.SetLinkage(llvm.ExternalLinkage)
	if !isWindows {
		anchor.SetVisibility(llvm.HiddenVisibility)
	}
	if shard.Index == 0 {
		anchor.SetInitializer(llvm.ConstInt(i8, 0, false))
		anchor.SetGlobalConstant(true)
		anchor.SetAlignment(1)
		return
	}
	ptrTy := llvm.PointerType(i8, 0)
	refName := fmt.Sprintf("%sref_%d", CGUAnchorPrefix, shard.Index)
	ref := llvm.AddGlobal(mod, ptrTy, refName)
	ref.SetInitializer(anchor)
	ref.SetGlobalConstant(true)
	ref.SetLinkage(llvm.PrivateLinkage)
	appendLLVMUsed(mod, ref)
}

func appendLLVMUsed(mod llvm.Module, val llvm.Value) {
	lc := mod.Context()
	ptrTy := llvm.PointerType(lc.Int8Type(), 0)
	castVal := llvm.ConstBitCast(val, ptrTy)
	var elems []llvm.Value
	if existing := mod.NamedGlobal("llvm.used"); !existing.IsNil() {
		if init := existing.Initializer(); !init.IsNil() && !init.IsAConstantArray().IsNil() {
			n := init.OperandsCount()
			elems = make([]llvm.Value, 0, n+1)
			for i := range n {
				elems = append(elems, init.Operand(i))
			}
		}
		existing.EraseFromParentAsGlobal()
	}
	elems = append(elems, castVal)
	arr := llvm.ConstArray(ptrTy, elems)
	used := llvm.AddGlobal(mod, arr.Type(), "llvm.used")
	used.SetInitializer(arr)
	used.SetLinkage(llvm.AppendingLinkage)
	used.SetSection("llvm.metadata")
}
