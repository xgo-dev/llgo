/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/pclnmap"
	"github.com/xgo-dev/llgo/internal/pclnpost"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func canPruneEmbeddedPCLN(ctx *context) bool {
	conf := ctx.buildConf
	if conf.PCLNMode != PCLNEmbedded || conf.BuildMode != BuildModeExe || os.Getenv("LLGO_PCLNPOST") == "0" {
		return false
	}
	if canPruneWasmPCLN(ctx) {
		return true
	}
	return conf.Target == "" &&
		(conf.Goos == "linux" || conf.Goos == "darwin") &&
		(conf.Goarch == "amd64" || conf.Goarch == "arm64") &&
		shouldEmitRuntimeEntrySites(ctx)
}

// linkedPCLNData joins metadata to ownership-checked final sites. Both packing
// modes use exactly the same liveness and wrapper/alias rules.
func linkedPCLNData(original pclnmap.Data, analysis pclnpost.ExternalAnalysis) (pclnmap.Data, error) {
	if analysis.PointerSize != original.PointerSize {
		return pclnmap.Data{}, fmt.Errorf("pclntab pointer size changed from %d to %d", original.PointerSize, analysis.PointerSize)
	}
	data := original
	data.ImageBase, data.TextStart, data.TextEnd = analysis.ImageBase, analysis.TextStart, analysis.TextEnd
	data.Identity = analysis.Identity
	data.EntrySites = make([]pclnmap.Site, len(analysis.EntrySites))
	for i, site := range analysis.EntrySites {
		data.EntrySites[i] = pclnmap.Site{PCOffset: site.PCOffset, ID: site.ID}
	}
	if original.GOARCH == "wasm" {
		if len(analysis.PCLineSites) != 0 {
			return pclnmap.Data{}, fmt.Errorf("unexpected native PC-line records in Wasm pclntab")
		}
		// Compact external maps supply logical sites independently of the
		// linked names used for physical function-table entries.
		if len(data.PCSites) == 0 {
			liveFunctions := make(map[uint64]bool, len(data.EntrySites))
			for _, site := range data.EntrySites {
				liveFunctions[site.ID] = true
			}
			for _, rec := range original.Table.PCLines {
				if rec.Func != 0 && int(rec.Func) <= len(original.Table.Records) && liveFunctions[funcInfoSymbolID(original.Table.Symbol(original.Table.Records[rec.Func-1]))] {
					data.PCSites = append(data.PCSites, pclnmap.Site{PCOffset: 1, ID: rec.ID})
				}
			}
		}
		// A fully inlined program can legitimately have no named Go bodies.
		return pclnmap.Prune(data)
	}
	data.PCSites = make([]pclnmap.Site, len(analysis.PCLineSites))
	owners := make([]string, len(analysis.PCLineSites))
	for i, site := range analysis.PCLineSites {
		data.PCSites[i] = pclnmap.Site{PCOffset: site.PCOffset, ID: site.ID}
		owners[i] = site.OwnerSymbol
	}
	if err := filterExternalPCLNJoins(&data, owners); err != nil {
		return pclnmap.Data{}, err
	}
	return pclnmap.Prune(data)
}

