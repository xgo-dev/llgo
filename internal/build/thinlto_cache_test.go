// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/lto"
)

func TestNativeThinLTOCacheArgs(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	root := filepath.Join(t.TempDir(), "cache with,comma")
	ctx := &context{buildConf: &Config{LTO: lto.Thin, Goos: "linux", Goarch: "amd64"}, cacheManager: &cacheManager{root: root}}
	ctx.crossCompile.Toolchain.Driver = crosscompile.DriverFlavorClangGNU
	dir := filepath.Join(root, "thinlto", "amd64-linux")
	policy := "--thinlto-cache-policy=" + nativeThinLTOCachePolicy
	for _, test := range []struct {
		flavor crosscompile.LinkerFlavor
		want   []string
	}{
		{crosscompile.LinkerFlavorMachO, []string{"-Xlinker", "-cache_path_lto", "-Xlinker", dir, "-Xlinker", policy}},
		{crosscompile.LinkerFlavorELFLLD, []string{"-Xlinker", "--thinlto-cache-dir=" + dir, "-Xlinker", policy}},
		{crosscompile.LinkerFlavorMinGWLLD, []string{"-Xlinker", "--thinlto-cache-dir=" + dir, "-Xlinker", policy}},
		{crosscompile.LinkerFlavorCOFFLLD, []string{"-Xlinker", "/lldltocache:" + dir, "-Xlinker", "/lldltocachepolicy:" + nativeThinLTOCachePolicy}},
	} {
		ctx.crossCompile.Toolchain.Linker = test.flavor
		if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); !slices.Equal(got, test.want) {
			t.Errorf("%s: got %q, want %q", test.flavor, got, test.want)
		}
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("cache directory: %v", err)
	}
	for _, a := range [][]string{
		{"-fuse-ld=bfd"},
		{"-Xlinker", "-cache_path_lto", "-Xlinker", "elsewhere"},
		{"-Wl,--thinlto-cache-dir=elsewhere"},
		{"-Xlinker", "-thinlto-cache-dir=elsewhere"},
		{"-Wl,-plugin-opt=cache-dir=elsewhere"},
		{"-Wl,-plugin-opt,cache-dir=elsewhere"},
		{"-Xlinker", "-plugin-opt", "-Xlinker", "cache-dir=elsewhere"},
		{"-Wl,/LLDLTOCACHE:elsewhere"},
		{"-Wl,@opts"},
		{"--ld-path=/usr/bin/ld"},
	} {
		if got := nativeThinLTOCacheArgs(ctx, append([]string{"-fuse-ld=lld"}, a...)); len(got) > 0 {
			t.Errorf("overrode %v with %v", a, got)
		}
	}
	ctx.crossCompile.Toolchain.Linker = crosscompile.LinkerFlavorELFLLD
	got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld", "-Wl,-thinlto-cache-policy=prune_after=1h"})
	if want := []string{"-Xlinker", "--thinlto-cache-dir=" + dir}; !slices.Equal(got, want) {
		t.Errorf("overrode explicit cache pruning policy: got %q, want %q", got, want)
	}

	for _, mode := range []lto.Mode{lto.Off, lto.Full} {
		ctx.buildConf.LTO = mode
		if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); len(got) > 0 {
			t.Errorf("%v produced %q", mode, got)
		}
	}
	ctx.buildConf.LTO = lto.Thin
	ctx.buildConf.ForceRebuild = true
	if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); len(got) > 0 {
		t.Errorf("-a produced %q", got)
	}
	ctx.buildConf.ForceRebuild = false
	ctx.crossCompile.Toolchain.Linker = "unknown"
	if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); len(got) != 0 {
		t.Fatalf("unknown linker received %q", got)
	}
	ctx.crossCompile.Toolchain.Linker = crosscompile.LinkerFlavorELFLLD
	file := filepath.Join(t.TempDir(), "ordinary-file")
	if err := os.WriteFile(file, nil, 0644); err != nil {
		t.Fatal(err)
	}
	ctx.cacheManager.root = file
	if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); len(got) != 0 {
		t.Fatalf("unavailable cache directory produced %q", got)
	}
	ctx.cacheManager.root = root
	t.Setenv(llgoBuildCache, "off")
	if got := nativeThinLTOCacheArgs(ctx, []string{"-fuse-ld=lld"}); len(got) > 0 {
		t.Errorf("cache off produced %q", got)
	}
}
