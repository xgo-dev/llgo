package build

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/meta"
	"github.com/xgo-dev/llvm"
)

func TestCoroutinePipelineTag(t *testing.T) {
	dir := filepath.Join("testdata", "coro-split")
	for _, tc := range []struct {
		name, tags string
		enabled    bool
	}{
		{"default", "", false},
		{"unrelated", "coro_debug", false},
		{"coro", "llgo,coro", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			input, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, "in.txt"))
			if err != nil {
				t.Fatal(err)
			}
			mod, err := ctx.ParseIR(input)
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Dispose()
			before := mod.String()
			if err := transformCoroutines(tc.tags, mod, nil); err != nil {
				t.Fatal(err)
			}
			if !tc.enabled {
				if mod.String() != before {
					t.Fatalf("tags %q changed coroutine IR", tc.tags)
				}
				return
			}
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range strings.Fields(string(want)) {
				if fn := mod.NamedFunction(name); fn.IsNil() || fn.IsDeclaration() {
					t.Errorf("missing split definition %s", name)
				}
			}
			// drive receives an arbitrary handle. Cleanup must lower its resume
			// dispatch even when the callee cannot be resolved statically.
			for _, name := range []string{"llvm.coro.resume", "llvm.coro.subfn.addr"} {
				if fn := mod.NamedFunction(name); !fn.IsNil() && !fn.FirstUse().IsNil() {
					t.Errorf("remaining call to %s after cleanup", name)
				}
			}
		})
	}
}

func TestCoroutineMetadataCache(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)
	t.Setenv(llgoBuildCache, "1")
	cache := t.TempDir()
	previous := cacheRootFunc
	cacheRootFunc = func() string { return cache }
	t.Cleanup(func() { cacheRootFunc = previous })

	const path = "./testdata/stackcache/spawn"
	const closure = "github.com/xgo-dev/llgo/internal/build/testdata/stackcache/spawn.Value$1"
	conf := NewDefaultConf(ModeBuild)
	conf.Tags = "coro"
	conf.PCLNMode = PCLNNone
	var sawFrontend bool
	conf.ModuleHook = func(pkg Package) {
		if pkg.Name == "spawn" {
			sawFrontend = true
			if pkg.LPkg.Meta != nil || (!pkg.CacheHit && pkg.Meta != nil) {
				t.Error("metadata was serialized before the coroutine pass")
			}
		}
	}
	var archive string
	var compiled *meta.PackageMeta
	for _, wantHit := range []bool{false, true} {
		sawFrontend = false
		pkgs, err := Do([]string{path}, conf)
		if err != nil {
			t.Fatal(err)
		}
		if !sawFrontend {
			t.Fatalf("missing pre-ABI hook (cache hit %t)", wantHit)
		}
		var built Package
		for _, pkg := range pkgs {
			if pkg.Name == "spawn" {
				built = pkg
				break
			}
		}
		if built == nil || built.ArchiveFile == "" {
			t.Fatal("missing compiled spawn archive")
		}
		if built.CacheHit != wantHit || wantHit && built.ArchiveFile != archive {
			t.Fatalf("cache hit %t for %s, want hit %t", built.CacheHit, built.ArchiveFile, wantHit)
		}
		if !wantHit {
			compiled = built.LPkg.Meta
			if compiled == nil || compiled.String() == "" {
				t.Fatal("missing final metadata for spawn")
			}
		}
		archive = built.ArchiveFile
	}
	metaPath := strings.TrimSuffix(archive, cacheArchiveExt) + cacheMetaExt
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	after, err := meta.Open(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if after.String() != compiled.String() {
		t.Fatal("cached DCE facts differ from the finalized package metadata")
	}
	checkSymbolCall(t, raw, closure, 0b10)
}

func checkSymbolCall(t *testing.T, raw []byte, name string, want uint32) {
	t.Helper()
	u32 := binary.LittleEndian.Uint32
	stringsOff := u32(raw[8:])
	table := raw[u32(raw[12:]):]
	for i := uint32(0); i < u32(table); i++ {
		record := table[4+12*i:]
		start := stringsOff + u32(record)
		if string(raw[start:start+u32(record[4:])]) == name {
			if call := u32(record[8:]) & 0b11; call != want {
				t.Errorf("%s Call = %02b, want %02b", name, call, want)
			}
			return
		}
	}
	t.Errorf("missing symbol %s", name)
}
