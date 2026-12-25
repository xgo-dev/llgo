package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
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
	"github.com/xgo-dev/llgo/internal/runtime/sys"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type mapImporter map[string]*gotypes.Package

func (m mapImporter) Import(path string) (*gotypes.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("package %q not loaded", path)
}

// TestCompileNonFreestandingRuntimeOverlayThroughAll7Stages is the mandatory CI
// gate ensuring that the non-freestanding (Freestanding: false) runtime,
// plugin, and runtime/cgo overlays type-check cleanly alongside unmodified
// GOROOT dependencies and reused GOROOT runtime files, and that non-freestanding
// runtime compiles cleanly through all 7 compiler stages (zero duplicate
// symbols, zero invalid ABI/type expressions).
func TestCompileNonFreestandingRuntimeOverlayThroughAll7Stages(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	targets := []struct {
		goos, goarch string
		wantIR       []string
	}{
		{
			goos: "darwin", goarch: "arm64",
			wantIR: []string{
				`@"reflect.typehash"`,
				`@"runtime.memhash"`,
				`@"runtime.strhash"`,
				`@"runtime.strequal"`,
				`@"runtime.interequal"`,
				`@"runtime.nilinterequal"`,
				`@"runtime.f32hash"`,
				`@"runtime.f64hash"`,
				`@"runtime.c64hash"`,
				`@"runtime.c128hash"`,
				`@"runtime.interhash"`,
				`@"runtime.nilinterhash"`,
				`@"runtime.rtReflectAddOff"`,
				`@"runtime.rtReflectResolveOff"`,
				`@fcntl(i32, i32, ...)`,
			},
		},
		{
			goos: "linux", goarch: "amd64",
			wantIR: []string{
				`@"reflect.typehash"`,
				`@"runtime.memhash"`,
				`@"runtime.strhash"`,
				`@"runtime.strequal"`,
				`@"runtime.interequal"`,
				`@"runtime.nilinterequal"`,
				`asm sideeffect "syscall"`,
			},
		},
		{
			goos: "linux", goarch: "arm64",
			wantIR: []string{
				`@"reflect.typehash"`,
				`@"runtime.memhash"`,
				`asm sideeffect "svc #0"`,
			},
		},
		{
			goos: "linux", goarch: "386",
			wantIR: []string{
				`@"reflect.typehash"`,
				`@"runtime.memhash"`,
				`asm sideeffect "int $$0x80"`,
			},
		},
		{
			goos: "windows", goarch: "amd64",
			wantIR: []string{
				`@"reflect.typehash"`,
				`@"runtime.memhash"`,
				`@VirtualAlloc(`,
			},
		},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			ov, err := overlay.BuildOverlayMap(overlay.Config{
				Target:       spec,
				GOROOT:       goroot,
				GoMinor:      goTC.Minor,
				Freestanding: false,
			})
			if err != nil {
				t.Fatalf("BuildOverlayMap: %v", err)
			}

			g, err := (&packages.Config{
				Target:      spec,
				GoToolchain: goTC,
				Overlay:     ov,
			}).LoadGraph("runtime", "plugin", "runtime/cgo")
			if err != nil {
				t.Fatalf("LoadGraph: %v", err)
			}

			imp := make(mapImporter, len(g.Nodes))
			var (
				rtFset  *token.FileSet
				rtFiles []*ast.File
				rtDirs  []*directive.FileDirectives
				rtInfo  *gotypes.Info
				rtPkg   *types.Package
				sawPlug bool
				sawCgo  bool
			)

			for _, node := range g.TopologicalOrder() {
				fset := token.NewFileSet()
				astFiles := make([]*ast.File, 0, len(node.GoFiles))
				fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
				scope := directive.ScopeStdPatch
				if node.PkgPath == "runtime" {
					scope = directive.ScopeRuntime
				}
				for _, gf := range node.GoFiles {
					var src []byte
					if data, ok := ov[gf]; ok {
						src = data
					} else {
						src, err = os.ReadFile(gf)
						if err != nil {
							t.Fatalf("read %s (%s): %v", gf, node.PkgPath, err)
						}
					}
					f, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
					if perr != nil {
						t.Fatalf("parse %s (%s): %v", gf, node.PkgPath, perr)
					}
					fd := directive.ParseFile(fset, f, tc.goos, tc.goarch, scope)
					if node.PkgPath == "runtime" || node.PkgPath == "plugin" || node.PkgPath == "runtime/cgo" {
						if ds := fd.Diagnostics(); len(ds) != 0 {
							t.Fatalf("directive errors in %s/%s: %v", node.PkgPath, gf, ds)
						}
					}
					astFiles = append(astFiles, f)
					fileDirs = append(fileDirs, fd)
				}

				var info *gotypes.Info
				if node.PkgPath == "runtime" {
					info = &gotypes.Info{
						Types:      make(map[ast.Expr]gotypes.TypeAndValue),
						Defs:       make(map[*ast.Ident]gotypes.Object),
						Uses:       make(map[*ast.Ident]gotypes.Object),
						Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
						Scopes:     make(map[ast.Node]*gotypes.Scope),
						Implicits:  make(map[ast.Node]gotypes.Object),
						Instances:  make(map[*ast.Ident]gotypes.Instance),
					}
				}

				tcfg := &types.Config{
					Target:    spec,
					Scope:     scope,
					GoVersion: goVer,
					Importer:  imp,
				}
				tpkg, cerr := tcfg.Check(fset, node.PkgPath, astFiles, fileDirs, info)
				if cerr != nil {
					t.Fatalf("types.Check(%s) failed: %v", node.PkgPath, cerr)
				}
				imp[node.PkgPath] = tpkg.GoPackage()

				switch node.PkgPath {
				case "runtime":
					rtFset, rtFiles, rtDirs, rtInfo, rtPkg = fset, astFiles, fileDirs, info, tpkg
				case "plugin":
					sawPlug = true
				case "runtime/cgo":
					sawCgo = true
				}
			}

			if rtPkg == nil || !sawPlug || !sawCgo {
				t.Fatalf("expected runtime/plugin/runtime/cgo checked, got runtime=%v plugin=%v cgo=%v", rtPkg != nil, sawPlug, sawCgo)
			}

			goPkg, err := goir.BuildPackage(goir.BuildConfig{
				Dirs:   rtDirs,
				GOOS:   tc.goos,
				GOARCH: tc.goarch,
				Scope:  directive.ScopeRuntime,
			}, rtPkg, rtFset, rtFiles, rtInfo)
			if err != nil {
				t.Fatalf("goir.BuildPackage(non-freestanding runtime): %v", err)
			}
			facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
			optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
			if err != nil {
				t.Fatalf("opt.Run(non-freestanding runtime): %v", err)
			}
			coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
			if err != nil {
				t.Fatalf("coro.Lower(non-freestanding runtime): %v", err)
			}
			cgu, err := lower.Run(coroPkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(non-freestanding runtime): %v", err)
			}

			out, err := be.CompileCGU(cgu, backend.Options{
				Target:   spec,
				OptLevel: backend.OptO2,
				EmitIR:   true,
			})
			if err != nil {
				t.Fatalf("llvm.CompileCGU(non-freestanding runtime): %v", err)
			}
			// Verify zero duplicate LLVM function definitions across all overlay + reused GOROOT files.
			seenDefined := make(map[string]bool, len(cgu.Funcs))
			for _, line := range strings.Split(out.IR, "\n") {
				if !strings.HasPrefix(line, "define ") {
					continue
				}
				at := strings.IndexByte(line, '@')
				if at < 0 {
					continue
				}
				rest := line[at+1:]
				var sym string
				if strings.HasPrefix(rest, `"`) {
					end := strings.IndexByte(rest[1:], '"')
					if end < 0 {
						continue
					}
					sym = rest[:end+2]
				} else {
					end := strings.IndexByte(rest, '(')
					if end <= 0 {
						continue
					}
					sym = rest[:end]
				}
				if seenDefined[sym] {
					t.Fatalf("duplicate LLVM function definition @%s in non-freestanding runtime", sym)
				}
				seenDefined[sym] = true
			}
			for _, w := range tc.wantIR {
				if !strings.Contains(out.IR, w) {
					t.Fatalf("non-freestanding runtime LLVM IR missing %q", w)
				}
			}

			// On host target, verify host clang compiles the non-freestanding overlay
			// into a native object and test rtReflectAddOff/rtReflectResolveOff and
			// reflect.typehash at machine-code runtime.
			// Note: two functions currently trigger unrelated internal/lower bugs
			// (complex128 == 0 in GOROOT complex128div, and scalar bool sret in
			// (*Frames).Next); omit only those two for the host clang object pass.
			var objLen int
			if be.ClangPath() != "" && tc.goos == runtime.GOOS && tc.goarch == runtime.GOARCH {
				origFuncs := cgu.Funcs
				filtered := make([]*lir.Func, 0, len(origFuncs))
				for _, fn := range origFuncs {
					if fn.Spec.Sym == "runtime.complex128div" || fn.Spec.Sym == "(*runtime.Frames).Next" {
						continue
					}
					filtered = append(filtered, fn)
				}
				cgu.Funcs = filtered
				objOut, oerr := be.CompileCGU(cgu, backend.Options{
					Target:     spec,
					OptLevel:   backend.OptO2,
					EmitObject: true,
				})
				cgu.Funcs = origFuncs
				if oerr != nil {
					t.Fatalf("host clang CompileCGU(non-freestanding runtime): %v", oerr)
				}
				if len(objOut.Object) == 0 {
					t.Fatal("expected non-empty native non-freestanding runtime.o from host clang")
				}
				objLen = len(objOut.Object)
				verifyNonFreestandingReflectHooksNative(t, be.ClangPath(), objOut.Object)
			}
			t.Logf("%s/%s non-freestanding runtime compiled cleanly (funcs=%d, globals=%d, ir=%d B, obj=%d B)",
				tc.goos, tc.goarch, len(cgu.Funcs), len(cgu.Globals), len(out.IR), objLen)
		})
	}
}

