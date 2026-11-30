// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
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

func TestUnannotatedMethodConsumerInputs(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"user/user.go": `package user
import "example.com/multibuild/leaf"
//go:noinline
func Value(x int) int { return leaf.Number(x).Decode() }`,
		"main.go": `package main
import "example.com/multibuild/user"
func main(){ println(user.Value(7)) }`,
	})
	run := func(level optlevel.Level, cases, delta int, wantSSA bool) {
		t.Helper()
		var body strings.Builder
		fmt.Fprint(&body, "package leaf\ntype Number int\nfunc (n Number) Decode() int {\n switch n {\n")
		for i := 0; i < cases; i++ {
			fmt.Fprintf(&body, " case %d: return %d\n", i, 100+i+delta)
		}
		body.WriteString(" }; return 0\n}\n")
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), body.String())
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = level
		cfg.OutFile = filepath.Join(dir, "probe"+cfg.AppExt)
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, fmt.Sprint(107+delta))
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		got := false
		for _, e := range events {
			if e.Name == "ssa example.com/multibuild/user" {
				got = true
			}
		}
		if got != wantSSA {
			t.Fatalf("opt=%d cases=%d delta=%d, consumer SSA=%v, want %v", level, cases, delta, got, wantSSA)
		}
	}
	run(optlevel.Os, 64, 0, true)
	run(optlevel.Os, 64, 1, false)
	run(optlevel.Os, 8, 1, true)
	run(optlevel.Os, 8, 2, true)
	run(optlevel.O0, 8, 2, true)
	run(optlevel.O0, 8, 3, false)
	// Re-enter optimized mode with the same source and cache directory.
	// Its caller can embed the small method body and must see subsequent edits.
	run(optlevel.Os, 8, 3, true)
	run(optlevel.Os, 8, 4, true)
}

func TestConsumerInputsIncludeEffectiveOptLevel(t *testing.T) {
	seen := make(map[string]optlevel.Level)
	key := func(level optlevel.Level) string {
		ctx := &context{buildConf: &Config{OptLevel: level}}
		m := newManifestBuilder()
		ctx.collectCommonInputs(m)
		return m.Fingerprint()
	}
	for _, level := range []optlevel.Level{optlevel.O0, optlevel.O1, optlevel.O2, optlevel.O3, optlevel.Os, optlevel.Oz} {
		k := key(level)
		if other, ok := seen[k]; ok {
			t.Fatalf("%s and %s share package input %s", other, level, k)
		}
		seen[k] = level
	}
	if key(optlevel.Unset) != key(optlevel.Os) {
		t.Fatal("default optimization must share the explicit Os input")
	}
}
