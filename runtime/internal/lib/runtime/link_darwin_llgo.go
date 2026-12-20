//go:build darwin

package runtime

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
)

// os.Executable (darwin) expects runtime to populate os.executablePath.
// Upstream Go runtime sets this during startup.
//
//go:linkname executablePath os.executablePath
var executablePath string

//go:linkname os_runtime_args os.runtime_args
func os_runtime_args() []string {
	argc := int(c.Argc)
	if argc <= 0 {
		return nil
	}
	if c.Argv == nil {
		return nil
	}
	args := make([]string, 0, argc)
	for i := 0; i < argc; i++ {
		p := c.Index(c.Argv, i)
		if p == nil {
			break
		}
		args = append(args, c.GoString(p))
	}
	if executablePath == "" {
		// Darwin puts the executable path in the first Apple vector entry,
		// after argv, envv, and their terminating nil pointers.
		n := argc + 1
		for c.Index(c.Argv, n) != nil {
			n++
		}
		if p := c.Index(c.Argv, n+1); p != nil {
			executablePath = c.GoString(p)
			const prefix = "executable_path="
			if len(executablePath) >= len(prefix) && executablePath[:len(prefix)] == prefix {
				executablePath = executablePath[len(prefix):]
			}
		}
		if executablePath == "" && len(args) > 0 {
			executablePath = args[0]
		}
	}
	return args
}

//go:linkname c_environ C.environ
var c_environ **c.Char

//go:linkname syscall_runtime_envs syscall.runtime_envs
func syscall_runtime_envs() []string {
	var out []string
	for p := c_environ; p != nil && *p != nil; p = c.Advance(p, 1) {
		out = append(out, c.GoString(*p))
	}
	return out
}

// Setenv and Unsetenv use dynamic AllocaCStr buffers. Keep both on the
// native stack even when a GODEBUG change calls the update callback.
//
//llgo:nocoro
//go:linkname syscall_runtimeSetenv syscall.runtimeSetenv
func syscall_runtimeSetenv(key, value string) {
	cliteos.Setenv(c.AllocaCStr(key), c.AllocaCStr(value), 1)
	if key == "GODEBUG" {
		godebugEnvChanged(value)
	}
}

//llgo:nocoro
//go:linkname syscall_runtimeUnsetenv syscall.runtimeUnsetenv
func syscall_runtimeUnsetenv(key string) {
	cliteos.Unsetenv(c.AllocaCStr(key))
	if key == "GODEBUG" {
		godebugEnvChanged("")
	}
}

//go:linkname os_beforeExit os.runtime_beforeExit
func os_beforeExit(exitCode int) {
	runCoverageExitHook(exitCode)
}

//go:linkname os_sigpipe os.sigpipe
func os_sigpipe() { signalPipe() }

//go:linkname c_getpagesize C.getpagesize
func c_getpagesize() c.Int

//go:linkname syscall_Getpagesize syscall.Getpagesize
func syscall_Getpagesize() int {
	return int(c_getpagesize())
}

//go:linkname syscall_Exit syscall.Exit
//go:nosplit
func syscall_Exit(code int) {
	cliteos.Exit(c.Int(code))
}

//go:linkname syscall_runtime_BeforeFork syscall.runtime_BeforeFork
func syscall_runtime_BeforeFork() {}

//go:linkname syscall_runtime_AfterFork syscall.runtime_AfterFork
func syscall_runtime_AfterFork() {}

//go:linkname syscall_runtime_AfterForkInChild syscall.runtime_AfterForkInChild
func syscall_runtime_AfterForkInChild() {}

//go:linkname syscall_runtime_BeforeExec syscall.runtime_BeforeExec
func syscall_runtime_BeforeExec() {}

//go:linkname syscall_runtime_AfterExec syscall.runtime_AfterExec
func syscall_runtime_AfterExec() {}

func fcntl(fd int32, cmd int32, arg int32) (int32, int32) {
	r := cliteos.Fcntl(c.Int(fd), c.Int(cmd), c.Int(arg))
	if r == -1 {
		return -1, int32(cliteos.Errno())
	}
	return int32(r), 0
}
