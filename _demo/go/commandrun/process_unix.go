//go:build !windows

package main

/*
#include <unistd.h>

static int llgo_demo_execlp_echo(void) {
	return execlp("echo", "echo", "LLGO_C_EXECLP_OK", (char *)0);
}
*/
import "C"

import (
	"os"
	"os/exec"
	"syscall"
)

func echoPath() string {
	path, err := exec.LookPath("echo")
	if err != nil {
		panic(err)
	}
	return path
}

func runCExecChild() {
	if C.llgo_demo_execlp_echo() == -1 {
		panic("C execlp failed")
	}
}

func runGoExecChild() {
	if err := syscall.Exec(echoPath(), []string{"echo", goExecOutput}, os.Environ()); err != nil {
		panic(err)
	}
}
