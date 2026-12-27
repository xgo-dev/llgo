package goroot

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func generateRunOutput(ws caseWorkspace, tool string, env []string, sourceFiles, programArgs []string, timeout time.Duration, packageRun bool, label, goModVersion string) (string, time.Duration, error) {
	if packageRun {
		if err := ensureModuleWorkspace(ws.workDir, "llgo-goroot-runoutput", goModVersion); err != nil {
			return "", 0, err
		}
		env = upsertEnv(env, "GO111MODULE=on")
	}
	args := []string{"run"}
	if packageRun {
		args = append(args, ".")
	} else {
		args = append(args, sourceFiles...)
	}
	args = append(args, programArgs...)
	stdout, stderr, exitCode, runDur, err := runProgram(
		ws.workDir,
		tool,
		env,
		timeout,
		args...,
	)
	if cmdErr := requireSuccessfulExit(err, exitCode); cmdErr != nil {
		return "", runDur, commandFailure(label+" generate run", runDur, cmdErr, stdout, stderr, exitCode)
	}
	genBase := label + "_tmp__.go"
	genFile := filepath.Join(ws.workDir, genBase)
	if err := os.WriteFile(genFile, stdout, 0o644); err != nil {
		return "", runDur, err
	}
	return genBase, runDur, nil
}

func ensureModuleWorkspace(dir, modulePath, goVersion string) error {
	modFile := filepath.Join(dir, "go.mod")
	if _, err := os.Stat(modFile); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data := fmt.Sprintf("module %s\ngo %s\n", modulePath, goVersion)
	return os.WriteFile(modFile, []byte(data), 0o644)
}

func toolchainGoModVersion(goroot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(goroot, "VERSION"))
	if err != nil {
		return "", fmt.Errorf("read %s/VERSION: %w", goroot, err)
	}
	version := strings.TrimSpace(string(data))
	version = strings.TrimPrefix(version, "devel ")
	version = strings.TrimPrefix(version, "go")
	if version == "" {
		return "", fmt.Errorf("parse %s/VERSION: empty version", goroot)
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("parse %s/VERSION: unexpected version %q", goroot, string(data))
	}
	return parts[0] + "." + parts[1], nil
}

func runGeneratedProgram(ws caseWorkspace, tool string, env []string, fileName, label string, buildTimeout, runTimeout time.Duration) ([]byte, []byte, int, time.Duration, time.Duration, error) {
	isLLGO := label == "llgo"
	out := gorootArtifactPath(ws.rootDir, label+"-generated", isLLGO)
	buildEnv := gorootTargetEnv(env)
	if !isLLGO {
		buildEnv = baselineCgoEnv(buildEnv)
	}
	buildStdout, buildStderr, buildExit, buildDur, err := runProgram(ws.workDir, tool, buildEnv, buildTimeout, gorootBuildArgs(isLLGO, nil, out, fileName)...)
	if cmdErr := requireSuccessfulExit(err, buildExit); cmdErr != nil {
		return nil, nil, 0, buildDur, 0, commandFailure(label+" generated build", buildDur, cmdErr, buildStdout, buildStderr, buildExit)
	}
	if err := ensureBuiltBinary(out, label+" generated build"); err != nil {
		return nil, nil, 0, buildDur, 0, err
	}
	stdout, stderr, exitCode, runDur, err := runGOROOTArtifact(ws.workDir, out, isLLGO, env, runTimeout)
	if cmdErr := requireSuccessfulExit(err, exitCode); cmdErr != nil {
		return nil, nil, 0, buildDur, runDur, commandFailure(label+" generated run", runDur, cmdErr, stdout, stderr, exitCode)
	}
	return stdout, stderr, exitCode, buildDur, runDur, nil
}

func overlayDir(dstRoot, srcRoot string) error {
	dstRoot = filepath.Clean(dstRoot)
	if err := os.MkdirAll(dstRoot, 0o777); err != nil {
		return err
	}
	srcRoot, err := filepath.Abs(srcRoot)
	if err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, err error) error {
		if err != nil || srcPath == srcRoot {
			return err
		}
		suffix := strings.TrimPrefix(srcPath, srcRoot)
		for len(suffix) > 0 && suffix[0] == filepath.Separator {
			suffix = suffix[1:]
		}
		dstPath := filepath.Join(dstRoot, suffix)
		var info fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			info, err = os.Stat(srcPath)
		} else {
			info, err = d.Info()
		}
		if err != nil {
			return err
		}
		perm := info.Mode() & os.ModePerm
		if info.IsDir() {
			return os.MkdirAll(dstPath, perm|0o200)
		}
		if err := os.Symlink(srcPath, dstPath); err == nil {
			return nil
		}
		src, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, src)
		if closeErr := dst.Close(); err == nil {
			err = closeErr
		}
		return err
	})
}

