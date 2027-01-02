package execgroup

import (
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	setJobInfo   = kernel32.NewProc("SetInformationJobObject")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
)

// Match the Windows JOBOBJECT_EXTENDED_LIMIT_INFORMATION layout. In the
// basic limits prefix, SchedulingClass is padded to 8 bytes on 32-bit hosts.
type jobLimits struct {
	timeLimits           [2]int64
	flags                uint32
	workingSet           [2]uintptr
	activeProcesses      uint32
	affinity             uintptr
	priority, scheduling uint32
	_                    [8 - unsafe.Sizeof(uintptr(0))]byte
	ioCounters           [6]uint64
	memoryLimits         [4]uintptr
}

func setKillOnClose(job uintptr) bool {
	const (
		extendedLimitInformation = 9
		killOnJobClose           = 0x2000
	)
	limits := jobLimits{flags: killOnJobClose}
	ok, _, _ := setJobInfo.Call(job, extendedLimitInformation, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
	return ok != 0
}

// StartWorker associates the process with a private job. The compiler waits for
// its request on stdin, so descendants start only after assignment. Hosts
// that prohibit nested jobs retain CommandContext's original cancellation.
func StartWorker(cmd *exec.Cmd) (release func(), err error) {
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
		// Even an abrupt driver exit must stop the worker and its tools.
		if !setKillOnClose(h) {
			syscall.CloseHandle(syscall.Handle(h))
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
