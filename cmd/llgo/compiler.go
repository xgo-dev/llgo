package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/dag"
)

// Execution mode is a CLI choice. It must not enter the semantic build
// configuration used for target resolution or cache keys.
type compilerMode string

const (
	modeInProcess compilerMode = "inprocess"
	modeExec      compilerMode = "exec"
)

func (m *compilerMode) bind(fs *flag.FlagSet) {
	*m = modeInProcess
	fs.Func("compiler-mode", "execute compiler actions inprocess (default) or via exec", func(value string) error {
		switch compilerMode(value) {
		case modeInProcess, modeExec:
			*m = compilerMode(value)
			return nil
		default:
			return fmt.Errorf("unsupported -compiler-mode %q (expected inprocess or exec)", value)
		}
	})
}

func (m compilerMode) client() (compiler.Compiler, error) {
	if m != modeExec {
		return nil, nil // The driver and package tool provide their own local compiler.
	}
	path, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate llgo for compiler actions: %w", err)
	}
	return &compiler.Exec{Path: path, Args: []string{"tool", "compile", "-action"}}, nil
}

// The private action entry point reserves stdout for framed results. Only
// actions that need machine code or LLVM IR should initialize the backend.
func serveCompilerAction(stderr io.Writer) int {
	err := compiler.Serve(context.Background(), os.Stdin, os.Stdout, compilerBackend)
	if err != nil {
		fmt.Fprintf(stderr, "llgo tool compile: %v\n", err)
		return 1
	}
	return 0
}

func compilerBackend() (backend.Backend, error) {
	return llvm.New(llvm.Config{})
}

func replayCompilerAction(fs *flag.FlagSet, fl toolCompileFlags, stderr io.Writer) int {
	invalid := ""
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "replay", "emit", "o", "compiler-mode":
		default:
			invalid = f.Name
		}
	})
	if invalid != "" || fs.NArg() != 0 || fl.output == "" {
		fmt.Fprintln(stderr, "usage: llgo tool compile -replay manifest.json [-compiler-mode=inprocess|exec] [-emit=package|plan|llvm] -o file")
		return 2
	}
	cc, err := fl.compilerMode.client()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if cc != nil {
		defer cc.Close()
	}
	if err := dag.Replay(context.Background(), cc, compilerBackend, fl.replay, fl.emit, fl.output); err != nil {
		fmt.Fprintf(stderr, "llgo tool compile: %v\n", err)
		return 1
	}
	return 0
}
