package testrun

import (
	"go/format"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestDiscoverPackageTestsAndValidation(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	t.Setenv("GOWORK", "off")

	t.Run("internal_external_examples_and_exclusions", func(t *testing.T) {
		dir := t.TempDir()
		writeUnitFile(t, dir, "go.mod", "module example.com/disc\n\ngo 1.24\n")
		writeUnitFile(t, dir, "lib.go", `package disc

func Add(a, b int) int { return a + b }

// Non-test file functions must NEVER be discovered as tests.
func TestNotATestFile(x int) {}
func BenchmarkNotATestFile() {}
`)
		writeUnitFile(t, dir, "lib_test.go", `package disc

import (
	"fmt"
	"testing"
)

type helper struct{}

func (helper) TestMethod(t *testing.T) {}

// Lowercase suffixes must be ignored (not tests and not signature errors).
func Testlowercase(x int) {}
func Benchmarklowercase(x int) {}
func Fuzzlowercase(x int) {}

func Test(t *testing.T) {}
func TestAdd(t *testing.T) {}
func Test_underscore(t *testing.T) {}
func Test1Numeric(t *testing.T) {}
func BenchmarkAdd(b *testing.B) {}
func FuzzAdd(f *testing.F) {}

func ExampleAdd() {
	fmt.Println(Add(1, 2))
	// Output: 3
}

func ExampleNoOutput() {
	fmt.Println("compiled only")
}

func ExampleEmpty() {
	// Output:
}
`)
		writeUnitFile(t, dir, "ext_test.go", `package disc_test

import (
	"fmt"
	"testing"

	"example.com/disc"
)

func TestMain(m *testing.M) { _ = m.Run() }
func TestExternal(t *testing.T) { _ = disc.Add(1, 2) }
func BenchmarkExternal(b *testing.B) {}
func FuzzExternal(f *testing.F) {}

func ExampleAdd_unordered() {
	fmt.Println("b")
	fmt.Println("a")
	// Unordered output:
	// a
	// b
}
`)

		g, err := (&packages.Config{Dir: dir, GoToolchain: goTC, Tests: true}).LoadGraph(".")
		if err != nil {
			t.Fatalf("LoadGraph: %v", err)
		}
		targets := groupTestTargets(g)
		if len(targets) != 1 {
			t.Fatalf("expected 1 testTarget, got %d", len(targets))
		}
		dt, err := discoverPackageTests(targets[0], nil)
		if err != nil {
			t.Fatalf("discoverPackageTests: %v", err)
		}

		wantTests := []discoveredTestFunc{
			{PkgAlias: "_test", Name: "Test"},
			{PkgAlias: "_test", Name: "TestAdd"},
			{PkgAlias: "_test", Name: "Test_underscore"},
			{PkgAlias: "_test", Name: "Test1Numeric"},
			{PkgAlias: "_xtest", Name: "TestExternal"},
		}
		if !slices.Equal(dt.Tests, wantTests) {
			t.Fatalf("Tests = %+v, want %+v", dt.Tests, wantTests)
		}
		wantBench := []discoveredTestFunc{
			{PkgAlias: "_test", Name: "BenchmarkAdd"},
			{PkgAlias: "_xtest", Name: "BenchmarkExternal"},
		}
		if !slices.Equal(dt.Benchmarks, wantBench) {
			t.Fatalf("Benchmarks = %+v, want %+v", dt.Benchmarks, wantBench)
		}
		wantFuzz := []discoveredTestFunc{
			{PkgAlias: "_test", Name: "FuzzAdd"},
			{PkgAlias: "_xtest", Name: "FuzzExternal"},
		}
		if !slices.Equal(dt.FuzzTargets, wantFuzz) {
			t.Fatalf("FuzzTargets = %+v, want %+v", dt.FuzzTargets, wantFuzz)
		}
		wantExamples := []discoveredExample{
			{PkgAlias: "_test", Name: "ExampleAdd", Output: "3\n", Unordered: false},
			{PkgAlias: "_test", Name: "ExampleEmpty", Output: "", Unordered: false},
			{PkgAlias: "_xtest", Name: "ExampleAdd_unordered", Output: "a\nb\n", Unordered: true},
		}
		if !slices.Equal(dt.Examples, wantExamples) {
			t.Fatalf("Examples = %+v, want %+v", dt.Examples, wantExamples)
		}
		if dt.TestMain == nil || dt.TestMain.PkgAlias != "_xtest" || dt.TestMain.Name != "TestMain" {
			t.Fatalf("TestMain = %+v, want _xtest.TestMain", dt.TestMain)
		}
	})

	t.Run("testmain_with_T_treated_as_regular_test", func(t *testing.T) {
		dir := t.TempDir()
		writeUnitFile(t, dir, "go.mod", "module example.com/tmt\n\ngo 1.24\n")
		writeUnitFile(t, dir, "a_test.go", "package tmt\nimport \"testing\"\nfunc TestMain(t *testing.T) {}\n")
		g, err := (&packages.Config{Dir: dir, GoToolchain: goTC, Tests: true}).LoadGraph(".")
		if err != nil {
			t.Fatal(err)
		}
		dt, err := discoverPackageTests(groupTestTargets(g)[0], nil)
		if err != nil {
			t.Fatalf("discoverPackageTests: %v", err)
		}
		if dt.TestMain != nil {
			t.Fatalf("expected TestMain(t *testing.T) not to set dt.TestMain, got %+v", dt.TestMain)
		}
		if len(dt.Tests) != 1 || dt.Tests[0].Name != "TestMain" {
			t.Fatalf("expected TestMain in dt.Tests, got %+v", dt.Tests)
		}
	})

	t.Run("rejects_wrong_signatures_and_duplicate_TestMain", func(t *testing.T) {
		badCases := []struct {
			name    string
			files   map[string]string
			wantErr string
		}{
			{
				name: "bad_test_param",
				files: map[string]string{
					"a_test.go": "package bad\nfunc TestBad(x int) {}\n",
				},
				wantErr: "wrong signature for TestBad",
			},
			{
				name: "bad_test_result",
				files: map[string]string{
					"a_test.go": "package bad\nimport \"testing\"\nfunc TestBad(t *testing.T) int { return 0 }\n",
				},
				wantErr: "wrong signature for TestBad",
			},
			{
				name: "bad_test_type_params",
				files: map[string]string{
					"a_test.go": "package bad\nimport \"testing\"\nfunc TestBad[X any](t *testing.T) {}\n",
				},
				wantErr: "cannot have type parameters",
			},
			{
				name: "bad_benchmark_sig",
				files: map[string]string{
					"a_test.go": "package bad\nimport \"testing\"\nfunc BenchmarkBad(t *testing.T) {}\n",
				},
				wantErr: "wrong signature for BenchmarkBad",
			},
			{
				name: "bad_fuzz_sig",
				files: map[string]string{
					"a_test.go": "package bad\nfunc FuzzBad() {}\n",
				},
				wantErr: "wrong signature for FuzzBad",
			},
			{
				name: "bad_testmain_sig",
				files: map[string]string{
					"a_test.go": "package bad\nfunc TestMain() {}\n",
				},
				wantErr: "wrong signature for TestMain",
			},
			{
				name: "duplicate_testmain_internal_and_external",
				files: map[string]string{
					"a_test.go":   "package bad\nimport \"testing\"\nfunc TestMain(m *testing.M) {}\n",
					"ext_test.go": "package bad_test\nimport \"testing\"\nfunc TestMain(m *testing.M) {}\n",
				},
				wantErr: "multiple definitions of TestMain",
			},
		}

		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeUnitFile(t, dir, "go.mod", "module example.com/bad\n\ngo 1.24\n")
				for rel, content := range tc.files {
					writeUnitFile(t, dir, rel, content)
				}
				g, err := (&packages.Config{Dir: dir, GoToolchain: goTC, Tests: true}).LoadGraph(".")
				if err != nil {
					t.Fatalf("LoadGraph: %v", err)
				}
				_, err = discoverPackageTests(groupTestTargets(g)[0], nil)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("discoverPackageTests err = %v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})
}

func TestGenerateTestMainSource(t *testing.T) {
	cases := []struct {
		name     string
		dt       *discoveredTests
		contains []string
		absent   []string
	}{
		{
			name: "internal_only_no_testmain",
			dt: &discoveredTests{
				PkgPath:            "example.com/pkg",
				InternalImportPath: "example.com/pkg",
				ImportTest:         true,
				NeedTest:           true,
				Tests:              []discoveredTestFunc{{PkgAlias: "_test", Name: "TestOne"}},
				Benchmarks:         []discoveredTestFunc{{PkgAlias: "_test", Name: "BenchmarkOne"}},
				FuzzTargets:        []discoveredTestFunc{{PkgAlias: "_test", Name: "FuzzOne"}},
			},
			contains: []string{
				`_test "example.com/pkg"`,
				`{"TestOne", _test.TestOne}`,
				`{"BenchmarkOne", _test.BenchmarkOne}`,
				`{"FuzzOne", _test.FuzzOne}`,
				`testdeps.ImportPath = "example.com/pkg"`,
				`testing.MainStart(testdeps.TestDeps{}, tests, benchmarks, fuzzTargets, examples)`,
				`os.Exit(m.Run())`,
			},
			absent: []string{`"reflect"`, `_xtest`},
		},
		{
			name: "external_only_with_example",
			dt: &discoveredTests{
				PkgPath:            "unicode/utf8",
				ExternalImportPath: "unicode/utf8_test",
				ImportXtest:        true,
				NeedXtest:          true,
				Tests:              []discoveredTestFunc{{PkgAlias: "_xtest", Name: "TestDecode"}},
				Examples:           []discoveredExample{{PkgAlias: "_xtest", Name: "ExampleRuneCount", Output: "5\n", Unordered: false}},
			},
			contains: []string{
				`_xtest "unicode/utf8_test"`,
				`{"TestDecode", _xtest.TestDecode}`,
				`{"ExampleRuneCount", _xtest.ExampleRuneCount, "5\n", false}`,
				`testdeps.ImportPath = "unicode/utf8"`,
			},
			absent: []string{`_test `, `"reflect"`},
		},
		{
			name: "both_internal_blank_and_external_with_TestMain",
			dt: &discoveredTests{
				PkgPath:            "example.com/both",
				InternalImportPath: "example.com/both",
				ExternalImportPath: "example.com/both_test",
				ImportTest:         true,
				NeedTest:           false,
				ImportXtest:        true,
				NeedXtest:          true,
				Tests:              []discoveredTestFunc{{PkgAlias: "_xtest", Name: "TestBoth"}},
				TestMain:           &discoveredTestFunc{PkgAlias: "_xtest", Name: "TestMain"},
			},
			contains: []string{
				`"reflect"`,
				`_ "example.com/both"`,
				`_xtest "example.com/both_test"`,
				`_xtest.TestMain(m)`,
				`reflect.ValueOf(m).Elem().FieldByName("exitCode").Int()`,
			},
			absent: []string{`os.Exit(m.Run())`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, err := generateTestMainSource(tc.dt)
			if err != nil {
				t.Fatalf("generateTestMainSource: %v", err)
			}
			fset := token.NewFileSet()
			if _, err := goparser.ParseFile(fset, "_testmain.go", src, goparser.AllErrors); err != nil {
				t.Fatalf("generated _testmain.go parse error: %v\n%s", err, src)
			}
			if _, err := format.Source(src); err != nil {
				t.Fatalf("generated _testmain.go format error: %v\n%s", err, src)
			}
			text := string(src)
			for _, want := range tc.contains {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q in:\n%s", want, text)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(text, bad) {
					t.Errorf("unexpected %q in:\n%s", bad, text)
				}
			}
		})
	}
}

func TestBuildTestBinaryArgsAndOutputPaths(t *testing.T) {
	got := buildTestBinaryArgs(build.TestOptions{
		Verbose:   true,
		Run:       "^TestA$",
		Skip:      "^TestB$",
		Bench:     ".",
		BenchTime: "100ms",
		BenchMem:  true,
		Count:     0,
		HasCount:  true,
		Short:     true,
		Timeout:   "10s",
		Parallel:  3,
		FailFast:  true,
		List:      "Test",
		Args:      []string{"-flag", "val"},
	})
	want := []string{
		"-test.v",
		"-test.run=^TestA$",
		"-test.skip=^TestB$",
		"-test.bench=.",
		"-test.benchtime=100ms",
		"-test.benchmem",
		"-test.count=0",
		"-test.short",
		"-test.timeout=10s",
		"-test.parallel=3",
		"-test.failfast",
		"-test.list=Test",
		"-flag",
		"val",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildTestBinaryArgs = %q, want %q", got, want)
	}

	tgt := &testTarget{pkgPath: "example.com/sub/foo", dir: t.TempDir()}
	workDir := t.TempDir()

	p, tmp, keep, err := resolveTestOutputPath(build.Config{
		Dir:  workDir,
		Test: build.TestOptions{CompileOnly: true},
	}, tgt, nil, false)
	if err != nil || tmp != "" || !keep || p != filepath.Join(workDir, "foo.test") {
		t.Fatalf("-c output = (%q, %q, %v, %v)", p, tmp, keep, err)
	}

	if _, _, _, err := resolveTestOutputPath(build.Config{
		Dir:        workDir,
		OutputPath: "single.test",
	}, tgt, nil, true); err == nil || !strings.Contains(err.Error(), "multiple packages") {
		t.Fatalf("expected multi-package -o error, got %v", err)
	}

	outDir := filepath.Join(workDir, "bins")
	p, tmp, keep, err = resolveTestOutputPath(build.Config{
		Dir:        workDir,
		OutputPath: outDir + string(filepath.Separator),
	}, tgt, nil, true)
	if err != nil || tmp != "" || !keep || p != filepath.Join(outDir, "foo.test") {
		t.Fatalf("-o dir output = (%q, %q, %v, %v)", p, tmp, keep, err)
	}

	// Windows targets append .exe to -c, -o dir, and temporary test binaries.
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	p, tmp, keep, err = resolveTestOutputPath(build.Config{
		Dir:  workDir,
		Test: build.TestOptions{CompileOnly: true},
	}, tgt, winSpec, false)
	if err != nil || tmp != "" || !keep || p != filepath.Join(workDir, "foo.test.exe") {
		t.Fatalf("windows -c output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}
	p, tmp, keep, err = resolveTestOutputPath(build.Config{
		Dir:        workDir,
		OutputPath: outDir + string(filepath.Separator),
	}, tgt, winSpec, true)
	if err != nil || tmp != "" || !keep || p != filepath.Join(outDir, "foo.test.exe") {
		t.Fatalf("windows -o dir output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}
	p, tmp, keep, err = resolveTestOutputPath(build.Config{Dir: workDir}, tgt, winSpec, false)
	if tmp != "" {
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	}
	if err != nil || tmp == "" || keep || !strings.HasSuffix(p, "foo.test.exe") {
		t.Fatalf("windows temp test output = (%q, %q, %v, %v), want *foo.test.exe", p, tmp, keep, err)
	}
}

func TestSyntheticTestMainInternalImportExemption(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/vischeck\n\ngo 1.24\n")
	writeUnitFile(t, dir, "user/user.go", "package user\nimport _ \"testing/internal/testdeps\"\n")
	writeUnitFile(t, dir, "priv/internal/secret/secret.go", "package secret\nconst X = 1\n")

	// 1. Regular user package importing testing/internal/testdeps MUST be rejected.
	if _, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph("./user"); err == nil || !strings.Contains(err.Error(), "internal package") {
		t.Fatalf("expected user package import of testing/internal/testdeps to fail, got %v", err)
	}

	// 2. External _test user package importing testing/internal/testdeps MUST be rejected.
	writeUnitFile(t, dir, "extonly/a.go", "package extonly\nconst A = 1\n")
	writeUnitFile(t, dir, "extonly/a_test.go", "package extonly_test\nimport _ \"testing/internal/testdeps\"\n")
	if _, err := (&packages.Config{Dir: dir, GoToolchain: goTC, Tests: true}).LoadGraph("./extonly"); err == nil || !strings.Contains(err.Error(), "internal package") {
		t.Fatalf("expected user _test package import of testing/internal/testdeps to fail, got %v", err)
	}

	// 3. Explicit .go file (command-line-arguments) importing testing/internal/testdeps MUST be rejected.
	adhoc := writeUnitFile(t, dir, "adhoc.go", "package main\nimport _ \"testing/internal/testdeps\"\nfunc main() {}\n")
	if _, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph(adhoc); err == nil || !strings.Contains(err.Error(), "internal package") {
		t.Fatalf("expected ad-hoc .go file import of testing/internal/testdeps to fail, got %v", err)
	}

	// 4. Synthetic <pkg>.test overlay package importing testing/internal/testdeps MUST succeed.
	virtDir := filepath.Join(dir, testMainVirtualDirName)
	g, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Overlay: map[string][]byte{
			filepath.Join(virtDir, "testmain.go"): []byte("package main\nimport _ \"testing/internal/testdeps\"\nfunc main() {}\n"),
		},
	}).LoadGraph(virtDir)
	if err != nil {
		t.Fatalf("expected synthetic testmain overlay importing testing/internal/testdeps to succeed, got %v", err)
	}
	if g.Node("testing/internal/testdeps") == nil {
		t.Fatal("expected testing/internal/testdeps node in synthetic testmain graph")
	}

	// 5. Synthetic <pkg>.test package MUST STILL be rejected from importing other internal packages.
	for _, forbidden := range []string{"internal/abi", "example.com/vischeck/priv/internal/secret"} {
		_, err := (&packages.Config{
			Dir:         dir,
			GoToolchain: goTC,
			Overlay: map[string][]byte{
				filepath.Join(virtDir, "testmain.go"): []byte("package main\nimport _ \"" + forbidden + "\"\nfunc main() {}\n"),
			},
		}).LoadGraph(virtDir)
		if err == nil || !strings.Contains(err.Error(), "internal package") {
			t.Fatalf("expected synthetic testmain import of %q to be rejected, got %v", forbidden, err)
		}
	}
}

func TestStdlibPackagesLoadWithTestsAndTestMainAssembly(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", "off")

	workDir := t.TempDir()
	for _, stdPkg := range []string{"unicode/utf8", "encoding/hex", "bytes"} {
		t.Run(stdPkg, func(t *testing.T) {
			pkgCfg := &packages.Config{
				Dir:         workDir,
				Target:      spec,
				GoToolchain: goTC,
				Tests:       true,
				Mode:        packages.NeedName | packages.NeedFiles | packages.NeedImports,
			}
			loaded, err := pkgCfg.Load(stdPkg)
			if err != nil {
				t.Fatalf("packages.Load(%q, Tests:true): %v", stdPkg, err)
			}
			if len(loaded) == 0 {
				t.Fatalf("packages.Load(%q, Tests:true) returned 0 packages", stdPkg)
			}

			testsGraph, err := pkgCfg.LoadGraph(stdPkg)
			if err != nil {
				t.Fatalf("LoadGraph(%q, Tests:true): %v", stdPkg, err)
			}
			targets := groupTestTargets(testsGraph)
			if len(targets) != 1 {
				t.Fatalf("expected 1 testTarget for %q, got %d", stdPkg, len(targets))
			}
			dt, err := discoverPackageTests(targets[0], nil)
			if err != nil {
				t.Fatalf("discoverPackageTests(%q): %v", stdPkg, err)
			}
			if len(dt.Tests) == 0 {
				t.Fatalf("expected discovered tests for %q, got 0", stdPkg)
			}
			src, err := generateTestMainSource(dt)
			if err != nil {
				t.Fatalf("generateTestMainSource(%q): %v", stdPkg, err)
			}
			virtualDir := filepath.Join(targets[0].dir, testMainVirtualDirName)
			harnessGraph, err := loadTestHarnessGraph(build.Config{Dir: workDir}, spec, goTC, nil, virtualDir, dt.TestMain != nil)
			if err != nil {
				t.Fatalf("loadTestHarnessGraph(%q): %v", stdPkg, err)
			}
			testGraph, err := assembleTestGraph(targets[0], testsGraph, harnessGraph, dt, virtualDir, src)
			if err != nil {
				t.Fatalf("assembleTestGraph(%q): %v", stdPkg, err)
			}
			if len(testGraph.Roots) != 1 || testGraph.Roots[0].ID != stdPkg+".test" {
				t.Fatalf("unexpected assembled root: %+v", testGraph.Roots)
			}
			if testGraph.Node("testing/internal/testdeps") == nil {
				t.Fatalf("missing testing/internal/testdeps in assembled graph for %q", stdPkg)
			}
		})
	}
}

func TestTestBinaryLDFlagsInjection(t *testing.T) {
	orig := []string{"-X", "example.com/app.Ver=1.0"}
	got := withTestBinaryLDFlags(orig)
	if len(orig) != 2 || orig[0] != "-X" || orig[1] != "example.com/app.Ver=1.0" {
		t.Fatalf("withTestBinaryLDFlags mutated caller slice: %v", orig)
	}
	spec, err := build.ParseLDFlags(got)
	if err != nil {
		t.Fatalf("ParseLDFlags(%v): %v", got, err)
	}
	if spec.StringOverrides["testing.testBinary"] != "1" {
		t.Fatalf("testing.testBinary = %q, want %q (flags=%v)", spec.StringOverrides["testing.testBinary"], "1", got)
	}
	if spec.StringOverrides["example.com/app.Ver"] != "1.0" {
		t.Fatalf("example.com/app.Ver = %q, want %q", spec.StringOverrides["example.com/app.Ver"], "1.0")
	}

	// Explicit user override of testing.testBinary takes precedence.
	custom := withTestBinaryLDFlags([]string{"-X", "testing.testBinary=0"})
	spec2, err := build.ParseLDFlags(custom)
	if err != nil {
		t.Fatalf("ParseLDFlags(%v): %v", custom, err)
	}
	if spec2.StringOverrides["testing.testBinary"] != "0" {
		t.Fatalf("user override testing.testBinary = %q, want 0", spec2.StringOverrides["testing.testBinary"])
	}
}

func TestDefaultTestTimeoutAndOverrides(t *testing.T) {
	t.Run("default_10m0s", func(t *testing.T) {
		args := buildTestBinaryArgs(build.TestOptions{})
		if !slices.Contains(args, "-test.timeout=10m0s") {
			t.Fatalf("omitted -timeout args = %q, want -test.timeout=10m0s", args)
		}
	})
	t.Run("explicit_zero_disables_timeout", func(t *testing.T) {
		args := buildTestBinaryArgs(build.TestOptions{Timeout: "0"})
		if !slices.Contains(args, "-test.timeout=0") || slices.Contains(args, "-test.timeout=10m0s") {
			t.Fatalf("explicit -timeout=0 args = %q, want -test.timeout=0", args)
		}
	})
	t.Run("explicit_30s", func(t *testing.T) {
		args := buildTestBinaryArgs(build.TestOptions{Timeout: "30s"})
		if !slices.Contains(args, "-test.timeout=30s") || slices.Contains(args, "-test.timeout=10m0s") {
			t.Fatalf("explicit -timeout=30s args = %q, want -test.timeout=30s", args)
		}
	})
}

func TestGenerateTestMainWithCoverParsesAndFormats(t *testing.T) {
	dt := &discoveredTests{
		PkgPath:            "example.com/pkg",
		InternalImportPath: "example.com/pkg",
		ImportTest:         true,
		NeedTest:           true,
		Tests:              []discoveredTestFunc{{PkgAlias: "_test", Name: "TestOne"}},
	}
	cov := &testMainCoverInfo{
		Mode:        "atomic",
		CoveredDesc: " in example.com/pkg, example.com/dep",
		ExtraImports: []coveredImport{
			{Alias: "_cover0", ImportPath: "example.com/dep"},
		},
		Files: []coveredFileRef{
			{FileName: "example.com/pkg/a.go", PkgAlias: "_test", VarName: "GoCover_111111111111"},
			{FileName: "example.com/dep/b.go", PkgAlias: "_cover0", VarName: "GoCover_222222222222"},
		},
	}
	src, err := generateTestMainSourceWithCover(dt, cov)
	if err != nil {
		t.Fatalf("generateTestMainSourceWithCover: %v", err)
	}
	fset := token.NewFileSet()
	if _, err := goparser.ParseFile(fset, "_testmain.go", src, goparser.AllErrors); err != nil {
		t.Fatalf("parse _testmain.go: %v\n%s", err, src)
	}
	if _, err := format.Source(src); err != nil {
		t.Fatalf("format _testmain.go: %v\n%s", err, src)
	}
	text := string(src)
	for _, want := range []string{
		`"sync/atomic"`,
		`_cover0 "example.com/dep"`,
		`testdeps.Cover = true`,
		`testdeps.CoverMode = "atomic"`,
		`testdeps.CoverSnapshotFunc = _llgoCoverSnapshot`,
		`testdeps.CoverProcessTestDirFunc = _llgoCoverReport`,
		`atomic.LoadUint32(p)`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("generated _testmain.go missing %q:\n%s", want, text)
		}
	}
}

func writeUnitFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}
