//go:build windows

package stacktrace

const tracebackPlatform = "windows"

func AllThreadsControlled() bool { return false }
