// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.
// See LICENSE for details.

package build

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

func (p *llvmProfile) runPipeline(mod llvm.Module, tm llvm.TargetMachine, pipeline string) (int, error) {
	if !p.Generate {
		// LLVM opens an independent indexed reader per module and looks up the
		// module's functions by name and CFG hash. prepareLLVMProfile validates
		// all records once before the workers start.
		return mod.RunPassesWithPGO(pipeline, tm, llvm.PGOOptions{Action: llvm.PGOUse, ProfileFile: p.Path})
	}
	matched, err := mod.RunPassesWithPGO(pipeline, tm, llvm.PGOOptions{Action: llvm.PGOGenerate, AtomicCounters: true})
	if err == nil {
		localizeWeakProfileData(mod)
	}
	return matched, err
}

// Pre-inlining can give a linkonce Go instantiation different CFGs in different
// packages. Keep their counters and profile records together. Without a
// deduplicating COMDAT, coalescing a weak counter by name can bind two
// different CFG hashes to the same storage. Compiler-rt merges local records
// by both the function name and its hash.
func localizeWeakProfileData(mod llvm.Module) {
	for g := mod.FirstGlobal(); !g.IsNil(); g = llvm.NextGlobal(g) {
		switch g.Linkage() {
		case llvm.WeakAnyLinkage, llvm.WeakODRLinkage, llvm.LinkOnceAnyLinkage, llvm.LinkOnceODRLinkage, llvm.CommonLinkage, llvm.ExternalWeakLinkage:
		default:
			continue
		}
		if g.IsDeclaration() {
			continue
		}
		// LLVM uses the plain section name on ELF. Mach-O includes a
		// segment and may append section attributes such as live_support.
		section := strings.TrimPrefix(g.Section(), "__DATA,")
		section, _, _ = strings.Cut(section, ",")
		switch section {
		case "__llvm_prf_data", "__llvm_prf_cnts", "__llvm_prf_vals", "__llvm_prf_bits":
		default:
			continue
		}
		if group := g.Comdat(); group.C != nil && group.SelectionKind() != llvm.NoDeduplicateComdatSelectionKind {
			continue
		}
		g.SetLinkage(llvm.PrivateLinkage)
		g.SetVisibility(llvm.DefaultVisibility)
	}
}
