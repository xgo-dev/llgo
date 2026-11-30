// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFrontendImportsOneCachedBody(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := t.TempDir()
	dep := filepath.Join(dir, "dep")
	if err := os.Mkdir(dep, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/body\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dep, "f.go"), "package dep\nfunc F() int {return 41}\n")
	build := func(n, want int, expectImport bool) {
		t.Helper()
		marker := strings.Repeat(" ", n)
		writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport \"example.org/body/dep\"\nfunc main(){"+marker+"println(dep.F()+1)}\n")
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = filepath.Join(dir, "app")
		conf.BuildTrace = filepath.Join(dir, "trace"+marker+".json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(conf.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		var bodies float64
		var depSSA, retries int
		for _, e := range events {
			if n, ok := e.Args["imported_inline_bodies"].(float64); ok {
				bodies += n
			}
			if e.Name == "ssa example.org/body/dep" {
				depSSA++
			}
			if e.Name == "retry" {
				retries++
			}
		}
		if expectImport && (bodies < 1 || depSSA != 0 || retries != 0) {
			t.Fatalf("bodies=%.0f, dependency SSA=%d, retries=%d", bodies, depSSA, retries)
		}
		got, err := exec.Command(conf.OutFile).CombinedOutput()
		if err != nil || strings.TrimSpace(string(got)) != strconv.Itoa(want) {
			t.Fatalf("unexpected output %q: %v", got, err)
		}
	}
	build(1, 42, false)
	build(2, 42, true)
	writeFile(t, filepath.Join(dep, "f.go"), "package dep\nfunc F() int {return 56}\n")
	build(3, 57, false)
	build(4, 57, true)
}
