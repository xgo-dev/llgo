// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"fmt"
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/cmd/compiler/frontcache"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
)

type frontendABIType struct {
	Name string
	Type int
}

type frontendCExport struct {
	GoName, CName string
	Signature     int
}

// frontendLinkExport carries the metadata previously recovered by lowering a
// dependency again even when its archive was cached. The snapshot contains no
// LLVM-owned pointers and is validated against that exact archive's inputs.
type frontendLinkExport struct {
	NeedABI                 int
	MethodIndexes           []int
	MethodNames, ABISymbols []string
	Types                   frontcache.TypeGraph
	ABI                     []frontendABIType
	LocalExports            bool
	CExports                []frontendCExport
}

func (f *frontendCache) exportLink(snapshot *packageLinkSnapshot) (*frontendLinkExport, error) {
	index := frontcache.NewTypes(f.ids, f.ctx.progSSA.Fset)
	graph := frontcache.NewSummaryTypeGraph(index, f.ctx.progSSA.Fset, f.packages)
	result := &frontendLinkExport{NeedABI: snapshot.needAbiInit, LocalExports: snapshot.hasLocalExports}
	for key := range snapshot.methodByIndex {
		result.MethodIndexes = append(result.MethodIndexes, key)
	}
	for key := range snapshot.methodByName {
		result.MethodNames = append(result.MethodNames, key)
	}
	for key := range snapshot.abiSymbols {
		result.ABISymbols = append(result.ABISymbols, key)
	}
	sort.Ints(result.MethodIndexes)
	sort.Strings(result.MethodNames)
	sort.Strings(result.ABISymbols)
	for _, info := range snapshot.abiTypes {
		if _, owned := snapshot.abiSymbols[info.Name]; owned && info.Raw != nil {
			result.ABI = append(result.ABI, frontendABIType{Name: info.Name, Type: graph.Add(info.Raw)})
		}
	}
	for _, export := range snapshot.cExports {
		ref := -1
		if export.sig != nil {
			ref = graph.Add(export.sig)
		}
		result.CExports = append(result.CExports, frontendCExport{export.goName, export.cName, ref})
	}
	result.Types = *graph
	return result, nil
}

type frontendPosSnapshot struct {
	fset  *token.FileSet
	base  int
	first map[string]*token.File
	dups  map[string][]*token.File
}

type frontendPosCache struct {
	mu   sync.RWMutex
	snap *frontendPosSnapshot
}

func (c *frontendPosCache) snapshot(fset *token.FileSet) *frontendPosSnapshot {
	if fset == nil {
		return nil
	}
	base := fset.Base()
	c.mu.RLock()
	snap := c.snap
	c.mu.RUnlock()
	if snap != nil && snap.fset == fset && snap.base == base {
		return snap
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snap != nil && c.snap.fset == fset && c.snap.base == base {
		return c.snap
	}
	first := make(map[string]*token.File)
	var dups map[string][]*token.File
	fset.Iterate(func(file *token.File) bool {
		name := file.Name()
		if _, exists := first[name]; !exists {
			first[name] = file
		} else {
			if dups == nil {
				dups = make(map[string][]*token.File)
			}
			dups[name] = append(dups[name], file)
		}
		return true
	})
	snap = &frontendPosSnapshot{fset: fset, base: base, first: first, dups: dups}
	c.snap = snap
	return snap
}

func (c *frontendPosCache) lookup(fset *token.FileSet, key string) token.Pos {
	if fset == nil || key == "" {
		return token.NoPos
	}
	colon := strings.LastIndexByte(key, ':')
	if colon < 0 {
		return token.NoPos
	}
	offset, err := strconv.Atoi(key[colon+1:])
	if err != nil || offset < 0 {
		return token.NoPos
	}
	snap := c.snapshot(fset)
	if snap == nil {
		return token.NoPos
	}
	name := key[:colon]
	if file := snap.first[name]; file != nil {
		if offset <= file.Size() {
			return file.Pos(offset)
		}
		for _, dup := range snap.dups[name] {
			if offset <= dup.Size() {
				return dup.Pos(offset)
			}
		}
	}
	return token.NoPos
}

func (c *context) frontendPosition(fset *token.FileSet) func(string) token.Pos {
	return func(key string) token.Pos {
		return c.posCache.lookup(fset, key)
	}
}

func (f *frontendCache) position(key string) token.Pos {
	return f.ctx.posCache.lookup(f.ctx.progSSA.Fset, key)
}

func frontendPosition(fset *token.FileSet) func(string) token.Pos {
	var cache frontendPosCache
	return func(key string) token.Pos {
		return cache.lookup(fset, key)
	}
}

func (f *frontendCache) importLink(data *frontendLinkExport) (*packageLinkSnapshot, error) {
	if data == nil {
		return nil, fmt.Errorf("missing cached link export")
	}
	result := &packageLinkSnapshot{needAbiInit: data.NeedABI, hasLocalExports: data.LocalExports,
		methodByIndex: make(map[int]none), methodByName: make(map[string]none), abiSymbols: make(map[string]none)}
	for _, key := range data.MethodIndexes {
		if key < 0 {
			return nil, fmt.Errorf("invalid cached method index")
		}
		result.methodByIndex[key] = none{}
	}
	for _, key := range data.MethodNames {
		result.methodByName[key] = none{}
	}
	for _, key := range data.ABISymbols {
		result.abiSymbols[key] = none{}
	}
	importer := &frontcache.TypeImporter{Graph: &data.Types, Packages: f.packages, Existing: f.types, Position: f.position}
	for _, info := range data.ABI {
		typ, err := importer.Import(info.Type)
		if err != nil || info.Name == "" {
			return nil, fmt.Errorf("invalid cached ABI type %s: %v", info.Name, err)
		}
		result.abiTypes = append(result.abiTypes, llvmgen.AbiTypeInfo{Name: info.Name, Raw: typ})
	}
	for _, export := range data.CExports {
		if export.Signature == -1 && export.GoName != "" && export.CName != "" {
			result.cExports = append(result.cExports, cExport{goName: export.GoName, cName: export.CName})
			continue
		}
		typ, err := importer.Import(export.Signature)
		sig, ok := typ.(*types.Signature)
		if err != nil || !ok || export.GoName == "" || export.CName == "" {
			return nil, fmt.Errorf("invalid cached C export %s: %v", export.GoName, err)
		}
		result.cExports = append(result.cExports, cExport{export.GoName, export.CName, sig})
	}
	return result, nil
}
