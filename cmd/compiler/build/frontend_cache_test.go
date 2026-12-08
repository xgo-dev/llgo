package build

import (
	"encoding/json"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

func TestFrontendSourceClosureHandlesReplacementCycles(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "a.go")
	makeCache := func(source string) *frontendCache {
		a := &aPackage{Package: &packages.Package{ID: "a", PkgPath: "a", Name: "a", GoFiles: []string{filename}}}
		b := &aPackage{Package: &packages.Package{ID: "b", PkgPath: "b", Name: "b"}}
		a.Imports = map[string]*packages.Package{"b": b.Package}
		b.Imports = map[string]*packages.Package{"a": a.Package}
		ctx := &context{conf: &packages.Config{}, mode: ModeGen, buildConf: &Config{Overlay: map[string][]byte{filename: []byte(source)}}, llvmVersion: "test", pkgByID: map[string]*aPackage{"a": a, "b": b}}
		f := &frontendCache{ctx: ctx, keys: make(map[string]string), locals: make(map[string]string)}
		ctx.frontend = f
		return f
	}
	first := makeCache("package a")
	a, err := first.inputKey(first.ctx.pkgByID["a"])
	if err != nil {
		t.Fatal(err)
	}
	b, err := first.inputKey(first.ctx.pkgByID["b"])
	if err != nil {
		t.Fatal(err)
	}
	second := makeCache("package a")
	b2, _ := second.inputKey(second.ctx.pkgByID["b"])
	a2, _ := second.inputKey(second.ctx.pkgByID["a"])
	if a == "" || b == "" || a != a2 || b != b2 {
		t.Fatal("cycle identity depends on traversal order")
	}
	for _, id := range []string{"a", "b"} {
		if err := first.ctx.collectFingerprint(first.ctx.pkgByID[id]); err != nil {
			t.Fatal(err)
		}
	}
	if len(first.ctx.cacheDisabled) != 0 {
		t.Fatal("validated replacement cycle disabled archives")
	}
	changed := makeCache("package a;type T int")
	for _, id := range []string{"a", "b"} {
		key, err := changed.inputKey(changed.ctx.pkgByID[id])
		if err != nil || key == first.keys[id] {
			t.Fatalf("source overlay did not invalidate %s: %v", id, err)
		}
	}
}

func TestFrontendExportsMethodsCallerRecoverAndGenericBodies(t *testing.T) {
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
	fixture := filepath.Join(root, "cmd/compiler/build/testdata/frontendcache")
	baseline := exec.Command("go", "run", ".")
	baseline.Dir = fixture
	if out, err := baseline.CombinedOutput(); err != nil || !strings.Contains(string(out), "frontend-ok") {
		t.Fatalf("Go baseline: %v\n%s", err, out)
	}
	for _, phase := range []string{"cold", "hot"} {
		cfg := NewDefaultConf(ModeBuild)
		cfg.BuildParallelism = 8
		cfg.OutFile = filepath.Join(t.TempDir(), "probe")
		if runtime.GOOS == "windows" {
			cfg.OutFile += ".exe"
		}
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: fixture, Config: cfg}); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		if out, err := exec.Command(cfg.OutFile).CombinedOutput(); err != nil || !strings.Contains(string(out), "frontend-ok") {
			t.Fatalf("%s runtime: %v\n%s", phase, err, out)
		}
		if phase == "cold" {
			continue
		}
		data, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(data, &events); err != nil {
			t.Fatal(err)
		}
		imports := 0
		inlineBody := false
		for _, e := range events {
			if e.Name == "certify frontend exports" {
				if n, ok := e.Args["type_exports"].(float64); ok {
					imports = int(n)
				}
			}
			if e.Name == "inline source bodies" {
				for _, name := range e.Args["functions"].([]any) {
					if name == "example.com/frontprobe/inline.Sum" {
						inlineBody = true
					}
				}
			}
			if e.Args["stage"] == "ssa" {
				switch e.Args["package_id"] {
				case "example.com/frontprobe/dep":
					t.Fatal("warm build reconstructed opaque dependency SSA")
				case "example.com/frontprobe/inline":
					t.Fatal("warm inline rebuilt the whole source package")
				}
			}
		}
		if imports == 0 || !inlineBody {
			t.Fatalf("type imports=%d inline body built=%v", imports, inlineBody)
		}
	}
}

func TestFrontendPosCacheRefreshAndDuplicates(t *testing.T) {
	fset := token.NewFileSet()
	f1 := fset.AddFile("a.go", -1, 10)
	var cache frontendPosCache

	if got := cache.lookup(fset, "a.go:5"); got != f1.Pos(5) {
		t.Fatalf("a.go:5 = %v, want %v", got, f1.Pos(5))
	}
	if got := cache.lookup(fset, "a.go:15"); got != token.NoPos {
		t.Fatalf("a.go:15 before dup = %v, want NoPos", got)
	}
	if got := cache.lookup(fset, ""); got != token.NoPos {
		t.Fatalf("empty key = %v, want NoPos", got)
	}

	// Adding files advances fset.Base(); cache must refresh and preserve
	// first-match duplicate filename fallback semantics.
	f1Dup := fset.AddFile("a.go", -1, 20)
	f2 := fset.AddFile("b.go", -1, 30)
	if got := cache.lookup(fset, "a.go:5"); got != f1.Pos(5) {
		t.Fatalf("a.go:5 after dup = %v, want first file %v", got, f1.Pos(5))
	}
	if got := cache.lookup(fset, "a.go:15"); got != f1Dup.Pos(15) {
		t.Fatalf("a.go:15 after dup = %v, want duplicate file %v", got, f1Dup.Pos(15))
	}
	if got := cache.lookup(fset, "b.go:25"); got != f2.Pos(25) {
		t.Fatalf("b.go:25 after refresh = %v, want %v", got, f2.Pos(25))
	}
}

func TestSourceContentInvalidatesTypeAndArchiveKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dep.go")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("package p; const X=1")
	stamp, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	keys := func() (string, string) {
		pkg := &packages.Package{ID: "dep", PkgPath: "dep", Name: "p", GoFiles: []string{path}, CompiledGoFiles: []string{path}}
		ctx := &context{conf: &packages.Config{}, buildConf: &Config{}, mode: ModeGen, llvmVersion: "test", sourceDigests: new(sourceDigests)}
		l := &frontendTypeLoader{ctx: ctx, keys: make(map[string]string)}
		f := &frontendCache{ctx: ctx, keys: make(map[string]string), locals: make(map[string]string)}
		provisional := l.key(pkg, make(map[string]bool))
		archive, err := f.inputKey(&aPackage{Package: pkg})
		if err != nil {
			t.Fatal(err)
		}
		return provisional, archive
	}
	a, b := keys()
	write("package p; const X=2")
	if err := os.Chtimes(path, stamp.ModTime(), stamp.ModTime()); err != nil {
		t.Fatal(err)
	}
	c, d := keys()
	if c == a || d == b {
		t.Fatal("same-size source edit retained a reusable certificate")
	}
	write("package p; const X=2")
	e, f := keys()
	if e != c || f != d {
		t.Fatal("touching unchanged source invalidated its contents")
	}
}
