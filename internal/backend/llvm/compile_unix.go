//go:build unix

package llvm

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// configureCompileAsmProc isolates the clang driver and any child -cc1
// subprocesses in their own process group so context cancellation or timeout
// terminates the entire group rather than leaving an orphaned -cc1 behind.
func configureCompileAsmProc(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
