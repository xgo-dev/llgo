// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestConsumerInputsBeforeSSA(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"user/user.go": `package user
import ("example.com/multibuild/leaf"; "unsafe")
//go:noinline
func Result() int { x := 7; return leaf.Compute(x) + leaf.Const + leaf.Inline(x) + leaf.Generic(x) + int(unsafe.Sizeof(leaf.Layout{})) + *leaf.Escape(&x) }`,
		"main.go": `package main
import "example.com/multibuild/user"
func main(){ println(user.Result()) }`,
	})
	source := func(operation string, c, inline, generic, size int, escape string) string {
		return fmt.Sprintf(`package leaf
type Count int
//go:noinline
func Compute(x int) int { if x < 0 { return -x }; return int(Count(x %s 3)) }
const Const = %d
func Inline(x int) int { return x + %d }
func Generic[T ~int](x T) int { return int(x) + %d }
type Layout [%d]byte
var Global = 99
//go:noinline
func Escape(x *int) *int { return %s }
`, operation, c, inline, generic, size, escape)
	}
	run := func(src string, want int, userSSA bool) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), src)
		cfg := NewDefaultConf(ModeBuild)
		cfg.OutFile = filepath.Join(dir, "probe"+cfg.AppExt)
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, fmt.Sprint(want))
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var ev []buildTraceEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		var leafBuilt, userBuilt bool
		for _, e := range ev {
			switch e.Name {
			case "ssa example.com/multibuild/leaf":
				leafBuilt = true
			case "ssa example.com/multibuild/user":
				userBuilt = true
			}
		}
		if !leafBuilt || userBuilt != userSSA {
			t.Fatalf("SSA leaf=%v user=%v, want true/%v", leafBuilt, userBuilt, userSSA)
		}
	}
	run(source("+", 1, 2, 3, 4, "x"), 41, true)
	run(source("*", 1, 2, 3, 4, "x"), 52, false)
	run(source("*", 2, 2, 3, 4, "x"), 53, true)
	run(source("*", 2, 4, 3, 4, "x"), 55, true)
	run(source("*", 2, 4, 5, 4, "x"), 57, true)
	run(source("*", 2, 4, 5, 8, "x"), 61, true)
	run(source("*", 2, 4, 5, 8, "&Global"), 153, true)
}
