//go:build unix

package execgroup

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Start runs a CommandContext in a separate process group. On success
// the caller must call release after cmd.Wait.
func Start(cmd *exec.Cmd) (release func(), err error) {
	configure(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

func configure(cmd *exec.Cmd) {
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
