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

func TestNativeArchiveActionTracksLoweredCaller(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	cache := t.TempDir()
	old := cacheRootFunc
	cacheRootFunc = func() string { return cache }
	t.Cleanup(func() { cacheRootFunc = old })
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"consumer/consumer.go": `package consumer
import ("example.com/multibuild/leaf"; "unsafe")
//go:noinline
func Result() int { return leaf.Private() + leaf.C + leaf.Small() + int(unsafe.Sizeof(leaf.S{})) }`,
		"main.go": `package main
import "example.com/multibuild/consumer"
func main() { println(consumer.Result()) }`,
	})
	run := func(priv, constant, small, size int) (hit, compiled bool) {
		t.Helper()
		src := fmt.Sprintf(`package leaf
//go:noinline
// Body includes a call so reuse is decided by the LLVM action.
func Private() int { return identity(%d) }
//go:noinline
func identity(n int) int { return n }
const C = %d
func Small() int { return %d }
type S [%d]byte
`, priv, constant, small, size)
		if err := os.WriteFile(filepath.Join(dir, "leaf", "leaf.go"), []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
		cfg := NewDefaultConf(ModeBuild)
		cfg.BuildParallelism = 4
		cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, fmt.Sprint(priv+constant+small+size))
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Args["package"] == "example.com/multibuild/consumer" {
				hit = hit || event.Args["native_archive_action_hit"] == true
				compiled = compiled || event.Args["llvm_codegen_started"] == true
			}
		}
		return
	}
	run(10, 20, 30, 4)
	err = filepath.WalkDir(cache, func(path string, d os.DirEntry, err error) error {
		if err == nil && filepath.Base(filepath.Dir(path)) == ".native-actions" && filepath.Ext(path) == ".o" {
			t.Fatalf("cold build populated a second object cache at %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if hit, compiled := run(11, 20, 30, 4); !hit || compiled {
		t.Fatalf("first private edit: hit=%v compiled=%v", hit, compiled)
	}
	run(12, 20, 30, 4)
	if hit, compiled := run(13, 20, 30, 4); !hit || compiled {
		t.Fatalf("private edit: hit=%v compiled=%v", hit, compiled)
	}
	// A valid action descriptor still requires the actual producer archive.
	count := 0
	err = filepath.WalkDir(cache, func(path string, d os.DirEntry, err error) error {
		if err != nil || filepath.Ext(path) != ".result" || filepath.Base(filepath.Dir(filepath.Dir(path))) != "consumer" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var result nativeArchiveResult
		if err := json.Unmarshal(raw[64:], &result); err != nil {
			return err
		}
		count++
		return os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(path)), result.Producer+cacheArchiveExt), []byte("damaged"), 0644)
	})
	if err != nil || count == 0 {
		t.Fatalf("locating producer archive: count=%d, err=%v", count, err)
	}
	if hit, compiled := run(14, 20, 30, 4); hit || !compiled {
		t.Fatalf("corrupted objects: hit=%v compiled=%v", hit, compiled)
	}
	for _, tc := range []struct{ constant, small, size int }{{21, 30, 4}, {21, 30, 8}} {
		if hit, compiled := run(14, tc.constant, tc.small, tc.size); hit || !compiled {
			t.Fatalf("changed caller input %+v: hit=%v compiled=%v", tc, hit, compiled)
		}
	}
	run(14, 21, 31, 8) // output checks any cross-package inline substitution
}
