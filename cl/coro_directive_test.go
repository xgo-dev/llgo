package cl

import (
	"os"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/cabi"
	"github.com/xgo-dev/llgo/internal/littest"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func TestCoroDirectives(t *testing.T) {
	spec, err := littest.LoadSpec("_testcoro/directives")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(spec.Path)
	if err != nil {
		t.Fatal(err)
	}
	target := &llssa.Target{GOOS: "linux", GOARCH: "amd64"}
	prog := newLLSSAProgForTarget(t, target)
	defer prog.Dispose()
	p, _, files := buildGoSSAPkg(t, string(src))
	pkg, err := NewPackage(prog, p, files)
	if err != nil {
		t.Fatal(err)
	}
	mod := pkg.Module()
	cabi.NewTransformer(prog, target.Spec().Triple, "", true).LowerGoABI(pkg.Path(), mod)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, mod.String(), "CHECK"); err != nil {
		t.Fatal(err)
	}
}

func TestCoroDirectiveErrors(t *testing.T) {
	for _, tc := range []struct{ name, decls, want string }{
		{"target", "//llgo:coro missing\nfunc alt() {}", "missing"},
		{"signature", "func read(int) {}\n//llgo:coro read\nfunc alt(uint) {}", "signature of alt must match read"},
		{"long-form", "func read() {}\n//llgo:coro read wrong\nfunc alt() {}", "does not match declaration"},
		{"two-implementations", "func read() {}\n//llgo:coro read\nfunc a() {}\n//llgo:coro read\nfunc b() {}", "already has an implementation"},
		{"generic-target", "func read[T any](T) {}\n//llgo:coro read\nfunc alt(int) {}", "non-generic top-level function"},
		{"generic-implementation", "func read(int) {}\n//llgo:coro read\nfunc alt[T any](T) {}", "non-generic top-level function"},
		{"method", "type T int\nfunc read() {}\n//llgo:coro read\nfunc (T) alt() {}", "non-generic top-level function"},
		{"detached", "func read() {}\n//llgo:coro read\n\nfunc alt() {}", "must be attached to a function declaration"},
		{"on-variable", "func read() {}\n//llgo:coro read\nvar alt int", "must be attached to a function declaration"},
		{"nocoro-argument", "//llgo:nocoro extra\nfunc read() {}", "takes no arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := newLLSSAProg(t)
			defer prog.Dispose()
			p, _, files := buildGoSSAPkg(t, "package foo\n"+tc.decls)
			_, err := NewPackage(prog, p, files)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
