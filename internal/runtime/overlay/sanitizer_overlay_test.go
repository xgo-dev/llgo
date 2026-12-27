package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestLinuxSanitizerOverlaySelectsPthreadWorkers(t *testing.T) {
	allowedSanitizerC := map[string]bool{
		"pthread_create":              true,
		"pthread_detach":              true,
		"pthread_attr_init":           true,
		"pthread_attr_setstacksize":   true,
		"pthread_attr_setdetachstate": true,
		"pthread_attr_destroy":        true,
	}

	for _, arch := range []string{"amd64", "arm64"} {
		spec := &target.Spec{GOOS: "linux", GOARCH: arch}
		plain, err := overlay.Resolve("runtime", overlay.Config{
			Target:  spec,
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(linux/%s plain): %v", arch, err)
		}
		san, err := overlay.Resolve("runtime", overlay.Config{
			Target:    spec,
			GoMinor:   27,
			Sanitizer: true,
		})
		if err != nil {
			t.Fatalf("Resolve(linux/%s sanitizer): %v", arch, err)
		}
		if plain.Hash == san.Hash {
			t.Fatalf("linux/%s: plain and sanitizer runtime overlay hashes must differ", arch)
		}

		plainNames := make([]string, 0, len(plain.Sources))
		for _, sf := range plain.Sources {
			plainNames = append(plainNames, sf.Name)
		}
		if !slices.Contains(plainNames, "os_linux_thread_clone.go") {
			t.Fatalf("linux/%s plain missing os_linux_thread_clone.go", arch)
		}
		if slices.Contains(plainNames, "os_linux_thread_pthread.go") {
			t.Fatalf("linux/%s plain must not include os_linux_thread_pthread.go", arch)
		}

		sanNames := make([]string, 0, len(san.Sources))
		fset := token.NewFileSet()
		var sawPthreadCreate bool
		for _, sf := range san.Sources {
			sanNames = append(sanNames, sf.Name)
			if sf.Name != "os_linux_thread_pthread.go" {
				continue
			}
			file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", sf.Name, perr)
			}
			fd := directive.ParseFile(fset, file, "linux", arch, directive.ScopeRuntime)
			if ds := fd.Diagnostics(); len(ds) != 0 {
				t.Fatalf("%s directive diagnostics: %v", sf.Name, ds)
			}
			for _, d := range fd.All() {
				if !d.IsLink() || d.LinkOrigin != directive.LinkOriginC {
					continue
				}
				if !allowedSanitizerC[d.LinkTarget] {
					t.Fatalf("%s used non-allowlisted C symbol %q", sf.Name, d.LinkTarget)
				}
				if d.LinkTarget == "pthread_create" {
					sawPthreadCreate = true
				}
			}
		}
		if !slices.Contains(sanNames, "os_linux_thread_pthread.go") {
			t.Fatalf("linux/%s sanitizer missing os_linux_thread_pthread.go", arch)
		}
		if slices.Contains(sanNames, "os_linux_thread_clone.go") {
			t.Fatalf("linux/%s sanitizer must not include os_linux_thread_clone.go", arch)
		}
		if !sawPthreadCreate {
			t.Fatalf("linux/%s sanitizer os_linux_thread_pthread.go missing C.pthread_create linkname", arch)
		}
	}
}

func TestLinuxArm64CPUInitFileSelection(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "arm64"}
	full, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
	if err != nil {
		t.Fatalf("Resolve(linux/arm64 full): %v", err)
	}
	fs, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27, Freestanding: true})
	if err != nil {
		t.Fatalf("Resolve(linux/arm64 freestanding): %v", err)
	}
	hasFull := slices.ContainsFunc(full.Sources, func(sf overlay.SourceFile) bool {
		return sf.Name == "cpu_linux_arm64.go"
	})
	hasFS := slices.ContainsFunc(fs.Sources, func(sf overlay.SourceFile) bool {
		return sf.Name == "cpu_linux_arm64.go"
	})
	if !hasFull {
		t.Fatal("linux/arm64 full runtime overlay missing cpu_linux_arm64.go")
	}
	if hasFS {
		t.Fatal("linux/arm64 freestanding runtime overlay must exclude cpu_linux_arm64.go")
	}
}

