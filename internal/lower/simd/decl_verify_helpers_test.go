package simd_test

import (
	"bytes"
	"fmt"
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/midway"
)

func clangMajorVersion(toolPath string) int {
	out, err := exec.Command(toolPath, "--version").CombinedOutput()
	if err != nil {
		return 0
	}
	for _, tok := range strings.Fields(string(out)) {
		head, _, _ := strings.Cut(tok, ".")
		if n, err := strconv.Atoi(head); err == nil && n >= 10 && n < 100 {
			return n
		}
	}
	return 0
}

func resolveClangForVerify() string {
	var cands []string
	cands = append(cands, "clang")
	for _, v := range []string{"23", "22", "21", "20", "19", "18"} {
		cands = append(cands, "clang-"+v)
	}
	cands = append(cands,
		"/opt/homebrew/opt/llvm@23/bin/clang",
		"/opt/homebrew/opt/llvm/bin/clang",
		"/opt/homebrew/bin/clang",
		"/usr/local/opt/llvm/bin/clang",
	)
	for _, cand := range cands {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}

func verifySIMDModuleIR(irText, modName string) error {
	runVerify := func(cmd *exec.Cmd, tool string) error {
		cmd.Stdin = strings.NewReader(irText)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s verify %s: %v\n%s", tool, modName, err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}

	clangPath := resolveClangForVerify()
	clangMajor := 0
	if clangPath != "" {
		clangMajor = clangMajorVersion(clangPath)
		dir := filepath.Dir(clangPath)
		for _, name := range []string{"opt", "opt-" + strconv.Itoa(clangMajor)} {
			cand := filepath.Join(dir, name)
			if p, err := exec.LookPath(cand); err == nil {
				if clangMajor == 0 || clangMajorVersion(p) == clangMajor {
					return runVerify(exec.Command(p, "-passes=verify", "-disable-output"), "opt")
				}
			}
		}
		for _, name := range []string{"llvm-as", "llvm-as-" + strconv.Itoa(clangMajor)} {
			cand := filepath.Join(dir, name)
			if p, err := exec.LookPath(cand); err == nil {
				if clangMajor == 0 || clangMajorVersion(p) == clangMajor {
					return runVerify(exec.Command(p, "-o", os.DevNull), "llvm-as")
				}
			}
		}
		if clangMajor > 0 {
			for _, name := range []string{"opt-" + strconv.Itoa(clangMajor), "opt"} {
				if p, err := exec.LookPath(name); err == nil && clangMajorVersion(p) == clangMajor {
					return runVerify(exec.Command(p, "-passes=verify", "-disable-output"), "opt")
				}
			}
			for _, name := range []string{"llvm-as-" + strconv.Itoa(clangMajor), "llvm-as"} {
				if p, err := exec.LookPath(name); err == nil && clangMajorVersion(p) == clangMajor {
					return runVerify(exec.Command(p, "-o", os.DevNull), "llvm-as")
				}
			}
		}
		// Never fall back to a mismatched older opt (e.g. opt-18 when clang is LLVM 23);
		// use clang directly to parse and verify the emitted LLVM IR.
		return runVerify(exec.Command(clangPath, "-x", "ir", "-O0", "-S", "-emit-llvm", "-Wno-override-module", "-o", os.DevNull, "-"), "clang")
	}

	for _, cand := range []string{"opt", "llvm-as"} {
		if p, err := exec.LookPath(cand); err == nil {
			if cand == "opt" {
				return runVerify(exec.Command(p, "-passes=verify", "-disable-output"), "opt")
			}
			return runVerify(exec.Command(p, "-o", os.DevNull), "llvm-as")
		}
	}
	return nil
}

func verifyPortableSIMDMidwayRewrite() (rewrittenStubs int, err error) {
	simdDir := filepath.Join(runtime.GOROOT(), "src", "simd")
	ctx := gobuild.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "amd64"
	ctx.GOROOT = runtime.GOROOT()
	ctx.CgoEnabled = false
	ctx.BuildTags = []string{"goexperiment.simd"}

	bpkg, err := ctx.ImportDir(simdDir, 0)
	if err != nil {
		return 0, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range bpkg.GoFiles {
		if name != "simd_types.go" && name != "simd_stubs.go" {
			continue
		}
		f, perr := parser.ParseFile(fset, filepath.Join(simdDir, name), nil, parser.ParseComments)
		if perr != nil {
			return 0, perr
		}
		if name == "simd_stubs.go" {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Body == nil {
					rewrittenStubs++
				}
			}
		}
		files = append(files, f)
	}
	bridgePkg := gotypes.NewPackage("simd/internal/bridge", "bridge")
	zs := gotypes.NewTypeName(0, bridgePkg, "ZeroSized", nil)
	gotypes.NewNamed(zs, gotypes.NewStruct(nil, nil), nil)
	bridgePkg.Scope().Insert(zs)
	bridgePkg.MarkComplete()

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg := gotypes.NewPackage("simd", "simd")
	conf := gotypes.Config{Importer: stubMapImporter{"simd/internal/bridge": bridgePkg}}
	if err := gotypes.NewChecker(&conf, fset, tpkg, info).Files(files); err != nil {
		return 0, err
	}
	changed, _, err := midway.Rewrite(fset, tpkg, info, files, "amd64")
	if err != nil {
		return 0, err
	}
	if !changed {
		return 0, fmt.Errorf("midway.Rewrite did not rewrite package simd")
	}
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body == nil {
				return 0, fmt.Errorf("bodyless stub %s remained after midway.Rewrite", fd.Name.Name)
			}
		}
	}
	return rewrittenStubs, nil
}

type stubMapImporter map[string]*gotypes.Package

func (m stubMapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, os.ErrNotExist
}
