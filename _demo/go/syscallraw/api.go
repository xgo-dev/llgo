package main

import (
	"fmt"
	"syscall"
)

func printSyscallError(prefix string, err error) {
	if err == nil {
		return
	}
	if errno, ok := err.(syscall.Errno); ok {
		fmt.Printf("%s: errno=%d\n", prefix, errno)
		return
	}
	fmt.Printf("%s: error\n", prefix)
}

// Preserve the portable syscall wrapper calls next to the raw syscall owner.
// On Windows /etc/hosts is expected to take the original error path.
func verifySyscallAPI() {
	fmt.Printf("pid=%d\n", syscall.Getpid())
	if workingDirectory, err := syscall.Getwd(); err != nil {
		printSyscallError("getwd", err)
	} else {
		fmt.Printf("cwd=%s\n", workingDirectory)
	}

	fd, err := syscall.Open("/etc/hosts", 0, 0)
	if err != nil {
		printSyscallError("open /etc/hosts", err)
		return
	}
	defer syscall.Close(fd)

	var buffer [128]byte
	count, err := syscall.Read(fd, buffer[:])
	if err != nil {
		printSyscallError("read /etc/hosts", err)
		return
	}
	fmt.Printf("read=%d\n", count)
	if count > 0 {
		fmt.Printf("head: %s\n", string(buffer[:count]))
	}
}
