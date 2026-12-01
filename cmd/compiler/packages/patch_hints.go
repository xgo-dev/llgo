// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package packages

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/types"
)

// LoadWithPatchHints batches previously required standard-library patch imports
// with a single local package query. go/packages rediscovers every input. Only
// imports referenced by the current patches are attached to the package graph.
func LoadWithPatchHints(dedup Deduper, sizes func(types.Sizes, string, string) types.Sizes, cfg *Config, lang string, overlay map[string][]byte, hints []string, patterns ...string) ([]*Package, []string, error) {
	driver := MetadataConfig(dedup, cfg)
	if driver.Tests || len(patterns) != 1 || !(patterns[0] == "." || strings.HasPrefix(patterns[0], "./")) || strings.Contains(patterns[0], "...") || strings.HasSuffix(patterns[0], ".go") {
		roots, err := LoadExWithSourceOverlay(dedup, sizes, cfg, lang, overlay, patterns...)
		return roots, nil, err
	}
	var extra []string
	goroot := environmentValue(driver.Env, "GOROOT")
	if goroot != "" && environmentValue(driver.Env, "GOPACKAGESDRIVER") != "off" {
		if _, err := exec.LookPath("gopackagesdriver"); err == nil || environmentValue(driver.Env, "GOPACKAGESDRIVER") != "" {
			goroot = ""
		}
	}
	for _, path := range hints {
		if goroot != "" && standardPatchPath(path) {
			if st, err := os.Stat(filepath.Join(goroot, "src", filepath.FromSlash(path))); err == nil && st.IsDir() {
				extra = append(extra, path)
			}
		}
	}
	var roots []*Package
	available := map[string]*Package{}
	if len(extra) > 0 {
		all, err := LoadMetadata(&driver, slices.Concat(patterns, extra)...)
		dir, _ := filepath.Abs(filepath.Join(driver.Dir, patterns[0]))
		if err == nil {
			for _, p := range all {
				if samePackageDir(p.Dir, dir) {
					roots = append(roots, p)
				}
				if p.ID == p.PkgPath && len(p.Errors) == 0 {
					available[p.ID] = p
				}
			}
		}
	}
	if len(roots) != 1 {
		var err error
		roots, err = LoadMetadata(&driver, patterns...)
		if err != nil {
			return nil, nil, err
		}
		clear(available)
	}
	var used []string
	load := func(c *Config, paths ...string) ([]*Package, error) {
		var found []*Package
		for _, path := range paths {
			if standardPatchPath(path) {
				used = append(used, path)
			}
			if p := available[path]; p != nil {
				found = append(found, p)
			}
		}
		if len(found) == len(paths) {
			return found, nil
		}
		return LoadMetadata(c, paths...)
	}
	roots, err := finishMetadataLoad(dedup, sizes, cfg, lang, overlay, roots, load)
	slices.Sort(used)
	return roots, slices.Compact(used), err
}

func standardPatchPath(path string) bool {
	return fs.ValidPath(path) && path != "." && !strings.HasPrefix(path, "-") && !strings.ContainsAny(path, ".:\\@= \t\r\n")
}

func samePackageDir(a, b string) bool {
	if a == b {
		return true
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}
