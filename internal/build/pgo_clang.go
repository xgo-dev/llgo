// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.
// See LICENSE for details.

package build

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/packages"
	"github.com/xgo-dev/llvm"
)

var pgoClangVersion = regexp.MustCompile(`\bclang version ([0-9]+)\.`)

// Only the native 64-bit Linux ABIs can supply this build's profile runtime.
var pgoLinuxDriverTarget = regexp.MustCompile(`(?m)^Target: (x86_64-[a-zA-Z0-9_]+-linux-(?:gnu|musl))\r?$`)

func configurePGOClang(commands commandEnv, export *crosscompile.Export, generate bool) error {
	// Clang and its profile runtime must agree with the LLVM version writing
	// the Go counters and reading the indexed profile. Probe wrappers too.
	type driver struct {
		program string
		args    []string
	}
	drivers := []driver{{export.CC, export.CCArgs}, {export.CXX, export.CXXArgs}}
	if generate {
		drivers = append(drivers, driver{export.Linker, export.LinkerArgs})
	}
	major, _, _ := strings.Cut(llvm.Version, ".")
	var version []byte
	for _, d := range drivers {
		if d.program == "" {
			continue
		}
		args := append(slices.Clone(d.args), "--version")
		out, err := commands.configure(exec.Command(d.program, args...)).CombinedOutput()
		if err != nil {
			return fmt.Errorf("-llvmpgo: query Clang driver %q: %w: %s", d.program, err, strings.TrimSpace(string(out)))
		}
		match := pgoClangVersion.FindStringSubmatch(string(out))
		if len(match) == 0 || match[1] != major {
			first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
			return fmt.Errorf("-llvmpgo requires a Clang %s driver; %q reported %q", major, d.program, first)
		}
		version = out
	}
	// The last configured driver above is the training linker (-extld, CXX,
	// then CC in order of precedence). For a native x86_64 Linux link, use
	// its target when locating compiler-rt. Fedora installs the profile archive
	// under x86_64-redhat-linux-gnu. Keep any later user-supplied target flags.
	if generate && len(export.LDFLAGS) >= 2 && export.LDFLAGS[0] == "-target" && export.LDFLAGS[1] == "x86_64-unknown-linux-gnu" {
		if target := pgoLinuxDriverTarget.FindSubmatch(version); target != nil {
			export.LDFLAGS[1] = string(target[1])
		}
	}
	return nil
}

// Use one root for the whole program. Local profiles can move with the main
// module; independent module roots keep their full identities so two native
// libraries with identical file and function names cannot alias in one build.
func pgoClangSourceRoot(initial []*packages.Package) string {
	if len(initial) == 0 || initial[0].Module == nil {
		return ""
	}
	root := initial[0].Module.Dir
	for _, pkg := range initial[1:] {
		if pkg.Module == nil || pkg.Module.Dir != root {
			return ""
		}
	}
	return root
}

func (p *llvmProfile) clangMacro() string {
	if p.Generate {
		return "__LLVM_INSTR_PROFILE_GENERATE"
	}
	return "__LLVM_INSTR_PROFILE_USE"
}

func (p *llvmProfile) clangSourceFlags(file, generatedRoot, language string) []string {
	switch language {
	case "", "none":
		switch strings.ToLower(filepath.Ext(file)) {
		case ".c", ".m", ".mm", ".cc", ".cpp", ".cxx", ".c++", ".i", ".ii", ".mi", ".mii":
		default:
			return nil
		}
	case "c", "c++", "objective-c", "objective-c++", "cpp-output", "c++-cpp-output", "objective-c-cpp-output", "objective-c++-cpp-output":
	default:
		return nil
	}
	flags := []string{"-fprofile-use=" + p.Path}
	if p.Generate {
		flags = []string{"-fprofile-generate", "-fprofile-update=atomic"}
	}
	root := p.clangRoot
	if generatedRoot != "" {
		root = generatedRoot
	}
	if root != "" && strings.HasPrefix(file, root+string(filepath.Separator)) {
		flags = append(flags, pgoClangStripFlag(root)...)
	}
	return flags
}

// LLVM strips a count of separators from the physical input path when naming
// static functions. This changes instrumented names without changing Clang's
// preprocessing, macros, includes or debug source paths.
func pgoClangStripFlag(root string) []string {
	strip := strings.Count(filepath.Clean(root), string(filepath.Separator)) + 1
	return []string{"-mllvm", "-static-func-strip-dirname-prefix=" + strconv.Itoa(strip)}
}
