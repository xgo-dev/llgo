// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
)

// Auxiliary inputs consumed by the assembler, the clock or a conditional
// header probe cannot be certified by a list of headers read by clang.
func nativeSourceDigest(files []depfileStat, contents map[string][]byte) string {
	h := sha256.New()
	for _, f := range files {
		for _, needle := range []string{".incbin", ".include", "__TIME__", "__DATE__", "__TIMESTAMP__", "__has_include", "#embed"} {
			if bytes.Contains(contents[f.Path], []byte(needle)) {
				return ""
			}
		}
		fmt.Fprintf(h, "%s\x00%s\x00", f.Path, f.Hash)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Only cache single-output compilations. Options such as profile-use,
// assembler response files, plugins, modules and split DWARF have extra
// file inputs or outputs beyond the package's preprocessor dependency graph.
func standaloneNativeObject(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, "__TIME__") || strings.Contains(arg, "__DATE__") || strings.Contains(arg, "__TIMESTAMP__") {
			return false
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-x", "-target", "-isysroot", "-isystem", "-iquote", "-I", "-D", "-U":
			i++
			if i == len(args) {
				return false
			}
		case "-Qunused-arguments", "-fno-omit-frame-pointer", "-fdata-sections", "-ffunction-sections", "-pthread", "-fPIC", "-fpic", "-g", "-gcodeview", "-flto", "-flto=thin", "-flto=full", "-fno-lto", "-fwhole-program-vtables", "-fvirtual-function-elimination", "-O0", "-O1", "-O2", "-O3", "-Os", "-Oz":
		default:
			if !(strings.HasPrefix(a, "-I") || strings.HasPrefix(a, "-D") || strings.HasPrefix(a, "-U") || strings.HasPrefix(a, "-Wno-") || strings.HasPrefix(a, "-std=") || strings.HasPrefix(a, "-gdwarf-") || strings.HasPrefix(a, "--sysroot=") || strings.HasPrefix(a, "--target=")) {
				return false
			}
		}
	}
	return true
}

func nativeObjectPath(ctx *context, input llgoFileInput, cmd *clang.Cmd, effective []string) string {
	// Driver overrides can inject additional inputs or outputs after clang has
	// parsed the command line visible to the build.
	if lookupPreprocessEnv(cmd.Env, "CCC_OVERRIDE_OPTIONS") != "" {
		return ""
	}
	_, overlaid := ctx.buildConf.Overlay[input.path]
	if ctx.sourceDigests == nil || !cacheEnabled() || ctx.buildConf.ForceRebuild || ctx.buildConf.GenLL || overlaid || !standaloneNativeObject(effective) {
		return ""
	}
	switch filepath.Ext(input.path) {
	case ".c", ".cc", ".cpp", ".cxx", ".C", ".m", ".mm":
	default:
		return ""
	}
	tool, err := exec.LookPath(cmd.Executable())
	if err != nil || !filepath.IsAbs(tool) {
		return ""
	}
	switch strings.TrimSuffix(filepath.Base(tool), ".exe") {
	case "clang", "clang++":
	default:
		return ""
	}
	key := nativeInputKey(ctx, input.path, cmd, effective)
	if _, err := digestLLGoFileInputs(ctx, []llgoFileInput{input}, ctx.buildConf.Overlay); err != nil {
		return ""
	}
	ctx.llgoFileHashMu.RLock()
	source, pp := ctx.nativeObjectSources[key], ctx.llgoFileHashCache[key]
	ctx.llgoFileHashMu.RUnlock()
	if source == "" || pp == "" {
		return ""
	}
	driver, err := ctx.sourceDigests.hash(tool, nil)
	if err != nil {
		return ""
	}
	hash := digestBytes([]byte(strings.Join([]string{"native-object-v1", key.path, key.compilerArgs, key.envIdentity, source, pp, tool, driver}, "\x00")))
	return filepath.Join(ctx.ensureCacheManager().root, "native-objects", hash+".o")
}

// The archive builder owns and removes its private output. The immutable copy
// remains owned by the cache even if the package subsequently fails.
func compileNativeObject(path, out string, compile func() error) error {
	if path == "" {
		return compile()
	}
	if err := copyFileAtomic(path, out); err == nil {
		return nil
	}
	lock, err := cachelock.Acquire(path + ".lock")
	if err != nil {
		return compile()
	}
	defer cachelock.Release(lock)
	if err := copyFileAtomic(path, out); err == nil {
		return nil
	}
	if err := compile(); err != nil {
		return err
	}
	_ = copyFileImmutable(out, path)
	return nil
}

func nativeInputKey(ctx *context, path string, cmd *clang.Cmd, args []string) llgoFileHashKey {
	workDir := cmd.Dir
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	return llgoFileHashKey{path: path, compilerArgs: strings.Join(args, "\x00"), envIdentity: depfileEnvIdentity(ctx, workDir, cmd.Env, args)}
}
