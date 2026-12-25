package llvm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
)

func optLevelFlag(level backend.OptLevel) (string, error) {
	switch level {
	case backend.OptO0:
		return "-O0", nil
	case backend.OptO1:
		return "-O1", nil
	case backend.OptO2:
		return "-O2", nil
	case backend.OptO3:
		return "-O3", nil
	case backend.OptOs:
		return "-Os", nil
	case backend.OptOz:
		return "-Oz", nil
	default:
		return "", fmt.Errorf("llvm: unknown OptLevel %d", level)
	}
}

func (b *Backend) buildClangBaseArgs(rt resolvedTarget, opts backend.Options) ([]string, error) {
	optFlag, err := optLevelFlag(opts.OptLevel)
	if err != nil {
		return nil, err
	}

	args := []string{
		"-x", "ir",
		optFlag,
		"-target", rt.triple,
		"-Wno-override-module",
	}

	if opts.DebugInfo {
		args = append(args, "-g")
	}
	if opts.Race {
		args = append(args, "-fsanitize=thread")
	}
	if opts.ASan {
		args = append(args, "-fsanitize=address")
	}

	switch pgo := strings.TrimSpace(opts.LLVMPGO); pgo {
	case "", "off":
	case "generate":
		args = append(args, "-fprofile-generate")
	default:
		args = append(args, "-fprofile-use="+pgo)
	}

	if rt.isELF {
		args = append(args, "-ffunction-sections", "-fdata-sections")
	}
	if !rt.isWasm {
		switch strings.ToLower(strings.TrimSpace(rt.relocModel)) {
		case "pic":
			args = append(args, "-fPIC")
		case "static":
			args = append(args, "-fno-PIC")
		}
	}
	if cm := strings.TrimSpace(rt.codeModel); cm != "" {
		args = append(args, "-mcmodel="+cm)
	}
	if rt.isEmbedded && !rt.isELF {
		args = append(args, "-ffunction-sections", "-fdata-sections")
	}
	if abi := strings.TrimSpace(rt.targetABI); abi != "" {
		args = append(args, "-mabi="+abi)
	}

	args = append(args, b.extraArgs...)
	return args, nil
}

func (b *Backend) compileWithClang(irText string, rt resolvedTarget, opts backend.Options) (obj []byte, bc []byte, err error) {
	if b.clangPath == "" {
		return nil, nil, errors.New("llvm: clang toolchain not found (set Config.ClangPath or install clang on PATH)")
	}
	if !b.clangIsApple && b.clangMajor > 0 && b.clangMajor < 16 {
		return nil, nil, fmt.Errorf("llvm: unsupported clang major version %d (%q); minimum supported LLVM major is 16", b.clangMajor, b.clangVersion)
	}

	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		return nil, nil, err
	}

	tmpDir, err := os.MkdirTemp(b.tempDir, "llgo-llvm-*")
	if err != nil {
		return nil, nil, fmt.Errorf("llvm: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if opts.EmitObject {
		outPath := filepath.Join(tmpDir, "out.o")
		args := make([]string, 0, len(baseArgs)+4)
		args = append(args, baseArgs...)
		args = append(args, "-c", "-o", outPath, "-")
		if err := b.runClang(args, irText); err != nil {
			return nil, nil, err
		}
		obj, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled object: %w", err)
		}
	}

	if opts.EmitBitcode {
		outPath := filepath.Join(tmpDir, "out.bc")
		args := make([]string, 0, len(baseArgs)+5)
		args = append(args, baseArgs...)
		args = append(args, "-c", "-emit-llvm", "-o", outPath, "-")
		if err := b.runClang(args, irText); err != nil {
			return nil, nil, err
		}
		bc, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled bitcode: %w", err)
		}
	}

	return obj, bc, nil
}

func (b *Backend) runClang(args []string, irText string) error {
	cmd := exec.Command(b.clangPath, args...)
	cmd.Stdin = strings.NewReader(irText)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("llvm: clang failed (%w):\n%s", err, msg)
		}
		return fmt.Errorf("llvm: clang failed: %w", err)
	}
	return nil
}
