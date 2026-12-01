// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	gllvm "github.com/xgo-dev/llvm"
)

// These objects are inputs to the native link. Preserve their paths as well as
// their bytes: the Darwin debug map records the archive containing each object.
func (c *context) cacheNativeLinkInputs() bool {
	conf := c.buildConf
	return cacheEnabled() && useInMemoryNativeCodegenConf(conf) && !conf.CheckLLFiles && !conf.ForceRebuild && conf.ModuleHook == nil
}

func cachedEntryObject(ctx *context, exportFile string, pkg llvmgen.Package) (string, error) {
	target := ctx.prog.Target()
	config, _ := json.Marshal([]any{"entry-v1", env.Version(), ctx.buildConf.CompilerHash, gllvm.Version, target, target.Spec(), ctx.buildConf.ltoMode()})
	bitcode := gllvm.WriteBitcodeToMemoryBuffer(pkg.Module())
	key := digestBytes(append(config, []byte(digestBytes(bitcode.Bytes()))...))
	bitcode.Dispose()
	path := filepath.Join(ctx.ensureCacheManager().root, "link-inputs", key+".o")
	exists := func() bool {
		st, err := os.Stat(path)
		return err == nil && st.Mode().IsRegular() && st.Size() > 0
	}
	if exists() {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return exportObjectInMemory(ctx, "entry_main", exportFile, pkg)
	}
	lock, err := cachelock.Acquire(path + ".lock")
	if err != nil {
		return exportObjectInMemory(ctx, "entry_main", exportFile, pkg)
	}
	defer cachelock.Release(lock)
	if exists() {
		return path, nil
	}
	buf, kind, err := emitObjectToMemoryBuffer(ctx.buildConf, ctx.prog, pkg.Module())
	if err != nil {
		return "", err
	}
	defer buf.Dispose()
	if err := writeFileImmutableBytes(path, buf.Bytes()); err != nil {
		return writeObjectBufferToFile(ctx, "entry_main", exportFile, buf, kind)
	}
	return path, nil
}

func stableMainArchive(ctx *context, archive string) (string, error) {
	sum, err := digestFile(archive)
	if err != nil {
		return "", err
	}
	path := filepath.Join(ctx.ensureCacheManager().root, "link-inputs", sum+".a")
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		return path, nil
	}
	// normalizeToArchive staged the archive on the cache volume. A hard link
	// publishes it without recopying the object bytes or changing the timestamp
	// of an already-published debug-map input.
	if err := os.Link(archive, path); err == nil {
		return path, nil
	} else if os.IsExist(err) {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return path, nil
		}
	}
	if err := copyFileImmutable(archive, path); err != nil {
		return archive, nil
	}
	return path, nil
}
