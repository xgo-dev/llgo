package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_DemoGo_RunnableMatrix builds and executes all pure-Go runnable
// packages in _demo/go using the llgo CLI and compares stdout, stderr, and
// exit status byte-for-byte against stock `go run`.
func TestE2E_DemoGo_RunnableMatrix(t *testing.T) {
	t.Parallel()
	requireClang(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not found on PATH; skipping stock go run comparison")
	}

	demoGoDir := filepath.Join(resolvedRepoRoot, "_demo", "go")
	cases := []string{
		"./abimethod",
		"./cabi",
		"./createtemp-1654",
		"./gobuild",
		"./issue1538",
		"./linkname",
		"./osfile",
		"./stdlib",
		"./sync",
		"./sysopen-1654",
		"./timer",
	}

	for _, pkg := range cases {
		name := strings.TrimPrefix(pkg, "./")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			goCmd := exec.Command(goBin, "run", pkg)
			goCmd.Dir = demoGoDir
			goCmd.Env = append(os.Environ(), "GOWORK=off")
			var goOut, goErr bytes.Buffer
			goCmd.Stdout = &goOut
			goCmd.Stderr = &goErr
			if err := goCmd.Run(); err != nil {
				t.Fatalf("stock go run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, goOut.String(), goErr.String())
			}

			bin := filepath.Join(t.TempDir(), name+".bin")
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:      demoGoDir,
				Output:   bin,
				Opt:      "-O2",
				Patterns: []string{pkg},
			})

			var llgoOut, llgoErr bytes.Buffer
			err := runWithETXTBSYRetry(context.Background(), func() error {
				llgoOut.Reset()
				llgoErr.Reset()
				llgoCmd := exec.Command(binPath)
				llgoCmd.Dir = demoGoDir
				llgoCmd.Stdout = &llgoOut
				llgoCmd.Stderr = &llgoErr
				return llgoCmd.Run()
			})
			if err != nil {
				t.Fatalf("llgo run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, llgoOut.String(), llgoErr.String())
			}

			if llgoOut.String() != goOut.String() {
				t.Fatalf("%s stdout mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoOut.String(), goOut.String())
			}
			if llgoErr.String() != goErr.String() {
				t.Fatalf("%s stderr mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoErr.String(), goErr.String())
			}
		})
	}
}

// TestE2E_DemoGo_UncomparableIfaceEqDiscard verifies the GoIR DCE soundness
// fix discovered via _demo/go/reflect: discarded interface/composite equality
// (`_ = v1 == v2`) must panic when dynamic types are uncomparable (slices or
// arrays/structs containing slices) instead of being pruned as dead code.
func TestE2E_DemoGo_UncomparableIfaceEqDiscard(t *testing.T) {
	t.Parallel()
	requireClang(t)
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/uncompeq\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "reflect"

func mustPanic(label string, fn func()) {
	defer func() {
		if r := recover(); r == nil {
			panic("did not panic: " + label)
		}
	}()
	fn()
}

func main() {
	at := reflect.ArrayOf(6, reflect.TypeOf([]int(nil)))
	av := reflect.New(at).Elem()
	mustPanic("ArrayOf", func() { _ = av.Interface() == av.Interface() })

	st := reflect.StructOf([]reflect.StructField{{Name: "X", Type: reflect.TypeOf([]int(nil))}})
	sv := reflect.New(st).Elem()
	mustPanic("StructOf", func() { _ = sv.Interface() == sv.Interface() })

	type box struct{ v any }
	b1 := box{v: []int{1}}
	b2 := box{v: []int{1}}
	mustPanic("StructWithIface", func() { _ = b1 == b2 })

	println("uncomp-eq-ok")
}
`)

	for _, opt := range []string{"-O0", "-O2"} {
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "uncompeq"),
			Opt:    opt,
		})
		if got := runNativeBinary(t, binPath); got != "uncomp-eq-ok" {
			t.Fatalf("Opt=%s output = %q, want %q", opt, got, "uncomp-eq-ok")
		}
	}
}

// TestE2E_DemoGo_PromotedForeignUnexportedMethod verifies the GoIR promoted
// wrapper fix discovered via _demo/go/gobuild (#1598): embedding a type from
// another package promotes its unexported methods so the outer type satisfies
// foreign interfaces containing unexported methods.
func TestE2E_DemoGo_PromotedForeignUnexportedMethod(t *testing.T) {
	t.Parallel()
	requireClang(t)
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/promforeign\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", `package dep

type Object interface {
	Name() string
	secret() int
}

type Base struct {
	label string
	code  int
}

func NewBase(label string, code int) *Base {
	return &Base{label: label, code: code}
}

func (b *Base) Name() string { return b.label }
func (b *Base) secret() int  { return b.code }

func Inspect(o Object) (string, int) {
	return o.Name(), o.secret()
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import "example.com/promforeign/dep"

type wrapped struct {
	*dep.Base
}

func main() {
	var obj dep.Object = &wrapped{Base: dep.NewBase("ok", 77)}
	name, code := dep.Inspect(obj)
	println(name, code)
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "promforeign"),
		Opt:    "-O2",
	})
	if got := runNativeBinary(t, binPath); got != "ok 77" {
		t.Fatalf("output = %q, want %q", got, "ok 77")
	}
}
