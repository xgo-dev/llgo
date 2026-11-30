// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNativeObjectReuseAcrossGoAndHeaderEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX driver wrapper")
	}
	real, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("requires clang")
	}
	dir := t.TempDir()
	cache := &cacheManager{root: filepath.Join(dir, "cache")}
	log := filepath.Join(dir, "calls")
	write := func(name, s string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("clang", `#!/bin/sh
for a do
 if [ "$a" = "-c" ]; then echo compile >> "$LLGO_TEST_NATIVE_CALLS"; break; fi
done
exec "$LLGO_TEST_NATIVE_CLANG" "$@"
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LLGO_TEST_NATIVE_CLANG", real)
	t.Setenv("LLGO_TEST_NATIVE_CALLS", log)
	t.Setenv("LLGO_BUILD_CACHE", "1")
	src := write("one.c", "#include \"one.h\"\nint one(void){return VALUE;}\n")
	header := write("one.h", "#define VALUE 1\n")
	other := write("two.c", "int two(void){return 2;}\n")
	run := func(extra []string, want int, force bool) {
		t.Helper()
		ctx := llgoFilesBuildContext(dir, false)
		ctx.sourceDigests = new(sourceDigests)
		ctx.cacheManager = cache
		ctx.buildConf.ForceRebuild = force
		for _, path := range []string{src, other} {
			obj, err := clFile(ctx, extra, path, "", "p", false)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(obj); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(log)
		if err != nil || strings.Count(string(data), "compile\n") != want {
			t.Fatalf("want %d compiles, log=%q err=%v", want, data, err)
		}
	}
	run(nil, 2, false)
	write("p.go", "package p\nconst version=2\n")
	run(nil, 2, false)
	st, err := os.Stat(header)
	if err != nil {
		t.Fatal(err)
	}
	write("one.h", "#define VALUE 3\n")
	if err = os.Chtimes(header, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	run(nil, 3, false)
	run([]string{"-DNEW=1"}, 5, false)
	run(nil, 7, true)
}

func TestNativeObjectRequiresCertifiedInputs(t *testing.T) {
	for _, args := range [][]string{{"-D", "ACTIVE"}, {"-x", "objective-c", "-g", "-Iinc", "-O2"}} {
		if !standaloneNativeObject(args) {
			t.Errorf("single-object invocation rejected: %q", args)
		}
	}
	for _, args := range [][]string{{"-D"}, {"-gsplit-dwarf"}, {"-fprofile-use=counts"}, {"-DNAME=__TIME__"}, {"@flags"}, {"-include-pch", "p.pch"}} {
		if standaloneNativeObject(args) {
			t.Errorf("uncertified arguments accepted: %q", args)
		}
	}
	files := []depfileStat{{Path: "unit.c", Hash: "source"}}
	for _, source := range []string{"__TIME__", "__DATE__", "__TIMESTAMP__", "__has_include", ".incbin", ".include", "#embed"} {
		if got := nativeSourceDigest(files, map[string][]byte{"unit.c": []byte(source)}); got != "" {
			t.Errorf("source %q produced object key %s", source, got)
		}
	}
}
