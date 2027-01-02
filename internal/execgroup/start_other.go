//go:build !windows

package execgroup

import "os/exec"

// StartWorker starts a compiler that waits for work on stdin. The caller
// must call release after cmd.Wait.
func StartWorker(cmd *exec.Cmd) (release func(), err error) {
	ConfigureTool(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}
