//go:build llgo && !freestanding && !((darwin || linux) && (arm64 || amd64) && !(embedded && sched_none))

package runtime

// Non-Unix-64 stub for the frame-pointer Callers fast path; callers fall back
// to platform unwinding (ehBacktraceWithFP).
//
//go:noinline
func rtCallersFastFP(skip int, pc []uintptr) (int, bool) {
	_, _ = skip, pc
	return 0, false
}
