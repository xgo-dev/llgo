package dag

import (
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// A C struct adds a synthetic import of structs.HostLayout. It is absent from
// the source graph and must travel with the generated file to the frontend.
func TestFrontendGeneratedCGoInputs(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/cgoexample\n\ngo 1.24\n")
	writeUnitFile(t, dir, "main.go", `package main
/* typedef struct { int value; } Box; */
import "C"
func main() {
	b := C.Box{value: 42}
	println(b.value)
}
`)
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(DriverConfig{Backend: &stubUnitBackend{}, CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// The self-contained typedef needs neither header probing nor a linker.
	cfg := build.Config{Dir: dir, Target: spec, Toolchain: &toolchain.Set{Native: &toolchain.NativeToolchain{}}}
	prep, err := d.prepareFrontendAndIPA(t.Context(), cfg, []string{"."}, d.diskCache, d.newSessionScheduler(1), new(BuildMetrics), nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := prep.l2ByPkg["main"]
	if entry == nil || entry.cgoMeta == nil || !entry.pkg.Func("main.main").IsDefined() {
		t.Fatal("expected a compiled entry with CGo metadata")
	}
}

func TestGeneratedImportsRetainGraphExports(t *testing.T) {
	g := &gorootSourceImporter{
		exports: map[string][]byte{"base": []byte("fallback"), "new": []byte("new"), "dep": []byte("dep"), "unrelated": []byte("other")},
		deps:    map[string][]string{"new": {"base", "dep"}},
	}
	req := &compiler.CompileRequest{DepExports: map[string][]byte{"base": []byte("overlay")}}
	if err := g.addGeneratedImports(req, "gen.go", []byte("package p\nimport (\"new\"; \"unsafe\")\n")); err != nil {
		t.Fatal(err)
	}
	if len(req.DepExports) != 3 || string(req.DepExports["base"]) != "overlay" || string(req.DepExports["dep"]) != "dep" || string(req.DepExports["new"]) != "new" {
		t.Fatalf("wrong transitive exports: %q", req.DepExports)
	}
	if err := g.addGeneratedImports(req, "bad.go", []byte("package p\nimport \"missing\"")); err == nil {
		t.Fatal("accepted unavailable synthetic import")
	}
}
