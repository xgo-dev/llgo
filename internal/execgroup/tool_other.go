//go:build !unix

package execgroup

import "os/exec"

// ConfigureTool retains CommandContext cancellation for a standalone tool.
// Unlike a worker, a tool may spawn children as soon as it starts.
func ConfigureTool(cmd *exec.Cmd) {}