func stageSelectedFiles(dstRoot, srcRoot string, files []string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	for _, name := range files {
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsupported relative source path %q", name)
		}
		srcPath := filepath.Join(srcRoot, clean)
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, clean)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dstPath, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

type dirPackage struct {
	name  string
	files []string
	dir   string
}

func stageRundirLayout(dstRoot, srcRoot string, singleFilePkgs bool) error {
	entries, err := os.ReadDir(srcRoot)
	if err != nil {
		return err
	}
	var goFiles []string
	var auxFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		switch filepath.Ext(name) {
		case ".go":
			goFiles = append(goFiles, name)
		case ".s":
			auxFiles = append(auxFiles, name)
		}
	}
	sort.Strings(goFiles)
	sort.Strings(auxFiles)
	pkgs, err := groupDirPackages(srcRoot, goFiles, singleFilePkgs)
	if err != nil {
		return err
	}
	hasMissingBody := false
	for _, pkg := range pkgs {
		targetDir := dstRoot
		if pkg.name != "main" {
			targetDir = filepath.Join(dstRoot, pkg.dir)
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return err
		}
		for _, fileName := range pkg.files {
			data, err := os.ReadFile(filepath.Join(srcRoot, fileName))
			if err != nil {
				return err
			}
			data, err = rewriteRelativeImports(data, "test")
			if err != nil {
				return err
			}
			missingBody, err := sourceHasMissingFunctionBody(data)
			if err != nil {
				return err
			}
			hasMissingBody = hasMissingBody || missingBody
			if err := os.WriteFile(filepath.Join(targetDir, stagedRundirFileName(fileName)), data, 0o644); err != nil {
				return err
			}
		}
	}
	for _, name := range auxFiles {
		data, err := os.ReadFile(filepath.Join(srcRoot, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dstRoot, name), data, 0o644); err != nil {
			return err
		}
	}
	if hasMissingBody && len(auxFiles) == 0 {
		if err := os.WriteFile(filepath.Join(dstRoot, "testdir_empty.s"), nil, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func stagedRundirFileName(name string) string {
	if strings.HasSuffix(name, "_test.go") {
		return strings.TrimSuffix(name, "_test.go") + "_testdir.go"
	}
	return name
}

func sourceHasMissingFunctionBody(src []byte) (bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return false, err
	}
	missing := false
	ast.Inspect(file, func(node ast.Node) bool {
		if decl, ok := node.(*ast.FuncDecl); ok && decl.Body == nil {
			missing = true
			return false
		}
		return !missing
	})
	return missing, nil
}

func groupDirPackages(srcRoot string, goFiles []string, singleFilePkgs bool) ([]dirPackage, error) {
	var pkgs []dirPackage
	indexByName := map[string]int{}
	for _, name := range goFiles {
		pkgName, err := getPackageNameFromSource(filepath.Join(srcRoot, name))
		if err != nil {
			return nil, err
		}
		if singleFilePkgs {
			pkgs = append(pkgs, dirPackage{name: pkgName, files: []string{name}, dir: strings.TrimSuffix(name, ".go")})
			continue
		}
		if i, ok := indexByName[pkgName]; ok {
			pkgs[i].files = append(pkgs[i].files, name)
			continue
		}
		pkgs = append(pkgs, dirPackage{name: pkgName, files: []string{name}, dir: strings.TrimSuffix(name, ".go")})
		indexByName[pkgName] = len(pkgs) - 1
	}
	return pkgs, nil
}

func getPackageNameFromSource(filePath string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, parser.PackageClauseOnly)
	if err != nil {
		return "", err
	}
	return file.Name.Name, nil
}

func rewriteRelativeImports(src []byte, modulePath string) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(p, "./") {
			imp.Path.Value = strconv.Quote(path.Join(modulePath, strings.TrimPrefix(p, "./")))
			changed = true
		}
	}
	if !changed {
		return src, nil
	}
	var out bytes.Buffer
	if err := format.Node(&out, fset, file); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func ensureBuiltBinary(path, step string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s succeeded but did not produce %s", step, path)
		}
		return fmt.Errorf("%s output %s: %w", step, path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s produced directory %s, want executable file", step, path)
	}
	return nil
}
