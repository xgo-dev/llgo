//go:build !unix

package llvm

import "os/exec"

func configureCompileAsmProc(cmd *exec.Cmd) {}
