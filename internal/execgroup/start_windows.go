package execgroup

import (
	"os/exec"
	"syscall"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
)

// Start associates the process with a private job. The compiler waits for
// its request on stdin, so descendants start only after assignment. Hosts
// that prohibit nested jobs retain CommandContext's original cancellation.
func Start(cmd *exec.Cmd) (release func(), err error) {
	var job uintptr
	ready := make(chan struct{})
	defer close(ready)
	cancel := cmd.Cancel
	cmd.Cancel = func() error {
		// cmd.Start starts watching the context before we can use WithHandle.
		<-ready
		if job != 0 {
			if ok, _, _ := terminateJob.Call(job, 1); ok != 0 {
				return nil
			}
		}
		return cancel()
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	_ = cmd.Process.WithHandle(func(process uintptr) {
		h, _, _ := createJob.Call(0, 0)
		if h == 0 {
			return
		}
		if ok, _, _ := assignJob.Call(h, process); ok == 0 {
			syscall.CloseHandle(syscall.Handle(h))
			return
		}
		job = h
	})
	return func() {
		if job != 0 {
			syscall.CloseHandle(syscall.Handle(job))
		}
	}, nil
}
