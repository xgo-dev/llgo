// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestMachOLinkInputs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Mach-O uses POSIX paths")
	}
	raw := []byte("\x00LLD 22\x00\x10/sdk/lib.a\x00\x10member.o\x00\x10/tmp/hidden\x00\x11/first/lib.a\x00\x40/bin/app\x00")
	files, missing, ok := machOLinkInputs(raw, "/tmp/hidden", "/bin/app")
	if !ok || !slices.Equal(files, []string{"/sdk/lib.a", "member.o"}) || !slices.Equal(missing, []string{"/first/lib.a"}) {
		t.Fatal(files, missing, ok)
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], bytes.ReplaceAll(raw, []byte("/bin/app"), []byte("/else")), append(slices.Clone(raw), 0x55, 'x', 0)} {
		if _, _, ok := machOLinkInputs(bad, "", "/bin/app"); ok {
			t.Fatal("accepted incomplete or unsupported linker record")
		}
	}
}

func TestBuildArtifactValidatesOutputAndSources(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O dependency_info")
	}
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := t.TempDir()
	out := filepath.Join(dir, "testapp")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/action\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport _ \"embed\"\n//go:embed value\nvar v string\nfunc main(){print(v)}\n")
	writeFile(t, filepath.Join(dir, "value"), "one")
	run := func(stage, want string, hit bool) {
		t.Helper()
		checkMachOAction(t, dir, out, out, stage, want, hit)
	}
	run("cold", "one", false)
	run("warm", "one", true)
	writeFile(t, filepath.Join(dir, "value"), "two")
	run("embed-edit", "two", false)
	if err := os.WriteFile(out, []byte("replaced"), 0755); err != nil {
		t.Fatal(err)
	}
	run("tamper", "two", false)
	run("recovered", "two", true)
	bundle := nativeDSYMPath(out)
	marker := dsymMarkerPath(bundle)
	if err := os.MkdirAll(filepath.Dir(marker), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, marker, generatedDSYMMarker)
	run("stale-dsym", "two", false)
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("generated dSYM still present: %v", err)
	}

}

func checkMachOAction(t *testing.T, dir, explicitOutput, output, stage, want string, hit bool) {
	t.Helper()
	conf := NewDefaultConf(ModeBuild)
	conf.OutFile = explicitOutput
	conf.BuildTrace = filepath.Join(dir, stage+".json")
	_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(conf.BuildTrace)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(trace, []byte(`"reuse executable"`)) != hit || bytes.Contains(trace, []byte(`"linker driver"`)) == hit {
		t.Fatalf("%s: expected executable cache hit=%t", stage, hit)
	}
	got, err := exec.Command(output).CombinedOutput()
	if err != nil || string(got) != want {
		t.Fatalf("%s: output %q, %v", stage, got, err)
	}
}

func TestBuildArtifactDetectsNativeArchiveAndShadow(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O dependency_info")
	}
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir, early, late := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/nativeaction\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), fmt.Sprintf(`package main
/*
#cgo LDFLAGS: -L%s -L%s -lactionprobe
int actionprobe(void);
*/
import "C"
func main() { print(int(C.actionprobe())) }
`, early, late))
	library := func(target string, value int) {
		t.Helper()
		scratch := t.TempDir()
		src, obj := filepath.Join(scratch, "value.c"), filepath.Join(scratch, "value.o")
		writeFile(t, src, fmt.Sprintf("int actionprobe(void) { return %d; }\n", value))
		for _, command := range [][]string{{"clang", "-c", src, "-o", obj}, {"ar", "rcs", filepath.Join(target, "libactionprobe.a"), obj}} {
			if data, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", command, err, data)
			}
		}
	}
	check := func(stage, want string, hit bool) {
		t.Helper()
		checkMachOAction(t, dir, "", filepath.Join(dir, "nativeaction"), stage, want, hit)
	}
	library(late, 7)
	check("cold", "7", false)
	check("warm", "7", true)
	library(late, 9)
	check("library-edit", "9", false)
	library(early, 11)
	check("shadow", "11", false)
	check("warm-shadow", "11", true)
}