// pruneEmbeddedPCLN relinks only the synthetic entry object. Metadata contains
// strings and integer indexes, not references to Go bodies, so its replacement
// cannot root otherwise dead functions. Relinking lets the native linker reclaim
// the removed bytes and relocate every reference, including LTO constants and
// Mach-O chained fixups. Runtime table formats and lookup costs stay unchanged.
func pruneEmbeddedPCLN(ctx *context, plan *mainLinkPlan, output string, verbose bool) error {
	analyze := pclnpost.AnalyzeExternal
	if plan.embeddedPCLN != nil && plan.entryTarget.GOARCH == "wasm" {
		analyze = func(path string) (pclnpost.ExternalAnalysis, error) { return analyzeWasmPCLN(path, *plan.embeddedPCLN) }
	}
	var relinkObjects string
	published := false
	previousObjects := ctx.darwinLTOObjectDirectory
	err := pruneEmbeddedPCLNWith(plan, output, verbose, embeddedPCLNLinker{
		analyze: analyze,
		compile: func(ir, object string) error { return compileEmbeddedEntry(ctx, plan, ir, object) },
		link: func(candidate string, inputs []string) error {
			if ctx.buildConf.Goos == "darwin" && ctx.buildConf.ltoEnabled() {
				oldOutput, oldDirectory := ctx.darwinLTOObjectOutput, ctx.darwinLTOObjectDirectory
				ctx.darwinLTOObjectOutput, ctx.darwinLTOObjectDirectory = output, ""
				defer func() {
					ctx.darwinLTOObjectOutput, ctx.darwinLTOObjectDirectory = oldOutput, oldDirectory
				}()
				err := linkObjFiles(ctx, candidate, inputs, plan.linkArgs, verbose)
				relinkObjects = ctx.darwinLTOObjectDirectory
				return err
			}
			return linkObjFiles(ctx, candidate, inputs, plan.linkArgs, verbose)
		},
		publish: func(candidate, dest string) error {
			err := replaceFile(candidate, dest)
			published = err == nil
			return err
		},
	})
	if !published && relinkObjects != "" {
		_ = os.RemoveAll(relinkObjects)
	} else if relinkObjects != "" {
		if previousObjects != "" && previousObjects != relinkObjects {
			_ = os.RemoveAll(previousObjects)
		}
		ctx.darwinLTOObjectDirectory = relinkObjects
	}
	return err
}

// The staged linker keeps publication separate from fallible compilation and
// verification. Failure tests can exercise this transaction without invoking a
// native linker or modifying a valid output.
type embeddedPCLNLinker struct {
	analyze func(string) (pclnpost.ExternalAnalysis, error)
	compile func(ir, object string) error
	link    func(candidate string, inputs []string) error
	publish func(candidate, output string) error
}

func pruneEmbeddedPCLNWith(plan *mainLinkPlan, output string, verbose bool, linker embeddedPCLNLinker) error {
	if plan.embeddedPCLN == nil {
		return nil
	}
	analysis, err := linker.analyze(output)
	if err != nil {
		return fmt.Errorf("analyze embedded pclntab: %w", err)
	}
	pruned, err := linkedPCLNData(*plan.embeddedPCLN, analysis)
	if err != nil {
		return fmt.Errorf("prune embedded pclntab: %w", err)
	}
	entryIR, resized, err := sizeSymbolEntryReserve(plan.entryIR, analysis, true)
	if err != nil {
		return err
	}
	if len(pruned.Table.Records) == len(plan.embeddedPCLN.Table.Records) &&
		len(pruned.Table.PCLines) == len(plan.embeddedPCLN.Table.PCLines) && !resized {
		return nil
	}
	dir, err := os.MkdirTemp(filepath.Dir(output), ".llgo-pcln-link-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ir := filepath.Join(dir, "entry.ll")
	if err := os.WriteFile(ir, []byte(entryIR), 0o600); err != nil {
		return err
	}
	if err := rewriteEmbeddedPCLNIR(ir, pruned); err != nil {
		return err
	}
	object := filepath.Join(dir, "entry.o")
	if err := linker.compile(ir, object); err != nil {
		return fmt.Errorf("compile compact embedded pclntab: %w", err)
	}
	inputs := slices.Clone(plan.linkInputs)
	inputs[0] = object
	candidate := filepath.Join(dir, filepath.Base(output))
	if err := linker.link(candidate, inputs); err != nil {
		return fmt.Errorf("link compact embedded pclntab: %w", err)
	}
	final, err := linker.analyze(candidate)
	if err != nil {
		return fmt.Errorf("verify compact embedded pclntab: %w", err)
	}
	// A shared Mach-O reservation is packed for size. If relinking moves
	// code across a bucket or changes liveness, the first image still has
	// its complete catalog. Keep it only when its reservation fits.
	keepFirst := func() bool {
		if !strings.Contains(plan.entryIR, `section "__DATA,__llgo_fie,`) {
			return false
		}
		_, tooSmall, err := sizeSymbolEntryReserve(plan.entryIR, analysis, false)
		return err == nil && !tooSmall
	}
	if _, growAgain, err := sizeSymbolEntryReserve(entryIR, final, false); err != nil {
		return err
	} else if growAgain {
		if keepFirst() {
			return nil
		}
		return fmt.Errorf("linked text outgrew the symbol entry reservation")
	}
	// Recompute from the original catalog: using only the pruned catalog here
	// would hide a newly-live function whose metadata we had removed.
	verified, err := linkedPCLNData(*plan.embeddedPCLN, final)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(pruned.Table, verified.Table) || !reflect.DeepEqual(pruned.SymbolIndex, verified.SymbolIndex) {
		if keepFirst() {
			return nil
		}
		return fmt.Errorf("embedded pclntab liveness changed during metadata relink")
	}
	if err := linker.publish(candidate, output); err != nil {
		return fmt.Errorf("publish compact embedded pclntab: %w", err)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "llgo: embedded pclntab: %d -> %d functions, %d -> %d PC lines\n",
			len(plan.embeddedPCLN.Table.Records), len(pruned.Table.Records),
			len(plan.embeddedPCLN.Table.PCLines), len(pruned.Table.PCLines))
	}
	return nil
}

