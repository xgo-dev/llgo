// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/lto"
)

const nativeThinLTOCachePolicy = "prune_after=168h:cache_size_bytes=1g"

// LLD owns validation and pruning of these backend objects. Both link passes
// (including embedded PCLN finalization) can use the same directory.
func nativeThinLTOCacheArgs(ctx *context, args []string) []string {
	conf := ctx.buildConf
	if conf.ltoMode() != lto.Thin || !cacheEnabled() || conf.ForceRebuild || conf.Target != "" || ctx.crossCompile.Toolchain.Driver != crosscompile.DriverFlavorClangGNU {
		return nil
	}
	// Inspect the effective selection, including external-driver flags. A
	// response file may override the linker or contain its own cache option.
	lld := false
	explicitPolicy := false
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-fuse-ld="):
			lld = a == "-fuse-ld=lld"
		case a == "-fuse-ld" || a == "--ld-path" || strings.HasPrefix(a, "--ld-path="):
			return nil
		}
		for _, opt := range strings.Split(strings.TrimPrefix(a, "-Wl,"), ",") {
			// Clang accepts both comma-separated -Wl arguments and individual
			// -Xlinker arguments. A forwarded plugin cache-dir has its own token.
			opt = strings.ToLower(strings.TrimLeft(opt, "-/"))
			if strings.HasPrefix(opt, "@") || strings.HasPrefix(opt, "plugin-opt=cache-dir=") {
				return nil
			}
			key, _, _ := strings.Cut(opt, "=")
			option, _, _ := strings.Cut(key, ":")
			switch option {
			case "cache_path_lto", "thinlto-cache-dir", "lldltocache", "cache-dir":
				return nil
			case "thinlto-cache-policy", "lldltocachepolicy", "prune_interval_lto", "prune_after_lto", "max_relative_cache_size_lto":
				explicitPolicy = true
			}
		}
	}
	if !lld {
		return nil
	}
	dir := filepath.Join(ctx.ensureCacheManager().root, "thinlto", sanitizeComponent(ctx.targetTriple()))
	var flags []string
	policyFlag := "--thinlto-cache-policy=" + nativeThinLTOCachePolicy
	switch ctx.crossCompile.Toolchain.Linker {
	case crosscompile.LinkerFlavorMachO:
		flags = []string{"-Xlinker", "-cache_path_lto", "-Xlinker", dir}
	case crosscompile.LinkerFlavorELFLLD, crosscompile.LinkerFlavorMinGWLLD:
		flags = []string{"-Xlinker", "--thinlto-cache-dir=" + dir}
	case crosscompile.LinkerFlavorCOFFLLD:
		flags = []string{"-Xlinker", "/lldltocache:" + dir}
		policyFlag = "/lldltocachepolicy:" + nativeThinLTOCachePolicy
	default:
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil
	}
	if !explicitPolicy {
		flags = append(flags, "-Xlinker", policyFlag)
	}
	return flags
}
