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
	"math"
	"os"
	"sort"
	"strings"

	"github.com/xgo-dev/llvm"

	buildfuncinfo "github.com/xgo-dev/llgo/internal/build/funcinfo"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/pclnmap"
	"github.com/xgo-dev/llgo/internal/pclnpost"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	llssa "github.com/xgo-dev/llgo/ssa"
)

const (
	funcInfoTableSymbol   = "__llgo_funcinfo_table"
	funcInfoCountSymbol   = "__llgo_funcinfo_count"
	funcInfoLayoutSymbol  = "__llgo_funcinfo_layout"
	funcInfoStringsSymbol = "__llgo_funcinfo_strings"
	// funcInfoStringOffsetsSymbol holds one offset per string ID in raw mode,
	// or one block-start offset per FrontCodeBlockSize (16) string IDs when
	// funcInfoFrontCodedStrings is set in __llgo_funcinfo_layout.
	// __llgo_funcinfo_string_count always holds the total string ID count.
	funcInfoStringOffsetsSymbol     = "__llgo_funcinfo_string_offsets"
	funcInfoStringCountSymbol       = "__llgo_funcinfo_string_count"
	funcInfoHashSymbol              = "__llgo_funcinfo_hash"
	funcInfoHashMaskSymbol          = "__llgo_funcinfo_hash_mask"
	funcInfoSymbolIndexSymbol       = "__llgo_funcinfo_symbol_index"
	funcInfoSymbolIndexCountSymbol  = "__llgo_funcinfo_symbol_index_count"
	funcInfoEntryStartPtrSymbol     = "__llgo_funcinfo_entry_start"
	funcInfoEntryEndPtrSymbol       = "__llgo_funcinfo_entry_end"
	pcLineTableSymbol               = "__llgo_pcline_table"
	pcLineCountSymbol               = "__llgo_pcline_count"
	pcSiteStartPtrSymbol            = "__llgo_pcsite_start"
	pcSiteEndPtrSymbol              = "__llgo_pcsite_end"
	fpChainSymbol                   = "__llgo_fp_chain"
	pclnIdentitySymbol              = "__llgo_pclntab_identity"
	funcInfoDataSymbol              = "__llgo_funcinfo_table$data"
	pcLineDataSymbol                = "__llgo_pcline_table$data"
	funcInfoStringsDataSymbol       = "__llgo_funcinfo_strings$data"
	funcInfoStringOffsetsDataSymbol = "__llgo_funcinfo_string_offsets$data"
	funcInfoHashDataSymbol          = "__llgo_funcinfo_hash$data"
	funcInfoSymbolIndexDataSymbol   = "__llgo_funcinfo_symbol_index$data"
	funcInfoEntryCOFFStartSymbol    = "__llgo_funcinfo_entry_coff_start"
	funcInfoEntryCOFFEndSymbol      = "__llgo_funcinfo_entry_coff_end"
	pcSiteCOFFStartSymbol           = "__llgo_pcsite_coff_start"
	pcSiteCOFFEndSymbol             = "__llgo_pcsite_coff_end"
)

type funcInfoRecord struct {
	symbol string
	name   string
	file   string
	line   uint32
	column uint32
	flags  uint32
}

type pcLineRecord struct {
	id     uint64
	symbol string
	file   string
	line   uint32
	column uint32
}

func collectFuncInfo(pkgs []Package) []funcInfoRecord {
	seen := make(map[string]funcInfoRecord)
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		for _, rec := range packageFuncInfo(pkg) {
			if rec.symbol == "" {
				continue
			}
			if _, ok := seen[rec.symbol]; !ok {
				seen[rec.symbol] = rec
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]funcInfoRecord, 0, len(seen))
	for _, rec := range seen {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].symbol < out[j].symbol
	})
	return out
}

func collectPCLineInfo(pkgs []Package) []pcLineRecord {
	var out []pcLineRecord
	seen := make(map[uint64]none)
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		for _, rec := range packagePCLineInfo(pkg) {
			if rec.id == 0 || rec.symbol == "" {
				continue
			}
			if _, ok := seen[rec.id]; ok {
				continue
			}
			seen[rec.id] = none{}
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].symbol != out[j].symbol {
			return out[i].symbol < out[j].symbol
		}
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].id < out[j].id
	})
	return out
}

func collectFuncInfoSymbolIndexRecords(records []funcInfoRecord) []pclnmap.SymbolIndexEntry {
	if len(records) == 0 {
		return nil
	}
	seen := make(map[uint64]uint32, len(records))
	for i, rec := range records {
		if rec.symbol == "" {
			continue
		}
		id := funcInfoSymbolID(rec.symbol)
		idx := uint32(i + 1)
		if prev, ok := seen[id]; ok && prev != idx {
			seen[id] = 0
			continue
		}
		seen[id] = idx
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]pclnmap.SymbolIndexEntry, 0, len(seen))
	for id, idx := range seen {
		if id == 0 || idx == 0 {
			continue
		}
		out = append(out, pclnmap.SymbolIndexEntry{SymbolID: id, FuncIndex: idx})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SymbolID < out[j].SymbolID
	})
	return out
}