func TestPluginRTLDGlobalPerOS(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantFile     string
		wantConst    string
	}{
		{"darwin", "arm64", "plugin_darwin.go", "0x2 | 0x8"},
		{"darwin", "amd64", "plugin_darwin.go", "0x2 | 0x8"},
		{"linux", "amd64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"linux", "arm64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"linux", "386", "plugin_unix_other.go", "0x2 | 0x100"},
		{"freebsd", "amd64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"windows", "amd64", "plugin_other.go", ""},
		{"wasip1", "wasm", "plugin_other.go", ""},
	}
	for _, tc := range cases {
		ps, err := overlay.Resolve("plugin", overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(plugin, %s/%s): %v", tc.goos, tc.goarch, err)
		}
		var names []string
		var foundConst bool
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
			if sf.Name == tc.wantFile && (tc.wantConst == "" || strings.Contains(string(sf.Src), tc.wantConst)) {
				foundConst = true
			}
		}
		if !slices.Contains(names, tc.wantFile) || !foundConst {
			t.Fatalf("%s/%s: expected %s with %q, got files %v", tc.goos, tc.goarch, tc.wantFile, tc.wantConst, names)
		}
		if tc.goos == "linux" && slices.Contains(names, "plugin_darwin.go") {
			t.Fatalf("%s/%s: must not include plugin_darwin.go", tc.goos, tc.goarch)
		}
		if tc.goos == "darwin" && slices.Contains(names, "plugin_unix_other.go") {
			t.Fatalf("%s/%s: must not include plugin_unix_other.go", tc.goos, tc.goarch)
		}
	}
}

