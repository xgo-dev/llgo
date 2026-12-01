// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package packages

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

const metadataGraphVersion = 1

type serializedPackageMetadata struct {
	ID              string            `json:"id"`
	Name            string            `json:"name,omitempty"`
	PkgPath         string            `json:"pkg_path,omitempty"`
	Dir             string            `json:"dir,omitempty"`
	GoFiles         []string          `json:"go_files,omitempty"`
	CompiledGoFiles []string          `json:"compiled_go_files,omitempty"`
	OtherFiles      []string          `json:"other_files,omitempty"`
	EmbedFiles      []string          `json:"embed_files,omitempty"`
	EmbedPatterns   []string          `json:"embed_patterns,omitempty"`
	IgnoredFiles    []string          `json:"ignored_files,omitempty"`
	ExportFile      string            `json:"export_file,omitempty"`
	Imports         map[string]string `json:"imports,omitempty"`
	HasImportsMap   bool              `json:"has_imports_map,omitempty"`
	Module          *Module           `json:"module,omitempty"`
	Target          string            `json:"target,omitempty"`
	ForTest         string            `json:"for_test,omitempty"`
}

type serializedMetadataGraph struct {
	Version  int                         `json:"version"`
	Roots    []string                    `json:"roots"`
	Packages []serializedPackageMetadata `json:"packages"`
}

// MarshalMetadataGraph serializes the metadata-only package graph reachable
// from initial into deterministic JSON suitable for caching and reloading with
// LoadExWithPreloadedMetadata. Appended llgoFiles are stripped from
// CompiledGoFiles so reloading does not duplicate source-patch files. Graphs
// containing package errors are rejected.
func MarshalMetadataGraph(initial []*Package, llgoFiles map[string][]string) ([]byte, error) {
	if len(initial) == 0 {
		return nil, fmt.Errorf("empty package graph")
	}
	roots := make([]string, 0, len(initial))
	for _, pkg := range initial {
		if pkg == nil || pkg.ID == "" {
			return nil, fmt.Errorf("invalid root package")
		}
		roots = append(roots, pkg.ID)
	}

	var pkgs []serializedPackageMetadata
	var invalidErr error
	Visit(initial, func(p *Package) bool {
		if invalidErr != nil {
			return false
		}
		if len(p.Errors) > 0 {
			invalidErr = fmt.Errorf("package %s has metadata errors", p.ID)
			return false
		}
		var imps map[string]string
		if len(p.Imports) > 0 {
			imps = make(map[string]string, len(p.Imports))
			for path, dep := range p.Imports {
				if dep == nil || dep.ID == "" {
					invalidErr = fmt.Errorf("package %s has nil import %q", p.ID, path)
					return false
				}
				imps[path] = dep.ID
			}
		}
		compiled := slices.Clone(p.CompiledGoFiles)
		if patches := llgoFiles[p.PkgPath]; len(patches) > 0 && len(compiled) > 0 {
			filtered := compiled[:0]
			for _, f := range compiled {
				if !slices.Contains(patches, f) {
					filtered = append(filtered, f)
				}
			}
			compiled = filtered
		}
		pkgs = append(pkgs, serializedPackageMetadata{
			ID:              p.ID,
			Name:            p.Name,
			PkgPath:         p.PkgPath,
			Dir:             p.Dir,
			GoFiles:         slices.Clone(p.GoFiles),
			CompiledGoFiles: compiled,
			OtherFiles:      slices.Clone(p.OtherFiles),
			EmbedFiles:      slices.Clone(p.EmbedFiles),
			EmbedPatterns:   slices.Clone(p.EmbedPatterns),
			IgnoredFiles:    slices.Clone(p.IgnoredFiles),
			ExportFile:      p.ExportFile,
			Imports:         imps,
			HasImportsMap:   p.Imports != nil,
			Module:          p.Module,
			Target:          p.Target,
			ForTest:         p.ForTest,
		})
		return true
	}, nil)
	if invalidErr != nil {
		return nil, invalidErr
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ID < pkgs[j].ID })
	return json.Marshal(serializedMetadataGraph{
		Version:  metadataGraphVersion,
		Roots:    roots,
		Packages: pkgs,
	})
}

// UnmarshalMetadataGraph reconstructs a metadata-only package graph previously
// produced by MarshalMetadataGraph.
func UnmarshalMetadataGraph(data []byte) ([]*Package, error) {
	var raw serializedMetadataGraph
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw.Version != metadataGraphVersion || len(raw.Roots) == 0 || len(raw.Packages) == 0 {
		return nil, fmt.Errorf("invalid metadata graph version %d", raw.Version)
	}
	byID := make(map[string]*Package, len(raw.Packages))
	for _, entry := range raw.Packages {
		if entry.ID == "" {
			return nil, fmt.Errorf("empty package ID in metadata graph")
		}
		p := &Package{
			ID:              entry.ID,
			Name:            entry.Name,
			PkgPath:         entry.PkgPath,
			Dir:             entry.Dir,
			GoFiles:         entry.GoFiles,
			CompiledGoFiles: entry.CompiledGoFiles,
			OtherFiles:      entry.OtherFiles,
			EmbedFiles:      entry.EmbedFiles,
			EmbedPatterns:   entry.EmbedPatterns,
			IgnoredFiles:    entry.IgnoredFiles,
			ExportFile:      entry.ExportFile,
			Module:          entry.Module,
			Target:          entry.Target,
			ForTest:         entry.ForTest,
		}
		if entry.HasImportsMap {
			p.Imports = make(map[string]*Package, len(entry.Imports))
		}
		byID[p.ID] = p
	}
	for _, entry := range raw.Packages {
		p := byID[entry.ID]
		for path, depID := range entry.Imports {
			dep := byID[depID]
			if dep == nil {
				return nil, fmt.Errorf("unresolved import %q -> %q in %s", path, depID, entry.ID)
			}
			p.Imports[path] = dep
		}
	}
	initial := make([]*Package, 0, len(raw.Roots))
	for _, id := range raw.Roots {
		root := byID[id]
		if root == nil {
			return nil, fmt.Errorf("unresolved root %q in metadata graph", id)
		}
		initial = append(initial, root)
	}
	return initial, nil
}
