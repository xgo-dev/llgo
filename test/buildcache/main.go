//go:build llgo

// Package main exercises multi-package DAG build cache behavior.
package main

import (
	"fmt"

	"github.com/xgo-dev/llgo/test/buildcache/dep1"
	"github.com/xgo-dev/llgo/test/buildcache/dep2"
	"github.com/xgo-dev/llgo/test/buildcache/dep3"
)

func main() {
	verifyRecoverCache()

	fmt.Printf("dep1.Add(1,2) = %d\n", dep1.Add(1, 2))
	fmt.Printf("dep2.Double(1,2) = %d\n", dep2.Double(1, 2))
	fmt.Printf("dep3.Triple(1,2) = %d\n", dep3.Triple(1, 2))
	fmt.Printf("Messages: %s, %s, %s\n", dep1.Msg(), dep2.Msg(), dep3.Msg())
}
