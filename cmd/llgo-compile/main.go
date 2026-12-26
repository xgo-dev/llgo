// Command llgo-compile runs a single LLGo compiler action supplied by the driver.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/toolcompile"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "-action" {
		fmt.Fprintln(os.Stderr, "usage: llgo-compile -action (request on stdin, result on stdout)")
		os.Exit(2)
	}
	if err := compiler.Serve(toolcompile.WithChecks(context.Background()), os.Stdin, os.Stdout, llvm.NewForAction); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
