package llvm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (b *Backend) compileObjectWithPCLN(irText string, cgu *lir.CGU, rt resolvedTarget, opts backend.Options) ([]byte, error) {
	if b.clangPath == "" {
		return nil, errors.New("llvm: clang toolchain not found (set Config.ClangPath or install clang on PATH)")
	}
	if !b.clangIsApple && b.clangMajor > 0 && b.clangMajor < 16 {
		return nil, fmt.Errorf("llvm: unsupported clang major version %d (%q); minimum supported LLVM major is 16", b.clangMajor, b.clangVersion)
	}

	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp(b.tempDir, "llgo-llvm-pcln-*")
	if err != nil {
		return nil, fmt.Errorf("llvm: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	asmPath := filepath.Join(tmpDir, "out.s")
	tmpObjPath := filepath.Join(tmpDir, "tmp.o")
	finalObjPath := filepath.Join(tmpDir, "out.o")

	// 1. Optimize and lower LLVM IR -> native assembly (preserving exact !dbg DWARF),
	// reusing the direct clang -cc1 fast path when eligible.
	allowCC1 := b.canUseDirectCC1(opts)
	if err := b.compileArtifactMode(baseArgs, artifactAsm, asmPath, irText, allowCC1); err != nil {
		return nil, err
	}

	// 2. Assemble tmp.o to obtain exact machine-code PC offsets and DWARF inline trees.
	asmArgs := b.buildClangAsmArgs(rt)
	tmpAsmArgs := append(append([]string(nil), asmArgs...), "-c", "-o", tmpObjPath, asmPath)
	if err := b.runCommand(b.clangPath, tmpAsmArgs, ""); err != nil {
		return nil, err
	}

	// 3. Extract per-function pclntab records via Go's stdlib debug/{macho,elf,pe,dwarf}.
	funcs, err := extractPCLNFromObject(tmpObjPath, rt, cgu)
	if err != nil {
		return nil, err
	}
	if len(funcs) == 0 && opts.DebugInfo {
		return os.ReadFile(tmpObjPath)
	}

	rawAsm, err := os.ReadFile(asmPath)
	if err != nil {
		return nil, fmt.Errorf("llvm: read intermediate assembly: %w", err)
	}
	asmText := string(rawAsm)
	if !opts.DebugInfo {
		asmText = stripDebugSectionsFromAsm(asmText)
	}
	if pclnAsm := formatPCLNAsm(rt, funcs); pclnAsm != "" {
		asmText += pclnAsm
	}

	finalAsmPath := filepath.Join(tmpDir, "final.s")
	if err := os.WriteFile(finalAsmPath, []byte(asmText), 0o600); err != nil {
		return nil, fmt.Errorf("llvm: write final assembly: %w", err)
	}

	// 4. Assemble final.s -> out.o (same .text bytes, plus dead-strippable .llgo_pcln).
	finalArgs := append(append([]string(nil), asmArgs...), "-c", "-o", finalObjPath, finalAsmPath)
	if err := b.runCommand(b.clangPath, finalArgs, ""); err != nil {
		return nil, err
	}
	obj, err := os.ReadFile(finalObjPath)
	if err != nil {
		return nil, fmt.Errorf("llvm: read compiled object: %w", err)
	}
	return obj, nil
}

func (b *Backend) buildClangAsmArgs(rt resolvedTarget) []string {
	args := []string{
		"-x", "assembler",
		"-target", rt.triple,
	}
	if abi := strings.TrimSpace(rt.targetABI); abi != "" {
		args = append(args, "-mabi="+abi)
	}
	return args
}