func prepareFuncInfoTableRecords(records []funcInfoRecord, liveSymbols map[string]none) []funcInfoRecord {
	if len(records) == 0 {
		return nil
	}
	// A nil liveSymbols means no post-DCE live symbol set is available yet.
	// The current table is still DCE-compatible because it stores only strings,
	// never function pointers or llvm.compiler.used references. Once the linker
	// or an LTO hook exposes a live-symbol set, pass it here to drop metadata for
	// functions removed by global DCE before materializing the runtime table.
	if liveSymbols == nil {
		return records
	}
	out := records[:0]
	for _, rec := range records {
		if _, ok := liveSymbols[rec.symbol]; ok {
			out = append(out, rec)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readFuncInfo(mod llvm.Module) []funcInfoRecord {
	rows := mod.NamedMetadataOperands(llssa.FuncInfoMetadataName)
	if len(rows) == 0 {
		return nil
	}
	out := make([]funcInfoRecord, 0, len(rows))
	for _, row := range rows {
		fields := row.MDNodeOperands()
		if len(fields) == 0 {
			continue
		}
		version := fields[0].ZExtValue()
		if (version != 1 || len(fields) != 6) && (version != 2 || len(fields) != 7) {
			continue
		}
		if !fields[1].IsAMDString() || !fields[2].IsAMDString() || !fields[3].IsAMDString() {
			continue
		}
		rec := funcInfoRecord{
			symbol: fields[1].MDString(),
			name:   fields[2].MDString(),
			file:   fields[3].MDString(),
			line:   uint32(fields[4].ZExtValue()),
			column: uint32(fields[5].ZExtValue()),
		}
		if version == 2 {
			rec.flags = uint32(fields[6].ZExtValue())
		}
		out = append(out, rec)
	}
	return out
}

func readPCLineInfo(mod llvm.Module) []pcLineRecord {
	rows := mod.NamedMetadataOperands(llssa.PCLineMetadataName)
	if len(rows) == 0 {
		return nil
	}
	out := make([]pcLineRecord, 0, len(rows))
	for _, row := range rows {
		fields := row.MDNodeOperands()
		if len(fields) != 6 || fields[0].ZExtValue() != 1 {
			continue
		}
		if !fields[2].IsAMDString() || !fields[3].IsAMDString() {
			continue
		}
		out = append(out, pcLineRecord{
			id:     fields[1].ZExtValue(),
			symbol: fields[2].MDString(),
			file:   fields[3].MDString(),
			line:   uint32(fields[4].ZExtValue()),
			column: uint32(fields[5].ZExtValue()),
		})
	}
	return out
}

const hostedCompactPCLNTag = "llgo.pclntab.compact"

const (
	funcInfoShortIDs = 1 << iota
	funcInfoShortOffsets
	funcInfoPackedRecords
	funcInfoPrebuiltOnly
	funcInfoFrontCodedStrings
)

func hostedCompactPCLNProfile(conf *Config) bool {
	if conf.PCLNMode != PCLNEmbedded || conf.BuildMode != BuildModeExe ||
		conf.OptLevel != optlevel.Oz || conf.ltoMode() != lto.Full {
		return false
	}
	return conf.Goarch == "wasm" || conf.Target == "" &&
		(conf.Goos == "linux" || conf.Goos == "darwin") && (conf.Goarch == "amd64" || conf.Goarch == "arm64")
}

// Use the same layouts on the initial link and after pruning. The sidecar
// format continues to use the full-width records in buildfuncinfo.Table.
// String offset width and encoding flags are decided separately by
// encodeEmbeddedFuncInfoStrings.
func embeddedFuncInfoTypes(lc llvm.Context, table buildfuncinfo.Table, compact bool) (record llvm.Type, layout uint8) {
	id := lc.Int32Type()
	if compact && len(table.StringOffsets) <= math.MaxUint16+1 {
		id = lc.Int16Type()
		layout |= funcInfoShortIDs
	}
	record = lc.StructType([]llvm.Type{id, id, id, id, id, id, lc.Int32Type()}, false)
	return
}

// encodeEmbeddedFuncInfoStrings selects the embedded string payload, its
// offset table, offset element width, and the string-related layout bits
// (funcInfoShortOffsets and funcInfoFrontCodedStrings). When
// funcInfoFrontCodedStrings is set, offsets holds ceil(stringCount/16)
// block-start offsets while __llgo_funcinfo_string_count stays stringCount.
func encodeEmbeddedFuncInfoStrings(lc llvm.Context, table buildfuncinfo.Table, compact bool) (stringsBytes []byte, offsets []uint32, offsetType llvm.Type, layout uint8) {
	offsetType = lc.Int32Type()
	stringsBytes = table.Strings
	offsets = table.StringOffsets
	if !compact {
		return
	}
	rawOffWidth := 4
	rawLayout := uint8(0)
	if len(table.Strings) <= math.MaxUint16+1 {
		rawOffWidth = 2
		rawLayout = funcInfoShortOffsets
	}
	if len(table.StringOffsets) > 0 && len(table.Strings) > 0 {
		fcData, blockOffsets := buildfuncinfo.EncodeFrontCodedStrings(table)
		fcOffWidth := 4
		fcLayout := uint8(funcInfoFrontCodedStrings)
		if len(fcData) <= math.MaxUint16+1 {
			fcOffWidth = 2
			fcLayout |= funcInfoShortOffsets
		}
		if len(fcData)+len(blockOffsets)*fcOffWidth < len(table.Strings)+len(table.StringOffsets)*rawOffWidth {
			if fcOffWidth == 2 {
				offsetType = lc.Int16Type()
			}
			return fcData, blockOffsets, offsetType, fcLayout
		}
	}
	if rawLayout&funcInfoShortOffsets != 0 {
		offsetType = lc.Int16Type()
	}
	return stringsBytes, offsets, offsetType, rawLayout
}

func encodeEmbeddedFuncInfo(lc llvm.Context, table buildfuncinfo.Table, compact bool) (data llvm.Value, layout uint8) {
	recordType, layout := embeddedFuncInfoTypes(lc, table, compact)
	if layout&funcInfoShortIDs != 0 {
		if records := encodePackedFuncInfo(lc, table.Records); !records.IsNil() {
			return records, layout | funcInfoPackedRecords
		}
	}
	idType := recordType.StructElementTypes()[0]
	values := make([]llvm.Value, len(table.Records))
	for i, rec := range table.Records {
		values[i] = llvm.ConstNamedStruct(recordType, []llvm.Value{
			llvm.ConstInt(idType, uint64(rec.SymbolPkg), false),
			llvm.ConstInt(idType, uint64(rec.SymbolName), false),
			llvm.ConstInt(idType, uint64(rec.NamePkg), false),
			llvm.ConstInt(idType, uint64(rec.NameName), false),
			llvm.ConstInt(idType, uint64(rec.FileRoot), false),
			llvm.ConstInt(idType, uint64(rec.FileName), false),
			llvm.ConstInt(lc.Int32Type(), uint64(rec.Line), false),
		})
	}
	return llvm.ConstArray(recordType, values), layout
}

// Packed records store the symbol directly and index a small dictionary of
// file paths and display-name overrides. The aligned dictionary trails the
// records in the same global. Layouts that cannot use it keep all fields inline.
func encodePackedFuncInfo(lc llvm.Context, records []buildfuncinfo.EncodedRecord) llvm.Value {
	type stringPair struct{ first, second uint32 }
	pairs := []stringPair{{}} // zero means the display name is the symbol
	pairIDs := make(map[stringPair]int)
	intern := func(pair stringPair) int {
		if id, ok := pairIDs[pair]; ok {
			return id
		}
		id := len(pairs)
		pairIDs[pair] = id
		pairs = append(pairs, pair)
		return id
	}
	i8, i16 := lc.Int8Type(), lc.Int16Type()
	rowType := lc.StructType([]llvm.Type{i16, i16, i8, i8, i16}, false)
	values := make([]llvm.Value, len(records))
	for i, rec := range records {
		line := rec.Line & buildfuncinfo.EncodedLineMask
		if line > math.MaxInt16 {
			return llvm.Value{}
		}
		if rec.Line&buildfuncinfo.EncodedLineWrapper != 0 {
			line |= 1 << 15
		}
		file := intern(stringPair{rec.FileRoot, rec.FileName})
		name := 0
		if rec.NamePkg != rec.SymbolPkg || rec.NameName != rec.SymbolName {
			name = intern(stringPair{rec.NamePkg, rec.NameName})
		}
		if len(pairs) > math.MaxUint8+1 {
			return llvm.Value{}
		}
		values[i] = llvm.ConstNamedStruct(rowType, []llvm.Value{
			llvm.ConstInt(i16, uint64(rec.SymbolPkg), false),
			llvm.ConstInt(i16, uint64(rec.SymbolName), false),
			llvm.ConstInt(i8, uint64(name), false),
			llvm.ConstInt(i8, uint64(file), false),
			llvm.ConstInt(i16, uint64(line), false),
		})
	}
	if len(pairs)*4 >= len(records)*8 {
		return llvm.Value{}
	}
	pairType := lc.StructType([]llvm.Type{i16, i16}, false)
	dict := make([]llvm.Value, len(pairs))
	for i, pair := range pairs {
		dict[i] = llvm.ConstNamedStruct(pairType, []llvm.Value{
			llvm.ConstInt(i16, uint64(pair.first), false),
			llvm.ConstInt(i16, uint64(pair.second), false),
		})
	}
	return lc.ConstStruct([]llvm.Value{llvm.ConstArray(rowType, values), llvm.ConstArray(pairType, dict)}, false)
}

func emitFuncInfoTable(ctx *context, pkg llssa.Package, records []funcInfoRecord, pcLines []pcLineRecord) {
	mod := pkg.Module()
	llvmCtx := mod.Context()
	i8Type := llvmCtx.Int8Type()
	i16Type := llvmCtx.Int16Type()
	i32Type := llvmCtx.Int32Type()
	i64Type := llvmCtx.Int64Type()
	countType := llvmCtx.IntType(ctx.prog.PointerSize() * 8)
	pcLineRecordType := llvmCtx.StructType([]llvm.Type{
		i64Type,
		i32Type,
		i32Type,
		i32Type,
		i32Type,
	}, false)
	funcEntryRecordType := llvmCtx.StructType([]llvm.Type{
		llvm.PointerType(i8Type, 0),
		i64Type,
	}, false)
	pcSiteRecordType := llvmCtx.StructType([]llvm.Type{
		llvm.PointerType(i8Type, 0),
		i64Type,
	}, false)

	tablePtr := llvm.AddGlobal(mod, llvm.PointerType(i8Type, 0), funcInfoTableSymbol)
	var layout llvm.Value
	if hostedCompactPCLNProfile(ctx.buildConf) {
		layout = llvm.AddGlobal(mod, i8Type, funcInfoLayoutSymbol)
		layout.SetVisibility(llvm.HiddenVisibility)
		layout.SetGlobalConstant(true)
		layout.SetInitializer(llvm.ConstInt(i8Type, 0, false))
	}
	pcLinePtr := llvm.AddGlobal(mod, llvm.PointerType(pcLineRecordType, 0), pcLineTableSymbol)
	pcSiteStartPtr := llvm.AddGlobal(mod, llvm.PointerType(pcSiteRecordType, 0), pcSiteStartPtrSymbol)
	pcSiteEndPtr := llvm.AddGlobal(mod, llvm.PointerType(pcSiteRecordType, 0), pcSiteEndPtrSymbol)
	entryStartPtr := llvm.AddGlobal(mod, llvm.PointerType(funcEntryRecordType, 0), funcInfoEntryStartPtrSymbol)
	entryEndPtr := llvm.AddGlobal(mod, llvm.PointerType(funcEntryRecordType, 0), funcInfoEntryEndPtrSymbol)
	stringsPtr := llvm.AddGlobal(mod, llvm.PointerType(i8Type, 0), funcInfoStringsSymbol)
	stringOffsetsPtr := llvm.AddGlobal(mod, llvm.PointerType(i32Type, 0), funcInfoStringOffsetsSymbol)
	stringCount := llvm.AddGlobal(mod, countType, funcInfoStringCountSymbol)
	hashPtr := llvm.AddGlobal(mod, llvm.PointerType(i16Type, 0), funcInfoHashSymbol)
	symbolIndexPtr := llvm.AddGlobal(mod, llvm.PointerType(i8Type, 0), funcInfoSymbolIndexSymbol)
	count := llvm.AddGlobal(mod, countType, funcInfoCountSymbol)
	symbolIndexCount := llvm.AddGlobal(mod, countType, funcInfoSymbolIndexCountSymbol)
	// ELF metadata records contain absolute addresses for these two globals.
	// Keep them non-preemptible so shared-library links can lower the pointers
	// to relative dynamic relocations in the writable metadata section.
	symbolIndexPtr.SetVisibility(llvm.HiddenVisibility)
	symbolIndexCount.SetVisibility(llvm.HiddenVisibility)
	pcLineCount := llvm.AddGlobal(mod, countType, pcLineCountSymbol)
	hashMask := llvm.AddGlobal(mod, countType, funcInfoHashMaskSymbol)
	// Pair the runtime FP walk with the emitted code. Only binaries with
	// wrapper records need a function-table lookup while collecting PCs.
	fpChain := llvm.AddGlobal(mod, i8Type, fpChainSymbol)
	fpChainVal := uint64(0)
	if ctx.prog.NeedsFramePointer() {
		fpChainVal = 1
		for _, rec := range records {
			if rec.flags&buildfuncinfo.RecordFlagWrapper != 0 {
				fpChainVal |= 2
				break
			}
		}
	}
	fpChain.SetInitializer(llvm.ConstInt(i8Type, fpChainVal, false))
	if ctx.buildConf.PCLNMode == PCLNExternal {
		emitExternalFuncInfoTable(ctx, mod, records, pcLines, externalFuncInfoGlobals{
			tablePtr: tablePtr, pcLinePtr: pcLinePtr,
			pcSiteStartPtr: pcSiteStartPtr, pcSiteEndPtr: pcSiteEndPtr,
			entryStartPtr: entryStartPtr, entryEndPtr: entryEndPtr,
			stringsPtr: stringsPtr, stringOffsetsPtr: stringOffsetsPtr,
			stringCount: stringCount, hashPtr: hashPtr, hashMask: hashMask,
			symbolIndexPtr: symbolIndexPtr, symbolIndexCount: symbolIndexCount,
			count:       count,
			pcLineCount: pcLineCount,
		}, externalFuncInfoTypes{
			i8: i8Type, count: countType,
			entryRecord:  funcEntryRecordType,
			pcSiteRecord: pcSiteRecordType,
		})
		return
	}
	if len(records) == 0 && len(pcLines) == 0 {
		tablePtr.SetInitializer(llvm.ConstPointerNull(tablePtr.GlobalValueType()))
		pcLinePtr.SetInitializer(llvm.ConstPointerNull(pcLinePtr.GlobalValueType()))
		pcSiteStartPtr.SetInitializer(llvm.ConstPointerNull(pcSiteStartPtr.GlobalValueType()))
		pcSiteEndPtr.SetInitializer(llvm.ConstPointerNull(pcSiteEndPtr.GlobalValueType()))
		entryStartPtr.SetInitializer(llvm.ConstPointerNull(entryStartPtr.GlobalValueType()))
		entryEndPtr.SetInitializer(llvm.ConstPointerNull(entryEndPtr.GlobalValueType()))
		stringsPtr.SetInitializer(llvm.ConstPointerNull(stringsPtr.GlobalValueType()))
		stringOffsetsPtr.SetInitializer(llvm.ConstPointerNull(stringOffsetsPtr.GlobalValueType()))
		stringCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		hashPtr.SetInitializer(llvm.ConstPointerNull(hashPtr.GlobalValueType()))
		symbolIndexPtr.SetInitializer(llvm.ConstPointerNull(symbolIndexPtr.GlobalValueType()))
		count.SetInitializer(llvm.ConstInt(countType, 0, false))
		symbolIndexCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		pcLineCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		hashMask.SetInitializer(llvm.ConstInt(countType, 0, false))
		return
	}

	encoded, err := buildfuncinfo.EncodeWithPCLines(toFuncInfoRecords(records), toPCLineRecords(pcLines))
	if err != nil {
		panic(err)
	}
	if canPruneEmbeddedPCLN(ctx) {
		ctx.pclnEmbedded = funcInfoPCLNData(ctx, records, encoded)
	}
	if len(encoded.Records) == 0 && len(encoded.PCLines) == 0 {
		tablePtr.SetInitializer(llvm.ConstPointerNull(tablePtr.GlobalValueType()))
		pcLinePtr.SetInitializer(llvm.ConstPointerNull(pcLinePtr.GlobalValueType()))
		pcSiteStartPtr.SetInitializer(llvm.ConstPointerNull(pcSiteStartPtr.GlobalValueType()))
		pcSiteEndPtr.SetInitializer(llvm.ConstPointerNull(pcSiteEndPtr.GlobalValueType()))
		entryStartPtr.SetInitializer(llvm.ConstPointerNull(entryStartPtr.GlobalValueType()))
		entryEndPtr.SetInitializer(llvm.ConstPointerNull(entryEndPtr.GlobalValueType()))
		stringsPtr.SetInitializer(llvm.ConstPointerNull(stringsPtr.GlobalValueType()))
		stringOffsetsPtr.SetInitializer(llvm.ConstPointerNull(stringOffsetsPtr.GlobalValueType()))
		stringCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		hashPtr.SetInitializer(llvm.ConstPointerNull(hashPtr.GlobalValueType()))
		symbolIndexPtr.SetInitializer(llvm.ConstPointerNull(symbolIndexPtr.GlobalValueType()))
		count.SetInitializer(llvm.ConstInt(countType, 0, false))
		symbolIndexCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		pcLineCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		hashMask.SetInitializer(llvm.ConstInt(countType, 0, false))
		return
	}

	recordData, layoutFlags := encodeEmbeddedFuncInfo(llvmCtx, encoded, !layout.IsNil())
	stringsBytes, stringOffsets, offsetType, stringLayoutFlags := encodeEmbeddedFuncInfoStrings(llvmCtx, encoded, !layout.IsNil())
	layoutFlags |= stringLayoutFlags
	if !layout.IsNil() {
		if darwinSymbolEntries(ctx) {
			layoutFlags |= funcInfoPrebuiltOnly
		}
		layout.SetInitializer(llvm.ConstInt(i8Type, uint64(layoutFlags), false))
	}
	data := llvm.AddGlobal(mod, recordData.Type(), funcInfoDataSymbol)
	data.SetInitializer(recordData)
	data.SetLinkage(llvm.PrivateLinkage)
	data.SetGlobalConstant(true)
	data.SetUnnamedAddr(true)
	data.SetAlignment(4)

	pcLineValues := make([]llvm.Value, 0, len(encoded.PCLines))
	for _, rec := range encoded.PCLines {
		pcLineValues = append(pcLineValues, llvm.ConstNamedStruct(pcLineRecordType, []llvm.Value{
			llvm.ConstInt(i64Type, rec.ID, false),
			llvm.ConstInt(i32Type, uint64(rec.Func), false),
			llvm.ConstInt(i32Type, uint64(rec.FileRoot), false),
			llvm.ConstInt(i32Type, uint64(rec.FileName), false),
			llvm.ConstInt(i32Type, uint64(rec.Line), false),
		}))
	}
	siteFormat := runtimeSiteObjectFormat(ctx)
	if len(pcLineValues) == 0 {
		pcLinePtr.SetInitializer(llvm.ConstPointerNull(pcLinePtr.GlobalValueType()))
		pcLineCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		pcSiteStartPtr.SetInitializer(llvm.ConstPointerNull(pcSiteStartPtr.GlobalValueType()))
		pcSiteEndPtr.SetInitializer(llvm.ConstPointerNull(pcSiteEndPtr.GlobalValueType()))
	} else {
		pcLineArrayType := llvm.ArrayType(pcLineRecordType, len(pcLineValues))
		pcLineData := llvm.AddGlobal(mod, pcLineArrayType, pcLineDataSymbol)
		pcLineData.SetInitializer(llvm.ConstArray(pcLineRecordType, pcLineValues))
		pcLineData.SetLinkage(llvm.PrivateLinkage)
		pcLineData.SetGlobalConstant(true)
		pcLineData.SetUnnamedAddr(true)
		pcLineData.SetAlignment(8)
		pcLinePtr.SetInitializer(llvm.ConstInBoundsGEP(pcLineArrayType, pcLineData, []llvm.Value{
			llvm.ConstInt(countType, 0, false),
			llvm.ConstInt(countType, 0, false),
		}))
		pcLineCount.SetInitializer(llvm.ConstInt(countType, uint64(len(encoded.PCLines)), false))
		if shouldEmitRuntimeSites(ctx) {
			pcSiteStart, pcSiteEnd := emitRuntimeSiteBoundaries(
				mod, pcSiteRecordType, ctx.prog.PointerSize(), siteFormat,
				pcLineSiteSectionInfo, pcSiteCOFFStartSymbol, pcSiteCOFFEndSymbol,
			)
			pcSiteStartPtr.SetInitializer(pcSiteStart)
			pcSiteEndPtr.SetInitializer(pcSiteEnd)
		} else {
			pcSiteStartPtr.SetInitializer(llvm.ConstPointerNull(pcSiteStartPtr.GlobalValueType()))
			pcSiteEndPtr.SetInitializer(llvm.ConstPointerNull(pcSiteEndPtr.GlobalValueType()))
		}
	}
	entrySiteInfo := runtimeEntrySiteSectionInfo(ctx)
	emitSites := shouldEmitRuntimeSites(ctx)
	emitEntrySites := shouldEmitRuntimeEntrySites(ctx) && len(encoded.Records) != 0
	emitRuntimeFuncInfoSites(mod, ctx.prog.PointerSize(), siteFormat, entrySiteInfo, emitSites && len(pcLineValues) != 0, emitEntrySites)
	if darwinSymbolEntries(ctx) {
		emitSymbolEntryReserve(mod, entrySiteInfo, len(encoded.Records))
	}
	if emitEntrySites {
		entryStart, entryEnd := emitRuntimeSiteBoundaries(
			mod, funcEntryRecordType, ctx.prog.PointerSize(), siteFormat,
			entrySiteInfo, funcInfoEntryCOFFStartSymbol, funcInfoEntryCOFFEndSymbol,
		)
		entryStartPtr.SetInitializer(entryStart)
		entryEndPtr.SetInitializer(entryEnd)
	} else {
		entryStartPtr.SetInitializer(llvm.ConstPointerNull(entryStartPtr.GlobalValueType()))
		entryEndPtr.SetInitializer(llvm.ConstPointerNull(entryEndPtr.GlobalValueType()))
	}

	stringArrayType := llvm.ArrayType(i8Type, len(stringsBytes))
	stringData := llvm.AddGlobal(mod, stringArrayType, funcInfoStringsDataSymbol)
	stringData.SetInitializer(llvmCtx.ConstString(string(stringsBytes), false))
	stringData.SetLinkage(llvm.PrivateLinkage)
	stringData.SetGlobalConstant(true)
	stringData.SetUnnamedAddr(true)
	stringData.SetAlignment(1)

	stringOffsetValues := make([]llvm.Value, 0, len(stringOffsets))
	for _, off := range stringOffsets {
		stringOffsetValues = append(stringOffsetValues, llvm.ConstInt(offsetType, uint64(off), false))
	}
	stringOffsetsArrayType := llvm.ArrayType(offsetType, len(stringOffsetValues))
	stringOffsetsData := llvm.AddGlobal(mod, stringOffsetsArrayType, funcInfoStringOffsetsDataSymbol)
	stringOffsetsData.SetInitializer(llvm.ConstArray(offsetType, stringOffsetValues))
	stringOffsetsData.SetLinkage(llvm.PrivateLinkage)
	stringOffsetsData.SetGlobalConstant(true)
	stringOffsetsData.SetUnnamedAddr(true)
	stringOffsetsData.SetAlignment(4)

	tablePtr.SetInitializer(data)
	stringsPtr.SetInitializer(llvm.ConstInBoundsGEP(stringArrayType, stringData, []llvm.Value{
		llvm.ConstInt(countType, 0, false),
		llvm.ConstInt(countType, 0, false),
	}))
	stringOffsetsPtr.SetInitializer(llvm.ConstInBoundsGEP(stringOffsetsArrayType, stringOffsetsData, []llvm.Value{
		llvm.ConstInt(countType, 0, false),
		llvm.ConstInt(countType, 0, false),
	}))
	stringCount.SetInitializer(llvm.ConstInt(countType, uint64(len(encoded.StringOffsets)), false))
	if len(encoded.Hash) == 0 || darwinSymbolEntries(ctx) && hostedCompactPCLNProfile(ctx.buildConf) {
		hashPtr.SetInitializer(llvm.ConstPointerNull(hashPtr.GlobalValueType()))
		hashMask.SetInitializer(llvm.ConstInt(countType, 0, false))
	} else {
		hashValues := make([]llvm.Value, 0, len(encoded.Hash))
		for _, idx := range encoded.Hash {
			hashValues = append(hashValues, llvm.ConstInt(i16Type, uint64(idx), false))
		}
		hashArrayType := llvm.ArrayType(i16Type, len(hashValues))
		hashData := llvm.AddGlobal(mod, hashArrayType, funcInfoHashDataSymbol)
		hashData.SetInitializer(llvm.ConstArray(i16Type, hashValues))
		hashData.SetLinkage(llvm.PrivateLinkage)
		hashData.SetGlobalConstant(true)
		hashData.SetUnnamedAddr(true)
		hashData.SetAlignment(2)
		hashPtr.SetInitializer(llvm.ConstInBoundsGEP(hashArrayType, hashData, []llvm.Value{
			llvm.ConstInt(countType, 0, false),
			llvm.ConstInt(countType, 0, false),
		}))
		hashMask.SetInitializer(llvm.ConstInt(countType, uint64(len(encoded.Hash)-1), false))
	}
	count.SetInitializer(llvm.ConstInt(countType, uint64(len(encoded.Records)), false))
	symbolIndexRecords := collectFuncInfoSymbolIndexRecords(records)
	if len(symbolIndexRecords) == 0 {
		symbolIndexPtr.SetInitializer(llvm.ConstPointerNull(symbolIndexPtr.GlobalValueType()))
		symbolIndexCount.SetInitializer(llvm.ConstInt(countType, 0, false))
		return
	}
	data, encodedCount := encodeFuncInfoSymbolIndex(llvmCtx, symbolIndexRecords, len(encoded.Records), !layout.IsNil())
	symbolIndexData := llvm.AddGlobal(mod, data.Type(), funcInfoSymbolIndexDataSymbol)
	symbolIndexData.SetInitializer(data)
	symbolIndexData.SetLinkage(llvm.PrivateLinkage)
	symbolIndexData.SetGlobalConstant(true)
	symbolIndexData.SetUnnamedAddr(true)
	symbolIndexData.SetAlignment(8)
	symbolIndexPtr.SetInitializer(symbolIndexData)
	symbolIndexCount.SetInitializer(llvm.ConstInt(countType, encodedCount, false))
}

func encodeFuncInfoSymbolIndex(ctx llvm.Context, records []pclnmap.SymbolIndexEntry, funcCount int, compact bool) (llvm.Value, uint64) {
	i64 := ctx.Int64Type()
	count := uint64(len(records))
	if compact && count != 0 && funcCount <= math.MaxUint16 {
		i16 := ctx.Int16Type()
		ids := make([]llvm.Value, len(records))
		indexes := make([]llvm.Value, len(records))
		for i, rec := range records {
			ids[i] = llvm.ConstInt(i64, rec.SymbolID, false)
			indexes[i] = llvm.ConstInt(i16, uint64(rec.FuncIndex), false)
		}
		return ctx.ConstStruct([]llvm.Value{llvm.ConstArray(i64, ids), llvm.ConstArray(i16, indexes)}, false), count | pclnpost.ShortSymbolIndexFlag
	}
	i32 := ctx.Int32Type()
	recordType := ctx.StructType([]llvm.Type{i64, i32}, false)
	values := make([]llvm.Value, len(records))
	for i, rec := range records {
		values[i] = llvm.ConstNamedStruct(recordType, []llvm.Value{
			llvm.ConstInt(i64, rec.SymbolID, false),
			llvm.ConstInt(i32, uint64(rec.FuncIndex), false),
		})
	}
	return llvm.ConstArray(recordType, values), count
}

type externalFuncInfoGlobals struct {
	tablePtr, pcLinePtr                       llvm.Value
	pcSiteStartPtr, pcSiteEndPtr              llvm.Value
	entryStartPtr, entryEndPtr                llvm.Value
	stringsPtr, stringOffsetsPtr, stringCount llvm.Value
	hashPtr, hashMask                         llvm.Value
	symbolIndexPtr, symbolIndexCount          llvm.Value
	count                                     llvm.Value
	pcLineCount                               llvm.Value
}

type externalFuncInfoTypes struct {
	i8, count                 llvm.Type
	entryRecord, pcSiteRecord llvm.Type
}

func initExternalFuncInfoGlobals(g externalFuncInfoGlobals, countType llvm.Type) {
	for _, ptr := range []llvm.Value{
		g.tablePtr, g.pcLinePtr, g.pcSiteStartPtr, g.pcSiteEndPtr,
		g.entryStartPtr, g.entryEndPtr,
		g.stringsPtr, g.stringOffsetsPtr, g.hashPtr, g.symbolIndexPtr,
	} {
		ptr.SetInitializer(llvm.ConstPointerNull(ptr.GlobalValueType()))
	}
	for _, count := range []llvm.Value{
		g.stringCount, g.hashMask, g.symbolIndexCount, g.count, g.pcLineCount,
	} {
		count.SetInitializer(llvm.ConstInt(countType, 0, false))
	}
}

func funcInfoPCLNData(ctx *context, records []funcInfoRecord, encoded buildfuncinfo.Table) *pclnmap.Data {
	return &pclnmap.Data{
		GOOS: ctx.buildConf.Goos, GOARCH: ctx.buildConf.Goarch,
		PointerSize: ctx.prog.PointerSize(), Table: encoded, SymbolIndex: collectFuncInfoSymbolIndexRecords(records),
	}
}

// emitExternalFuncInfoTable emits only writable runtime ABI globals, final-PC
// site boundaries and a post-link identity slot. The table payload is kept in
// the build context and serialized beside the linked executable; it is never
// materialized as LLVM constants in the executable.
func emitExternalFuncInfoTable(ctx *context, mod llvm.Module, records []funcInfoRecord, pcLines []pcLineRecord, g externalFuncInfoGlobals, typ externalFuncInfoTypes) {
	initExternalFuncInfoGlobals(g, typ.count)
	encoded, err := buildfuncinfo.EncodeWithPCLines(toFuncInfoRecords(records), toPCLineRecords(pcLines))
	if err != nil {
		panic(err)
	}
	ctx.pclnExternal = funcInfoPCLNData(ctx, records, encoded)

	identityType := llvm.ArrayType(typ.i8, 32)
	identity := llvm.AddGlobal(mod, identityType, pclnIdentitySymbol)
	if ctx.buildConf.Goarch == "wasm" {
		// Keep this slot initialized in the final data section, including
		// optimized links that omit trailing zero bytes. Post-link pairing
		// replaces its contents without moving code or debug offsets.
		values := make([]llvm.Value, 32)
		placeholder := wasmdebug.PCLNIdentityPlaceholder()
		for i, b := range placeholder {
			values[i] = llvm.ConstInt(typ.i8, uint64(b), false)
		}
		identity.SetInitializer(llvm.ConstArray(typ.i8, values))
	} else {
		identity.SetInitializer(llvm.ConstNull(identityType))
	}
	identity.SetAlignment(8)
	if ctx.buildConf.Goos == "darwin" {
		identity.SetSection("__DATA,__llgo_pid")
	} else {
		identity.SetSection("llgo_pclntab_id")
	}
	// Pure lib/c programs can link without the LLGo runtime, so nothing in
	// their live graph references the identity slot. Keep it through LTO and
	// linker GC: external mode still promises a paired sidecar even when the
	// program itself never calls a runtime symbolization API. llvm.used (rather
	// than llvm.compiler.used) also asks the native linker to retain the slot.
	pointerType := llvm.PointerType(typ.i8, 0)
	usedInit := llvm.ConstArray(pointerType, []llvm.Value{llvm.ConstBitCast(identity, pointerType)})
	used := llvm.AddGlobal(mod, usedInit.Type(), "llvm.used")
	used.SetInitializer(usedInit)
	used.SetLinkage(llvm.AppendingLinkage)
	used.SetSection("llvm.metadata")

	siteFormat := runtimeSiteObjectFormat(ctx)
	entrySiteInfo := runtimeEntrySiteSectionInfo(ctx)
	emitSites := shouldEmitRuntimeSites(ctx)
	emitPCSites := emitSites && len(encoded.PCLines) != 0
	emitEntrySites := shouldEmitRuntimeEntrySites(ctx) && len(encoded.Records) != 0
	emitRuntimeFuncInfoSites(mod, ctx.prog.PointerSize(), siteFormat, entrySiteInfo, emitPCSites, emitEntrySites)
	if emitPCSites {
		start, end := pcLineSiteSectionInfo.boundary(siteFormat)
		startGlobal := llvm.AddGlobal(mod, typ.pcSiteRecord, start)
		endGlobal := llvm.AddGlobal(mod, typ.pcSiteRecord, end)
		g.pcSiteStartPtr.SetInitializer(startGlobal)
		g.pcSiteEndPtr.SetInitializer(endGlobal)
	}
	if emitEntrySites {
		start, end := entrySiteInfo.boundary(siteFormat)
		startGlobal := llvm.AddGlobal(mod, typ.entryRecord, start)
		endGlobal := llvm.AddGlobal(mod, typ.entryRecord, end)
		g.entryStartPtr.SetInitializer(startGlobal)
		g.entryEndPtr.SetInitializer(endGlobal)
	}
}

func shouldEmitRuntimeELFSites(ctx *context) bool {
	return ctx != nil &&
		ctx.buildConf != nil &&
		ctx.buildConf.Goos == "linux" &&
		ctx.buildConf.Target == ""
}

func shouldEmitRuntimeMachOSites(ctx *context) bool {
	return ctx != nil &&
		ctx.buildConf != nil &&
		ctx.buildConf.Goos == "darwin" &&
		ctx.buildConf.Target == ""
}

func shouldEmitRuntimeCOFFSites(ctx *context) bool {
	return ctx != nil &&
		ctx.buildConf != nil &&
		ctx.buildConf.Goos == "windows" &&
		ctx.buildConf.Target == ""
}

type siteObjectFormat uint8

const (
	siteObjectUnsupported siteObjectFormat = iota
	siteObjectELF
	siteObjectMachO
	siteObjectCOFF
	siteObjectWasm
)

func runtimeSiteObjectFormat(ctx *context) siteObjectFormat {
	switch {
	case shouldEmitRuntimeELFSites(ctx):
		return siteObjectELF
	case shouldEmitRuntimeMachOSites(ctx):
		return siteObjectMachO
	case shouldEmitRuntimeCOFFSites(ctx):
		return siteObjectCOFF
	case shouldEmitRuntimeWasmSites(ctx):
		return siteObjectWasm
	default:
		return siteObjectUnsupported
	}
}

func shouldEmitRuntimeWasmSites(ctx *context) bool {
	return ctx != nil &&
		ctx.prog != nil &&
		ctx.prog.Target() != nil &&
		ctx.buildConf != nil &&
		ctx.buildConf.Goarch == "wasm" &&
		ctx.prog.Target().WasmFuncInfoEntries
}

// shouldEmitRuntimeSites reports whether the target object format has a
// DCE-safe section story for metadata site records. ELF uses SHF_LINK_ORDER
// associated sections (honored by --gc-sections). The ELF sections are also
// writable because shared libraries need dynamic relative relocations for the
// absolute pointers stored in each record. Mach-O uses live_support sections:
// under ld64/lld -dead_strip a live_support atom survives only if the atom it
// references (the anchor inside the function body) is live, which is the same
// records-follow-function semantics. COFF uses associative COMDAT sections,
// which follow the function section containing the anchor under /OPT:REF.
// Sites are additionally gated per Program (see Program.EnableFuncInfoSites).
func shouldEmitRuntimeSites(ctx *context) bool {
	if ctx != nil && ctx.linkRuntimeSites != nil {
		return *ctx.linkRuntimeSites
	}
	if ctx == nil || ctx.prog == nil || !ctx.prog.FuncInfoSitesEnabled() {
		return false
	}
	return runtimeSiteObjectFormat(ctx) != siteObjectUnsupported
}

// Entry-block inline assembly disturbs LLDB's initial lexical scope on Darwin.
// PC-line anchors carry no source location and remain safe with DWARF. External
// pclntab still needs final entry addresses to construct its sidecar. Embedded
// Darwin LTO executables collect them through a data-only symbol carrier.
func shouldEmitRuntimeEntrySites(ctx *context) bool {
	if !shouldEmitRuntimeSites(ctx) {
		return false
	}
	conf := ctx.buildConf
	return darwinSymbolEntries(ctx) || conf.Goos != "darwin" || conf.PCLNMode == PCLNExternal ||
		!shouldEmitDebugInfo(conf, &ctx.crossCompile)
}

func darwinSymbolEntries(ctx *context) bool {
	return ctx != nil && ctx.buildConf != nil && shouldEmitRuntimeSites(ctx) &&
		ctx.buildConf.Goos == "darwin" && ctx.buildConf.BuildMode == BuildModeExe &&
		ctx.buildConf.PCLNMode == PCLNEmbedded && ctx.buildConf.ltoEnabled() &&
		(ctx.buildConf.Goarch == "amd64" || ctx.buildConf.Goarch == "arm64") &&
		(shouldEmitDebugInfo(ctx.buildConf, &ctx.crossCompile) || hostedCompactPCLNProfile(ctx.buildConf)) &&
		os.Getenv("LLGO_PCLNPOST") != "0"
}

func emitSymbolEntryReserve(mod llvm.Module, info siteSectionInfo, count int) {
	ctx := mod.Context()
	ptr := llvm.PointerType(ctx.Int8Type(), 0)
	// The link phase grows this reservation if final text needs more buckets.
	bytes := llvm.ArrayType(ctx.Int8Type(), count*32+4096)
	typ := ctx.StructType([]llvm.Type{ctx.Int64Type(), ptr, bytes}, false)
	reserve := llvm.AddGlobal(mod, typ, "__llgo_funcinfo_entry_reserve")
	reserve.SetInitializer(ctx.ConstStruct([]llvm.Value{
		llvm.ConstInt(ctx.Int64Type(), pclnpost.SymbolEntryCarrierMagic, false),
		llvm.ConstBitCast(reserve, ptr), llvm.ConstNull(bytes),
	}, false))
	reserve.SetLinkage(llvm.PrivateLinkage)
	reserve.SetGlobalConstant(true)
	reserve.SetAlignment(8)
	reserve.SetSection(info.machO + ",regular,live_support")
	appendLLVMUsed(mod, reserve)
}

// siteSectionInfo names one metadata site section in each supported object format.
// Mach-O section names are capped at 16 characters, hence the short forms.
type siteSectionInfo struct {
	elf   string
	machO string
	coff  string
}

var (
	entrySiteSectionInfo        = siteSectionInfo{elf: "llgo_funcinfo_entry", machO: "__DATA,__llgo_fie", coff: ".llgofie"}
	compactEntrySiteSectionInfo = siteSectionInfo{elf: "llgo_funcinfo_entry", machO: "__LLGO,__llgo_fie", coff: ".llgofie"}
	pcLineSiteSectionInfo       = siteSectionInfo{elf: "llgo_pcline", machO: "__DATA,__llgo_pcl", coff: ".llgopcl"}
)

// runtimeEntrySiteSectionInfo isolates the disposable Mach-O carrier only when
// the linked image will actually pass through the embedded-executable rewrite.
// Cross-package LTO inlining can then produce a page-scale duplicate tail worth
// removing. The compact symbol-only reservation is sized during the relink,
// so it can share an existing __DATA page.
func runtimeEntrySiteSectionInfo(ctx *context) siteSectionInfo {
	if shouldCompactRuntimeMachOSites(ctx) {
		if darwinSymbolEntries(ctx) && hostedCompactPCLNProfile(ctx.buildConf) {
			return entrySiteSectionInfo
		}
		return compactEntrySiteSectionInfo
	}
	return entrySiteSectionInfo
}

func shouldCompactRuntimeMachOSites(ctx *context) bool {
	return shouldEmitRuntimeMachOSites(ctx) &&
		ctx.buildConf.BuildMode == BuildModeExe &&
		ctx.buildConf.PCLNMode == PCLNEmbedded &&
		ctx.buildConf.ltoEnabled()
}

func (s siteSectionInfo) push(format siteObjectFormat, anchor string) string {
	switch format {
	case siteObjectMachO:
		return ".pushsection " + s.machO + ",regular,live_support"
	case siteObjectCOFF:
		// '$' is an inline-asm escape, so '$$m' reaches the COFF assembler as
		// the '$m' subsection suffix used for lexicographic merging.
		return ".pushsection " + s.coff + "$$m,\"dr\",associative," + anchor
	default:
		// Inherit the containing function's section group, if any, so COMDAT
		// selection discards the entry record together with its code.
		return ".pushsection " + s.elf + ",\"awo?\",@progbits," + anchor
	}
}

// recordSymbol returns the extra label line each Mach-O record needs: the
// lowercase-l linker-private symbol splits the section into one atom per
// record, so -dead_strip can drop records individually, and the symbol itself
// is discarded at link time. ELF and COFF need nothing here.
func (s siteSectionInfo) recordSymbol(format siteObjectFormat, kind string) string {
	if format != siteObjectMachO {
		return ""
	}
	return "l_llgo_" + kind + "_rec_${:uid}:\n"
}

func (s siteSectionInfo) retain(format siteObjectFormat) string {
	if format == siteObjectMachO {
		return ".section " + s.machO + ",regular,live_support"
	}
	return ".section " + s.elf + ",\"awR\",@progbits"
}

// retainSymbol returns the label lines that pin the zero record under
// -dead_strip on Mach-O; nothing references the zero record, so it must be a
// no_dead_strip atom for the section (and its boundary symbols) to survive.
func (s siteSectionInfo) retainSymbol(format siteObjectFormat, kind string) string {
	if format != siteObjectMachO {
		return ""
	}
	sym := "l_llgo_" + kind + "_zero"
	return sym + ":\n.no_dead_strip " + sym + "\n"
}

// boundary returns the linker-synthesized section boundary symbols: ELF
// __start_/__stop_ for C-identifier section names, ld64 section$start$/
// section$end$ for Mach-O. COFF uses explicit $a/$z sentinels instead.
func (s siteSectionInfo) boundary(format siteObjectFormat) (start, end string) {
	if format == siteObjectMachO {
		base := strings.Replace(s.machO, ",", "$", 1)
		// The \x01 prefix makes LLVM emit the name verbatim. Without it the
		// Mach-O mangler prepends an underscore and the linker no longer
		// recognizes the exact section$start$SEG$SECT boundary spelling.
		return "\x01section$start$" + base, "\x01section$end$" + base
	}
	return "__start_" + s.elf, "__stop_" + s.elf
}

func siteAnchorLabel(format siteObjectFormat, kind string) string {
	if format == siteObjectMachO {
		// Mach-O assembler-local labels use the plain "L" prefix.
		return "Lllgo_" + kind + "_anchor_${:uid}"
	}
	return ".Lllgo_" + kind + "_anchor_${:uid}"
}

func emitRuntimeSiteBoundaries(mod llvm.Module, recordType llvm.Type, pointerSize int, format siteObjectFormat, info siteSectionInfo, coffStartName, coffEndName string) (start, end llvm.Value) {
	if format != siteObjectCOFF {
		startName, endName := info.boundary(format)
		return llvm.AddGlobal(mod, recordType, startName), llvm.AddGlobal(mod, recordType, endName)
	}
	emitSentinel := func(name, suffix string) llvm.Value {
		global := llvm.AddGlobal(mod, recordType, name)
		global.SetInitializer(llvm.ConstNull(recordType))
		global.SetLinkage(llvm.PrivateLinkage)
		global.SetGlobalConstant(true)
		global.SetAlignment(pointerSize)
		global.SetSection(info.coff + suffix)
		return global
	}
	// lld merges COFF $-subsections after sorting their suffixes. The start
	// sentinel is a zero record (ignored by the runtime); the end pointer names
	// the beginning of a second zero record and therefore excludes it.
	return emitSentinel(coffStartName, "$a"), emitSentinel(coffEndName, "$z")
}

func emitFuncInfoEntrySites(ctx *context, pkg llssa.Package) {
	if !shouldEmitRuntimeEntrySites(ctx) || darwinSymbolEntries(ctx) || pkg == nil || !ctx.prog.FuncInfoMetadataEnabled() {
		return
	}
	mod := pkg.Module()
	records := readFuncInfo(mod)
	if len(records) == 0 {
		return
	}
	symbolIDs := make(map[string]uint64, len(records))
	for _, rec := range records {
		if rec.symbol != "" {
			symbolIDs[rec.symbol] = funcInfoSymbolID(rec.symbol)
		}
	}
	if len(symbolIDs) == 0 {
		return
	}
	if runtimeSiteObjectFormat(ctx) == siteObjectWasm {
		emitWasmFuncInfoEntrySites(mod, symbolIDs)
		return
	}
	// This is LLGo's DCE-safe substitute for the function PC list that Go's
	// linker has while building pclntab. The inline-asm fragment lives in a
	// section tied to the function body (SHF_LINK_ORDER on ELF; live_support
	// on Mach-O), so dead functions do not leave stale entry records behind.
	// Compiler-generated wrappers and adapters participate through their own
	// ordinary funcinfo record; this path never classifies functions by their
	// lowering role or calling convention.
	// Runtime still sorts these final PCs before building the Go-style
	// findfunc bucket index, because LLVM IR generation does not know final
	// linked text order.
	//
	// Known limitation on native targets: LTO inlining duplicates these
	// body-local records into every inline site, bloating the section (~4x on
	// multipkg). Anchor records can attribute host PCs to the inlinee; exact
	// entry records repeat the original function's PC. The post-link analyzer
	// normalizes and deduplicates both forms when constructing the final ftab.
	// Without that rewrite, the runtime uses these raw records as fallback.
	// Data-global alternatives do not work with the current LLVM semantics:
	// !associated
	// affects only linker GC, so IR-level GlobalDCE deletes every record;
	// keeping records via llvm.compiler.used makes their function-address
	// initializers pin dead functions alive; and noduplicate on the asm call
	// blocks inlining outright.
	siteFormat := runtimeSiteObjectFormat(ctx)
	entrySiteInfo := runtimeEntrySiteSectionInfo(ctx)
	llvmCtx := mod.Context()
	builder := llvmCtx.NewBuilder()
	defer builder.Dispose()
	noArgsAsmType := llvm.FunctionType(llvmCtx.VoidType(), nil, false)
	ptrDirective := ".quad"
	align := "3"
	recordPadding := ""
	if ctx.prog.PointerSize() == 4 {
		ptrDirective = ".long"
		align = "2"
		if siteFormat == siteObjectCOFF {
			// The Windows C ABI aligns the following uint64 to offset 8. Keep
			// inline records identical to the natural LLVM struct used for the
			// COFF boundary sentinels and to the Windows/386 runtime declaration.
			recordPadding = ".long 0\n"
		}
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.BasicBlocksCount() == 0 {
			continue
		}
		symbol := fn.Name()
		symbolID := symbolIDs[symbol]
		if symbolID == 0 {
			continue
		}
		entry := fn.EntryBasicBlock()
		if entry.IsNil() {
			continue
		}
		first := entry.FirstInstruction()
		if first.IsNil() {
			builder.SetInsertPointAtEnd(entry)
		} else {
			builder.SetInsertPointBefore(first)
		}
		anchor := siteAnchorLabel(siteFormat, "funcinfo_entry")
		entryPC := anchor
		asmType := noArgsAsmType
		constraints := ""
		var args []llvm.Value
		if functionAddressTaken(fn) {
			// Function values need the true entry even when the link-phase table
			// rewrite is disabled. An inline-asm anchor follows the prologue and
			// can misattribute an entry PC, notably on byte-aligned amd64.
			// Address-taken functions already have address uses, so their body-local
			// record can carry the true entry without keeping a dead function live.
			entryPC = "${0:c}"
			asmType = llvm.FunctionType(llvmCtx.VoidType(), []llvm.Type{fn.Type()}, false)
			constraints = "X"
			args = []llvm.Value{fn}
		}
		instruction := anchor + ":\n" +
			entrySiteInfo.push(siteFormat, anchor) + "\n" +
			".p2align " + align + "\n" +
			entrySiteInfo.recordSymbol(siteFormat, "funcinfo_entry") +
			ptrDirective + " " + entryPC + "\n" +
			recordPadding +
			".quad " + uint64Hex(symbolID) + "\n" +
			".popsection"
		asm := llvm.InlineAsm(asmType, instruction, constraints, true, false, llvm.InlineAsmDialectATT, false)
		builder.CreateCall(asmType, asm, args, "")
	}
}

// emitWasmFuncInfoEntrySites records table indices for functions whose address
// is already used by the program. WebAssembly has no native text address or
// dladdr lookup; a function value is represented by its indirect-function
// table index instead. Restricting the table to functions that were already
// address-taken preserves GlobalDCE while making reflect.Value.Pointer usable
// with runtime.FuncForPC, as it is in the Go wasm runtime.
func emitWasmFuncInfoEntrySites(mod llvm.Module, symbolIDs map[string]uint64) {
	ctx := mod.Context()
	ptrType := llvm.PointerType(ctx.Int8Type(), 0)
	recordType := ctx.StructType([]llvm.Type{ptrType, ctx.Int64Type()}, false)
	values := make([]llvm.Value, 0)
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.BasicBlocksCount() == 0 || !functionAddressTaken(fn) {
			continue
		}
		symbolID := symbolIDs[fn.Name()]
		if symbolID == 0 {
			continue
		}
		values = append(values, llvm.ConstNamedStruct(recordType, []llvm.Value{
			llvm.ConstBitCast(fn, ptrType),
			llvm.ConstInt(ctx.Int64Type(), symbolID, false),
		}))
	}
	if len(values) == 0 {
		return
	}
	arrayType := llvm.ArrayType(recordType, len(values))
	data := llvm.AddGlobal(mod, arrayType, "__llgo_wasm_funcinfo_entries")
	data.SetInitializer(llvm.ConstArray(recordType, values))
	data.SetLinkage(llvm.PrivateLinkage)
	data.SetGlobalConstant(true)
	data.SetSection(entrySiteSectionInfo.elf)
	data.SetAlignment(8)
	appendLLVMUsed(mod, data)
}

func appendLLVMUsed(mod llvm.Module, value llvm.Value) {
	ptrType := llvm.PointerType(mod.Context().Int8Type(), 0)
	values := []llvm.Value{llvm.ConstBitCast(value, ptrType)}
	if used := mod.NamedGlobal("llvm.used"); !used.IsNil() {
		if init := used.Initializer(); !init.IsNil() {
			for i, n := 0, init.OperandsCount(); i < n; i++ {
				values = append(values, llvm.ConstBitCast(init.Operand(i), ptrType))
			}
		}
		used.EraseFromParentAsGlobal()
	}
	init := llvm.ConstArray(ptrType, values)
	used := llvm.AddGlobal(mod, init.Type(), "llvm.used")
	used.SetInitializer(init)
	used.SetLinkage(llvm.AppendingLinkage)
	used.SetSection("llvm.metadata")
}

func functionAddressTaken(fn llvm.Value) bool {
	for use := fn.FirstUse(); !use.IsNil(); use = use.NextUse() {
		user := use.User()
		if (!user.IsACallInst().IsNil() || !user.IsAInvokeInst().IsNil()) && user.CalledValue() == fn {
			continue
		}
		return true
	}
	return false
}

func funcInfoSymbolID(symbol string) uint64 {
	const (
		offset = uint64(14695981039346656037)
		prime  = uint64(1099511628211)
	)
	h := offset
	for i := 0; i < len(symbol); i++ {
		h ^= uint64(symbol[i])
		h *= prime
	}
	if h == 0 {
		return 1
	}
	return h
}

func uint64Hex(v uint64) string {
	const hexdigits = "0123456789abcdef"
	var buf [18]byte
	buf[0] = '0'
	buf[1] = 'x'
	for i := len(buf) - 1; i >= 2; i-- {
		buf[i] = hexdigits[v&0xf]
		v >>= 4
	}
	return string(buf[:])
}

// emitRuntimeFuncInfoSites emits one zero record per used site section so the
// section always exists and the linker-synthesized boundary symbols resolve
// even when no package contributed records. Runtime skips zero records.
// funcInfoMetaRecordMagic marks the entry-section meta record consumed by
// internal/pclnpost ("LLGOMET1" little-endian).
const funcInfoMetaRecordMagic = uint64(0x3154454D4F474C4C)

func emitRuntimeFuncInfoSites(mod llvm.Module, pointerSize int, format siteObjectFormat, entrySiteInfo siteSectionInfo, pcSite bool, entrySite bool) {
	if !pcSite && !entrySite {
		return
	}
	if format == siteObjectWasm {
		ctx := mod.Context()
		ptrType := llvm.PointerType(ctx.Int8Type(), 0)
		recordType := ctx.StructType([]llvm.Type{ptrType, ctx.Int64Type()}, false)
		if entrySite {
			zero := llvm.AddGlobal(mod, recordType, "__llgo_wasm_funcinfo_zero")
			zero.SetInitializer(llvm.ConstNull(recordType))
			zero.SetLinkage(llvm.PrivateLinkage)
			zero.SetGlobalConstant(true)
			zero.SetSection(entrySiteInfo.elf)
			zero.SetAlignment(8)
			appendLLVMUsed(mod, zero)
		}
		return
	}
	// COFF boundaries are ordinary LLVM globals in $a/$z subsections. The
	// associative $m records are emitted in function bodies, so no module-level
	// carrier or pclnpost metadata is needed on Windows.
	if format == siteObjectCOFF {
		return
	}
	ptrDirective := ".quad"
	align := "3"
	if pointerSize == 4 {
		ptrDirective = ".long"
		align = "2"
	}
	var asm strings.Builder
	writeZeroRecord := func(info siteSectionInfo, kind string) {
		asm.WriteString(info.retain(format) + "\n")
		asm.WriteString(".p2align " + align + "\n")
		asm.WriteString(info.retainSymbol(format, kind))
		asm.WriteString(ptrDirective + " 0\n")
		asm.WriteString(".quad 0\n")
	}
	if pcSite {
		writeZeroRecord(pcLineSiteSectionInfo, "pcline")
	}
	if entrySite {
		writeZeroRecord(entrySiteInfo, "funcinfo_entry")
		// Meta records for the link-phase tool: relocations carrying the
		// addresses of the symbol-index pointer global and its count global.
		// Relocations are resolved by the linker regardless of what LTO
		// internalization does to the symbol table, which is what keeps this
		// reachable in +LTO binaries. The runtime skips all three rows: the
		// first has pc==0 and the other two have symbolID==0.
		idxSym, cntSym := funcInfoSymbolIndexSymbol, funcInfoSymbolIndexCountSymbol
		if format == siteObjectMachO {
			idxSym, cntSym = "_"+idxSym, "_"+cntSym
		}
		asm.WriteString(ptrDirective + " 0\n")
		asm.WriteString(".quad " + uint64Hex(funcInfoMetaRecordMagic) + "\n")
		asm.WriteString(ptrDirective + " " + idxSym + "\n")
		asm.WriteString(".quad 0\n")
		asm.WriteString(ptrDirective + " " + cntSym + "\n")
		asm.WriteString(".quad 0\n")
	}
	mod.SetInlineAsm(asm.String())
}

func toFuncInfoRecords(records []funcInfoRecord) []buildfuncinfo.Record {
	out := make([]buildfuncinfo.Record, len(records))
	for i, rec := range records {
		out[i] = buildfuncinfo.Record{
			Symbol: rec.symbol,
			Name:   rec.name,
			File:   rec.file,
			Line:   rec.line,
			Column: rec.column,
			Flags:  rec.flags,
		}
	}
	return out
}

func toPCLineRecords(records []pcLineRecord) []buildfuncinfo.PCLineRecord {
	out := make([]buildfuncinfo.PCLineRecord, len(records))
	for i, rec := range records {
		out[i] = buildfuncinfo.PCLineRecord{
			ID:     rec.id,
			Symbol: rec.symbol,
			File:   rec.file,
			Line:   rec.line,
			Column: rec.column,
		}
	}
	return out
}
