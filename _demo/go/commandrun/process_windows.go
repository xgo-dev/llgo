//go:build windows

package main

/*
#include <process.h>

static intptr_t llgo_demo_execlp_echo(void) {
	return _execlp("cmd.exe", "cmd.exe", "/d", "/c", "echo LLGO_C_EXECLP_OK", (char *)0);
}
*/
import "C"

import (
	"os"
	"os/exec"
)

func runCExecChild() {
	if C.llgo_demo_execlp_echo() == -1 {
		panic("C _execlp failed")
	}
}

// syscall.Exec is not available on Windows. Keep the same controlled-child
// contract there while the Unix source exercises the Go process-replacement
// syscall itself.
func runGoExecChild() {
	command := exec.Command("cmd.exe", "/d", "/c", "echo", goExecOutput)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		panic(err)
	}
	os.Exit(0)
}
