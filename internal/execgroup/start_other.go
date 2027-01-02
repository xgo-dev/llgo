//go:build !unix && !windows

package execgroup

import "os/exec"

// Start retains CommandContext's direct cancellation on other systems.
func Start(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {}, nil
}
