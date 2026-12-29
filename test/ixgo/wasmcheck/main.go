//go:build llgo

package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/xgo-dev/llgo/test/ixgo"
)

type panicReporter struct {
	errors int
}

func (r *panicReporter) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf("FAIL: "+format, args...))
}

func (r *panicReporter) Errorf(format string, args ...any) {
	r.errors++
	println(fmt.Sprintf("ERROR: "+format, args...))
}

func (r *panicReporter) Logf(format string, args ...any) {
	println(fmt.Sprintf(format, args...))
}

func main() {
	if wantEnv := os.Getenv("IXGO_WASMCHECK_ENV"); wantEnv != "" {
		mode := flag.String("mode", "", "execution mode")
		flag.Parse()
		fmt.Printf("IXGO_WASM_CLI mode=%s env=%s argc=%d args=%v\n",
			*mode, wantEnv, len(os.Args), flag.Args())
	}
	rep := &panicReporter{}
	ixgo.RunCoreScenarios(rep)
	ixgo.RunInteropScenarios(rep)
	ixgo.RunDirectIfaceScenarios(rep)
	if rep.errors > 0 {
		panic(fmt.Sprintf("ixgo wasmcheck finished with %d errors", rep.errors))
	}
	println("IXGO_WASM_ALL_OK")
}
