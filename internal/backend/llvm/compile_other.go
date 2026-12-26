//go:build !unix

package llvm

import "os/exec"

// configureCompileAsmProc is a no-op on Windows and other non-Unix targets:
// cmd.WaitDelay still bounds Wait on cancellation, while process-group
// termination of child -cc1 processes is Unix-only.
func configureCompileAsmProc(cmd *exec.Cmd) {}