func compileEmbeddedEntry(ctx *context, plan *mainLinkPlan, ir, object string) error {
	if !useInMemoryNativeCodegen(ctx) {
		return ctx.irCompiler().Compile("-o", object, "-c", ir, "-Wno-override-module")
	}
	// Match initial entry emission exactly. In particular, running Clang's IR
	// optimizer only on the second pass would change more than metadata.
	prog := llssa.NewProgram(&plan.entryTarget)
	defer prog.Dispose()
	lc := llvm.NewContext()
	defer lc.Dispose()
	input, err := llvm.NewMemoryBufferFromFile(ir)
	if err != nil {
		return err
	}
	mod, err := lc.ParseIR(input)
	if err != nil {
		return err
	}
	defer mod.Dispose()
	buffer, _, err := emitObjectToMemoryBuffer(ctx.buildConf, prog, mod)
	if err != nil {
		return err
	}
	defer buffer.Dispose()
	return os.WriteFile(object, buffer.Bytes(), 0o600)
}

func rewriteEmbeddedPCLNIR(path string, data pclnmap.Data) error {
	lc := llvm.NewContext()
	defer lc.Dispose()
	buf, err := llvm.NewMemoryBufferFromFile(path)
	if err != nil {
		return err
	}
	mod, err := lc.ParseIR(buf)
	if err != nil {
		return err
	}
	defer mod.Dispose()
	layout := mod.NamedGlobal(funcInfoLayoutSymbol)
	recordData, _, layoutFlags := encodeEmbeddedFuncInfo(lc, data.Table, !layout.IsNil())
	stringsBytes, stringOffsets, offsetType, stringLayoutFlags := encodeEmbeddedFuncInfoStrings(lc, data.Table, !layout.IsNil())
	layoutFlags = (layoutFlags &^ funcInfoShortOffsets) | stringLayoutFlags
	prebuiltOnly := false
	if !layout.IsNil() {
		if init := layout.Initializer(); !init.IsNil() && !init.IsAConstantInt().IsNil() {
			prebuiltOnly = uint8(init.ZExtValue())&funcInfoPrebuiltOnly != 0
			layoutFlags |= uint8(init.ZExtValue()) & funcInfoPrebuiltOnly
		}
		layout.SetInitializer(llvm.ConstInt(layout.GlobalValueType(), uint64(layoutFlags), false))
	}
	if prebuiltOnly {
		data.Table.Hash = nil
	}
	setData := func(name string, initializer func(llvm.Type) llvm.Value) error {
		old := mod.NamedGlobal(name)
		if old.IsNil() {
			return fmt.Errorf("embedded pclntab array %s is missing", name)
		}
		value := initializer(old.GlobalValueType())
		old.SetName(name + ".unpruned")
		array := llvm.AddGlobal(mod, value.Type(), name)
		array.SetInitializer(value)
		array.SetLinkage(llvm.PrivateLinkage)
		array.SetGlobalConstant(true)
		array.SetUnnamedAddr(true)
		array.SetAlignment(old.Alignment())
		array.SetSection(old.Section())
		array.SetComdat(old.Comdat())
		old.ReplaceAllUsesWith(array)
		old.EraseFromParentAsGlobal()
		return nil
	}
	ints := func(typ llvm.Type, fields ...uint64) llvm.Value {
		types := typ.StructElementTypes()
		values := make([]llvm.Value, len(fields))
		for i, field := range fields {
			values[i] = llvm.ConstInt(types[i], field, false)
		}
		return llvm.ConstNamedStruct(typ, values)
	}
	arrays := []struct {
		name   string
		elem   llvm.Type
		values func(llvm.Type) []llvm.Value
	}{
		{pcLineDataSymbol, llvm.Type{}, func(t llvm.Type) (v []llvm.Value) {
			for _, r := range data.Table.PCLines {
				v = append(v, ints(t, r.ID, uint64(r.Func), uint64(r.FileRoot), uint64(r.FileName), uint64(r.Line)))
			}
			return
		}},
		{funcInfoStringsDataSymbol, llvm.Type{}, func(t llvm.Type) (v []llvm.Value) {
			for _, b := range stringsBytes {
				v = append(v, llvm.ConstInt(t, uint64(b), false))
			}
			return
		}},
		{funcInfoStringOffsetsDataSymbol, offsetType, func(t llvm.Type) (v []llvm.Value) {
			for _, b := range stringOffsets {
				v = append(v, llvm.ConstInt(t, uint64(b), false))
			}
			return
		}},
		{funcInfoHashDataSymbol, llvm.Type{}, func(t llvm.Type) (v []llvm.Value) {
			for _, b := range data.Table.Hash {
				v = append(v, llvm.ConstInt(t, uint64(b), false))
			}
			return
		}},
	}
	if err := setData(funcInfoDataSymbol, func(llvm.Type) llvm.Value { return recordData }); err != nil {
		return err
	}
	for _, array := range arrays {
		if array.name == pcLineDataSymbol && len(data.Table.PCLines) == 0 && mod.NamedGlobal(array.name).IsNil() {
			continue
		}
		if array.name == funcInfoHashDataSymbol && len(data.Table.Hash) == 0 && mod.NamedGlobal(array.name).IsNil() {
			continue
		}
		if err := setData(array.name, func(old llvm.Type) llvm.Value {
			elem := array.elem
			if elem.IsNil() {
				elem = old.ElementType()
			}
			return llvm.ConstArray(elem, array.values(elem))
		}); err != nil {
			return err
		}
	}
	index, indexCount := encodeFuncInfoSymbolIndex(lc, data.SymbolIndex, len(data.Table.Records), !layout.IsNil())
	if err := setData(funcInfoSymbolIndexDataSymbol, func(llvm.Type) llvm.Value { return index }); err != nil {
		return err
	}
	for name, count := range map[string]uint64{
		funcInfoCountSymbol: uint64(len(data.Table.Records)), pcLineCountSymbol: uint64(len(data.Table.PCLines)),
		funcInfoStringCountSymbol: uint64(len(data.Table.StringOffsets)), funcInfoSymbolIndexCountSymbol: indexCount,
		funcInfoHashMaskSymbol: uint64(max(0, len(data.Table.Hash)-1)),
	} {
		global := mod.NamedGlobal(name)
		if global.IsNil() {
			return fmt.Errorf("embedded pclntab count %s is missing", name)
		}
		global.SetInitializer(llvm.ConstInt(global.GlobalValueType(), count, false))
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(mod.String()), 0o600)
}
