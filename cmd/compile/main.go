// Command compile runs a single LLGo compiler action supplied by the driver.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/compiler"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "-action" {
		fmt.Fprintln(os.Stderr, "usage: compile -action <request >result")
		os.Exit(2)
	}
	if err := compiler.Serve(context.Background(), os.Stdin, os.Stdout, func() (backend.Backend, error) { return llvm.New(llvm.Config{}) }); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
