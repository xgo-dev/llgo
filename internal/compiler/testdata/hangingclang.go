// A clang stand-in for TestExecCancelEmit. Keep a connection open so the
// test can tell when this process exits, independently of the compiler.
package main

import (
	"fmt"
	"net"
	"os"
	"slices"
	"time"
)

func main() {
	if slices.Contains(os.Args, "--version") {
		fmt.Println("clang version 23.0.0")
		return
	}
	i := slices.Index(os.Args, "-o")
	if i < 0 || i+1 == len(os.Args) {
		panic("missing -o argument")
	}
	out := os.Args[i+1]
	if err := os.WriteFile(out, []byte("object"), 0o600); err != nil {
		panic(err)
	}
	addr := os.Getenv("LLGO_TEST_CLANG_ADDR")
	if addr == "" {
		return
	}
	// A killed clang can't remove its scratch files either.
	tmp, err := os.CreateTemp("", "clang-*")
	if err != nil {
		panic(err)
	}
	defer tmp.Close()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		panic(err)
	}
	defer conn.Close()
	// Also exit if the test timed out or the parent process was lost.
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	conn.Read(make([]byte, 1))
}
