//go:build unix

package execgroup

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ConfigureTool makes cancellation terminate a tool's entire process group.
func ConfigureTool(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		// Probe via os.Process.Signal(0) first so os.Process's synchronized
		// reaped-PID guard catches an already-reaped child without racing on
		// cmd.ProcessState; a tiny window remains before the negative-PGID kill.
		if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
			if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