func TestLinuxWeakPthreadWorkersIRAndSummary(t *testing.T) {
	t.Parallel()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	weakSyms := []string{
		"pthread_create",
		"pthread_detach",
		"pthread_attr_init",
		"pthread_attr_setstacksize",
		"pthread_attr_setdetachstate",
		"pthread_attr_destroy",
	}

	for _, arch := range []string{"amd64", "arm64"} {
		t.Run("linux_"+arch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "linux", arch)
			ps, err := overlay.Resolve("runtime", overlay.Config{
				Target:       spec,
				GoMinor:      27,
				Freestanding: true,
			})
			if err != nil {
				t.Fatalf("Resolve(linux/%s): %v", arch, err)
			}

			fset := token.NewFileSet()
			astFiles := make([]*ast.File, 0, len(ps.Sources))
			fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
			for _, sf := range ps.Sources {
				f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
				if perr != nil {
					t.Fatalf("parse %s: %v", sf.Name, perr)
				}
				fd := directive.ParseFile(fset, f, "linux", arch, directive.ScopeRuntime)
				if ds := fd.Diagnostics(); len(ds) != 0 {
					t.Fatalf("directive errors in %s: %v", sf.Name, ds)
				}
				astFiles = append(astFiles, f)
				fileDirs = append(fileDirs, fd)
			}

			info := &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
			}
			tpkg, err := (&types.Config{
				Target:    spec,
				Scope:     directive.ScopeRuntime,
				GoVersion: "go1.27",
			}).Check(fset, "runtime", astFiles, fileDirs, info)
			if err != nil {
				t.Fatalf("types.Check: %v", err)
			}
			goPkg, err := goir.BuildPackage(goir.BuildConfig{
				Dirs:         fileDirs,
				GOOS:         "linux",
				GOARCH:       arch,
				Scope:        directive.ScopeRuntime,
				GoWordSize:   spec.WordSize(),
				PhysAddrSize: spec.PtrSize(),
			}, tpkg, fset, astFiles, info)
			if err != nil {
				t.Fatalf("goir.BuildPackage: %v", err)
			}
			rawSum := goPkg.Summary()
			if rawSum.HasCCallback {
				t.Fatalf("linux/%s runtime RawSummary.HasCCallback must remain false", arch)
			}

			facts := ipa.Analyze([]*goir.RawSummary{rawSum}, ipa.PlanOptions{
				EntryID:             "runtime",
				PluginHostOpenWorld: true,
			})
			for _, sym := range []string{"runtime.osThreadStart", "runtime.linuxPthreadStart", "runtime.rtWakeP"} {
				ff := facts.Func(sym)
				if !ff.Reachable() {
					t.Fatalf("linux/%s: %s must be reachable in runtime IPA facts", arch, sym)
				}
				if ff.MaySuspend() {
					t.Fatalf("linux/%s: %s must have MaySuspend=false", arch, sym)
				}
			}

			optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
			if err != nil {
				t.Fatalf("opt.Run: %v", err)
			}
			coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
			if err != nil {
				t.Fatalf("coro.Lower: %v", err)
			}
			cgu, err := lower.Run(coroPkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}

			// Verify osThreadStart and linuxPthreadStart hold no rtMutex and
			// perform zero Go-heap allocations (stack-local attr/tid via
			// internal/abi.NoEscape, without //go:noescape on pthread_create).
			for _, fnSym := range []string{"runtime.osThreadStart", "runtime.linuxPthreadStart"} {
				fn := cgu.Func(fnSym)
				if fn == nil {
					t.Fatalf("linux/%s: missing LIR func %s", arch, fnSym)
				}
				for bi := range fn.NumBlocks() {
					blk := fn.BlockAt(bi)
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op != lir.OpCall {
							continue
						}
						if v.AuxSym == "(*runtime.rtMutex).lock" ||
							v.AuxSym == "(*runtime.rtMutex).lockSlow" ||
							strings.HasPrefix(v.AuxSym, "runtime.gcAlloc") ||
							strings.HasPrefix(v.AuxSym, "runtime.rtAlloc") {
							t.Fatalf("linux/%s: %s must not call %s", arch, fnSym, v.AuxSym)
						}
					}
				}
			}

			out, err := be.CompileCGU(cgu, backend.Options{
				Target:   spec,
				OptLevel: backend.OptO2,
				EmitIR:   true,
			})
			if err != nil {
				t.Fatalf("CompileCGU: %v", err)
			}
			for _, sym := range weakSyms {
				wantWeak := "declare extern_weak i32 @" + sym + "("
				if !strings.Contains(out.IR, wantWeak) {
					t.Fatalf("linux/%s LLVM IR missing %q", arch, wantWeak)
				}
				forbidStrong := "declare i32 @" + sym + "("
				if strings.Contains(out.IR, forbidStrong) {
					t.Fatalf("linux/%s LLVM IR contains strong %q", arch, forbidStrong)
				}
			}

			// Verify sharding preserves weak linkage on every shard declaring pthread_*.
			shards, err := lir.ShardCGU(cgu, lir.ShardOptions{
				TargetShardWeight: 4096,
				SoloFuncWeight:    16384,
				MinFuncsToShard:   16,
				MaxShards:         8,
				FixedBuckets:      8,
			})
			if err != nil {
				t.Fatalf("ShardCGU: %v", err)
			}
			sawShardedCreate := false
			for _, sc := range shards {
				for _, fn := range sc.Funcs {
					if fn == nil || !slices.Contains(weakSyms, fn.Spec.Sym) {
						continue
					}
					if fn.Spec.Linkage != lir.LinkWeak && fn.Spec.Linkage != lir.LinkExternWeak {
						t.Fatalf("linux/%s shard %s: %s linkage = %v, want weak/extern_weak",
							arch, sc.ID, fn.Spec.Sym, fn.Spec.Linkage)
					}
					if fn.Spec.Sym == "pthread_create" {
						sawShardedCreate = true
					}
				}
			}
			if !sawShardedCreate {
				t.Fatalf("linux/%s: expected at least one shard declaring weak pthread_create", arch)
			}
		})
	}
}
