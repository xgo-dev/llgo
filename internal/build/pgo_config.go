// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.
// See LICENSE for details.

package build

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llvm"
)

// llvmProfile is shared read-only by the parent invocation and its package
// workers, fallback builds and initial groups.
type llvmProfile struct {
	Generate bool
	Path     string // private snapshot of the indexed input, for profile use
	Digest   string

	clangRoot  string // selected program module root, used only for native source profile names
	testOutput string // training test default when LLVM_PROFILE_FILE is unset
}

func supportedPGOTarget(goos, goarch string) bool {
	return goos == "linux" && goarch == "amd64" || goos == "darwin" && goarch == "arm64"
}

func prepareLLVMProfile(conf *Config, dir string) (*llvmProfile, error) {
	switch {
	case conf.Target != "":
		return nil, fmt.Errorf("-llvmpgo requires a native target (selected -target=%s)", conf.Target)
	case conf.Mode == ModeGen:
		return nil, errors.New("-llvmpgo requires an executable build; LLVM IR generation was selected")
	case conf.ForceEspClang:
		return nil, errors.New("-llvmpgo requires the native Clang toolchain (-force-espclang was selected)")
	case conf.BuildMode != BuildModeExe:
		return nil, fmt.Errorf("-llvmpgo requires -buildmode=exe (selected %s)", conf.BuildMode)
	}
	for _, tag := range strings.Fields(strings.ReplaceAll(conf.Tags, ",", " ")) {
		if tag == "baremetal" || tag == "wasm" {
			return nil, fmt.Errorf("-llvmpgo requires a hosted target (selected build tag %q)", tag)
		}
	}
	if !supportedPGOTarget(conf.Goos, conf.Goarch) || conf.Goos != runtime.GOOS || conf.Goarch != runtime.GOARCH {
		return nil, fmt.Errorf("-llvmpgo requires a native linux/amd64 or darwin/arm64 executable (selected %s/%s on %s/%s)", conf.Goos, conf.Goarch, runtime.GOOS, runtime.GOARCH)
	}
	if err := llvm.CheckIRPGOAvailable(); err != nil {
		return nil, err
	}
	if conf.LLVMPGO == "generate" {
		pgo := &llvmProfile{Generate: true}
		if conf.Mode == ModeTest && !conf.CompileOnly && os.Getenv("LLVM_PROFILE_FILE") == "" {
			pattern, err := filepath.Abs(filepath.Join(dir, "llgo-%m-%p.profraw"))
			if err != nil {
				return nil, err
			}
			pgo.testOutput = pattern
		}
		return pgo, nil
	}

	path := resolvePath(dir, conf.LLVMPGO)
	input, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open -llvmpgo input: %w", err)
	}
	defer input.Close()
	file, err := os.CreateTemp("", "llgo-*.profdata")
	if err != nil {
		return nil, fmt.Errorf("create LLVM profile snapshot: %w", err)
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hash), input)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		os.Remove(file.Name())
		return nil, fmt.Errorf("snapshot LLVM profile %q: %w", path, err)
	}
	if err := llvm.ValidateIRPGOProfile(file.Name()); err != nil {
		os.Remove(file.Name())
		return nil, fmt.Errorf("read -llvmpgo input %q: %w", path, err)
	}
	return &llvmProfile{Path: file.Name(), Digest: hex.EncodeToString(hash.Sum(nil))}, nil
}