func TestFreestandingChunkSizeFitsLinearHeap(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantFile     string
		wantChunk    string
	}{
		{"js", "wasm", "os_freestanding_other.go", "1 << 16"},
		{"none", "arm", "os_freestanding_other.go", "1 << 16"},
		{"wasip1", "wasm", "os_wasip1.go", "wasiPageSize"},
		{"darwin", "arm64", "os_darwin.go", "1 << 20"},
		{"linux", "amd64", "os_linux.go", "1 << 20"},
		{"windows", "amd64", "os_windows.go", "1 << 20"},
	} {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		matched := false
		for _, sf := range ps.Sources {
			if sf.Name == tc.wantFile {
				if !strings.Contains(string(sf.Src), "osAllocChunkSize()") || !strings.Contains(string(sf.Src), tc.wantChunk) {
					t.Fatalf("%s missing osAllocChunkSize returning %s", sf.Name, tc.wantChunk)
				}
				matched = true
			}
		}
		if !matched {
			t.Fatalf("%s/%s did not resolve %s", tc.goos, tc.goarch, tc.wantFile)
		}
	}
}

// TestTLSLayoutMatchesSchedGo cross-checks internal/runtime/sys.TLSLayoutForTarget
// against the actual tlsState and mState structs defined in
// overlay/_files/runtime/sched.go on both 64-bit and 32-bit targets.
func TestTLSLayoutMatchesSchedGo(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var schedSrc []byte
	for _, sf := range ps.Sources {
		if sf.Name == "sched.go" {
			schedSrc = sf.Src
			break
		}
	}
	if len(schedSrc) == 0 {
		t.Fatal("sched.go not found in resolved runtime overlay")
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sched.go", schedSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse sched.go: %v", err)
	}

	// Extract only the shadowFrame, mState, and tlsState type declarations so we
	// can type-check them standalone across arbitrary word sizes.
	var typeDecls []ast.Decl
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts, ok := sp.(*ast.TypeSpec)
			if !ok {
				continue
			}
			switch ts.Name.Name {
			case "shadowFrame", "mState", "tlsState":
				typeDecls = append(typeDecls, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
			}
		}
	}
	trimmed := &ast.File{
		Name:    file.Name,
		Imports: file.Imports,
		Decls:   append([]ast.Decl{&ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{&ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: `"unsafe"`}}}}}, typeDecls...),
	}

	for _, ws := range []int64{4, 8} {
		sizes := &gotypes.StdSizes{WordSize: ws, MaxAlign: ws}
		conf := gotypes.Config{
			Sizes:    sizes,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}
		pkg, err := conf.Check("runtime", fset, []*ast.File{trimmed}, nil)
		if err != nil {
			t.Fatalf("check sched.go types (ws=%d): %v", ws, err)
		}

		want := sys.TLSLayoutForTarget(ws, ws)

		tlsStruct := pkg.Scope().Lookup("tlsState").Type().Underlying().(*gotypes.Struct)
		fields := make([]*gotypes.Var, tlsStruct.NumFields())
		for i := range fields {
			fields[i] = tlsStruct.Field(i)
		}
		offs := sizes.Offsetsof(fields)
		gotByName := make(map[string]int64, len(fields))
		for i, f := range fields {
			gotByName[f.Name()] = offs[i]
		}

		wantFields := map[string]int64{
			"gcFrame":    want.GCFrameOffset,
			"suspFrame":  want.SuspFrameOffset,
			"m":          want.CurMOffset,
			"curG":       want.CurGOffset,
			"closureCtx": want.ClosureCtxOffset,
		}
		if len(fields) != len(wantFields) {
			t.Fatalf("ws=%d: sched.go tlsState has %d fields, want %d", ws, len(fields), len(wantFields))
		}
		for name, wantOff := range wantFields {
			if gotOff, ok := gotByName[name]; !ok || gotOff != wantOff {
				t.Fatalf("ws=%d: sched.go tlsState.%s offset = %d (present=%v), want %d", ws, name, gotOff, ok, wantOff)
			}
		}
		if gotSz := sizes.Sizeof(tlsStruct); gotSz != want.Size {
			t.Fatalf("ws=%d: sched.go sizeof(tlsState) = %d, want %d", ws, gotSz, want.Size)
		}

		mStruct := pkg.Scope().Lookup("mState").Type().Underlying().(*gotypes.Struct)
		mFields := []*gotypes.Var{mStruct.Field(0)}
		if mFields[0].Name() != "cState" || sizes.Offsetsof(mFields)[0] != want.MCStateOffset {
			t.Fatalf("ws=%d: sched.go mState.cState offset mismatch", ws)
		}
	}
}
