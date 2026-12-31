package goroot

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func runCompileCase(t *testing.T, repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	stdout, stderr, exitCode, elapsed, err := runLLGOCompiler(repoRoot, goroot, llgoBin, tc, opts, false, buildTimeout)
	if err != nil {
		return commandFailure("llgo tool compile", elapsed, err, stdout, stderr, exitCode)
	}
	if exitCode != 0 {
		return commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode)
	}
	return nil
}

func runErrorCheckCase(t *testing.T, repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	stdout, stderr, exitCode, elapsed, err := runLLGOCompiler(repoRoot, goroot, llgoBin, tc, opts, true, buildTimeout)
	if err != nil {
		return commandFailure("llgo tool compile", elapsed, err, stdout, stderr, exitCode)
	}
	if opts.WantError && exitCode == 0 {
		return fmt.Errorf("llgo tool compile succeeded unexpectedly")
	}
	if !opts.WantError && exitCode != 0 {
		return commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode)
	}
	output := append(append([]byte(nil), stdout...), stderr...)
	output = filterNoise(normalizeOutput(output))
	return checkExpectedErrors(string(output), tc.SourcePath(), tc.FileName)
}

func (tc testCase) SourcePath() string {
	return filepath.Join(tc.Dir, tc.FileName)
}

func runLLGOCompiler(repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, errorCheck bool, timeout time.Duration) ([]byte, []byte, int, time.Duration, error) {
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	sourcePath := tc.SourcePath()
	if strings.HasSuffix(filepath.Base(tc.Dir), ".dir") {
		sourcePath, err = stageNestedCompilerCase(ws.workDir, tc)
		if err != nil {
			return nil, nil, 0, 0, err
		}
	}
	// LLGo resolves imports from source and does not emit gc object files.
	// Keep the case's explicit flags, but do not synthesize gc-only options.
	args := []string{"tool", "compile", "-e"}
	if errorCheck {
		args = append(args, "-C", "-d=panic")
	}
	args = append(args, opts.CompilerFlags...)
	if errorCheck && !hasSSACheckFlag(opts.CompilerFlags) {
		args = append(args, "-d=ssa/check/on")
	}
	args = append(args, sourcePath)
	env := gorootTargetEnv(runnerEnv(repoRoot, goroot, ws.gopath, opts.ExtraEnv))
	return runProgram(ws.workDir, llgoBin, env, timeout, args...)
}

func stageNestedCompilerCase(workDir string, tc testCase) (string, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(tc.Dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" {
			continue
		}
		src := filepath.Join(tc.Dir, name)
		targetDir := workDir
		if name != tc.FileName {
			targetDir = filepath.Join(workDir, strings.TrimSuffix(name, ".go"))
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return "", err
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(targetDir, name), data, 0o644); err != nil {
			return "", err
		}
	}
	return filepath.Join(workDir, tc.FileName), nil
}

func hasSSACheckFlag(flags []string) bool {
	for _, compilerFlag := range flags {
		if strings.HasPrefix(compilerFlag, "-d=") && strings.Contains(compilerFlag, "ssa/check/") {
			return true
		}
	}
	return false
}

func runErrorCheckAndRunCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	var goFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") && filepath.Ext(entry.Name()) == ".go" {
			goFiles = append(goFiles, entry.Name())
		}
	}
	sort.Strings(goFiles)
	pkgs, err := groupDirPackages(srcDir, goFiles, opts.SingleFilePkgs)
	if err != nil {
		return err
	}
	if len(pkgs) == 0 {
		return fmt.Errorf("%s: no Go packages in %s", tc.RelPath, srcDir)
	}

	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if err := stageRundirLayout(ws.workDir, srcDir, opts.SingleFilePkgs); err != nil {
		return err
	}
	modVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}
	if err := ensureModuleWorkspace(ws.workDir, "test", modVersion); err != nil {
		return err
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, append(opts.ExtraEnv, "GO111MODULE=on"))
	compilerEnv := gorootTargetEnv(env)
	var diagnosticErrs []error
	for index, pkg := range pkgs {
		pkgDir := ws.workDir
		if pkg.name != "main" {
			pkgDir = filepath.Join(ws.workDir, pkg.dir)
		}
		// LLGo loads imports from source and does not consume gc object metadata.
		args := []string{"tool", "compile", "-e", "-C", "-d=panic"}
		args = append(args, opts.CompilerFlags...)
		var sources []diagnosticSource
		for _, fileName := range pkg.files {
			fullPath := filepath.Join(pkgDir, fileName)
			args = append(args, fullPath)
			sources = append(sources, diagnosticSource{full: fullPath, short: fileName})
		}
		stdout, stderr, exitCode, elapsed, runErr := runProgram(pkgDir, llgoBin, compilerEnv, buildTimeout, args...)
		expectFailure := opts.WantError && index == len(pkgs)-2
		if runErr != nil {
			diagnosticErrs = append(diagnosticErrs, commandFailure("llgo tool compile", elapsed, runErr, stdout, stderr, exitCode))
			continue
		}
		if expectFailure && exitCode == 0 {
			diagnosticErrs = append(diagnosticErrs, fmt.Errorf("%s: package %s compiled successfully, want failure", tc.RelPath, pkg.name))
		}
		if !expectFailure && exitCode != 0 {
			diagnosticErrs = append(diagnosticErrs, commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode))
		}
		output := append(append([]byte(nil), stdout...), stderr...)
		output = filterNoise(normalizeOutput(output))
		if checkErr := checkExpectedErrorsForFiles(string(output), sources); checkErr != nil {
			diagnosticErrs = append(diagnosticErrs, fmt.Errorf("%s: package %s diagnostics: %w", tc.RelPath, pkg.name, checkErr))
		}
	}

	runErr := runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, nil, nil, opts.ProgramArgs, buildTimeout, opts.Timeout)
	if runErr != nil {
		diagnosticErrs = append(diagnosticErrs, runErr)
	}
	return errors.Join(diagnosticErrs...)
}

func runSingleFileCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	goBin := gorootArtifactPath(ws.rootDir, "go", false)
	llgoOut := gorootArtifactPath(ws.rootDir, "llgo", true)
	metrics := caseMetrics{}
	sourceFiles, programArgs := splitSourceFiles(tc.FileName, opts.ProgramArgs)
	buildTarget := tc.FileName
	nestedDirCase := strings.HasSuffix(filepath.Base(tc.Dir), ".dir")
	extraEnv := append([]string{}, opts.ExtraEnv...)
	if nestedDirCase {
		preserveLayout, err := directoryHasSubdirectories(tc.Dir)
		if err != nil {
			return err
		}
		modulePath := "test"
		if preserveLayout {
			if err := overlayDir(ws.workDir, tc.Dir); err != nil {
				return err
			}
			modulePath = filepath.Base(tc.Dir)
		} else if err := stageRundirLayout(ws.workDir, tc.Dir, false); err != nil {
			return err
		}
		modVersion, err := toolchainGoModVersion(goroot)
		if err != nil {
			return err
		}
		if err := ensureModuleWorkspace(ws.workDir, modulePath, modVersion); err != nil {
			return err
		}
		extraEnv = append(extraEnv, "GO111MODULE=on")
		buildTarget = "."
	} else if len(sourceFiles) > 1 {
		if err := stageSelectedFiles(ws.workDir, tc.Dir, sourceFiles); err != nil {
			return err
		}
		buildTarget = "."
	} else {
		// Match the go command's named-file mode: files next to the selected
		// source are not part of the package. In particular, GOROOT/test keeps
		// generators such as cmplxdivide.c alongside unrelated run cases.
		if err := stageSelectedFiles(ws.workDir, tc.Dir, sourceFiles); err != nil {
			return err
		}
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, extraEnv)
	if !nestedDirCase && len(sourceFiles) == 1 {
		if count, err := normalizePrintConstants(filepath.Join(ws.workDir, sourceFiles[0]), targetGoArch(env)); err != nil {
			return err
		} else if count != 0 {
			t.Logf("made %d out-of-range print constants explicitly 64-bit for %s", count, targetGoArch(env))
		}
	}

	targetEnv := gorootTargetEnv(env)
	var (
		goBuildStdout, goBuildStderr     []byte
		goBuildExit                      int
		goBuildDur                       time.Duration
		goBuildErr                       error
		llgoBuildStdout, llgoBuildStderr []byte
		llgoBuildExit                    int
		llgoBuildDur                     time.Duration
		llgoBuildErr                     error
		buildWG                          sync.WaitGroup
	)
	buildWG.Add(2)
	go func() {
		defer buildWG.Done()
		goBuildStdout, goBuildStderr, goBuildExit, goBuildDur, goBuildErr = runProgram(ws.workDir, goCmd, baselineCgoEnv(targetEnv), buildTimeout, gorootBuildArgs(false, opts.BuildFlags, goBin, buildTarget)...)
	}()
	go func() {
		defer buildWG.Done()
		llgoBuildStdout, llgoBuildStderr, llgoBuildExit, llgoBuildDur, llgoBuildErr = runProgram(ws.workDir, llgoBin, targetEnv, buildTimeout, gorootBuildArgs(true, opts.BuildFlags, llgoOut, buildTarget)...)
	}()
	buildWG.Wait()
	metrics.goBuild += goBuildDur
	metrics.llgoBuild += llgoBuildDur
	if cmdErr := requireSuccessfulExit(goBuildErr, goBuildExit); cmdErr != nil {
		return commandFailure("baseline go build", goBuildDur, cmdErr, goBuildStdout, goBuildStderr, goBuildExit)
	}
	if err := ensureBuiltBinary(goBin, "baseline go build"); err != nil {
		return err
	}
	if cmdErr := requireSuccessfulExit(llgoBuildErr, llgoBuildExit); cmdErr != nil {
		return commandFailure("llgo build", llgoBuildDur, cmdErr, llgoBuildStdout, llgoBuildStderr, llgoBuildExit)
	}
	if err := ensureBuiltBinary(llgoOut, "llgo build"); err != nil {
		return err
	}

	runDir := ws.workDir
	if tc.Directive == "run" {
		runDir = filepath.Join(goroot, "test")
	}
	runEnv := restoreProcessEnv(append([]string{}, env...), "GO111MODULE")
	runEnv = restoreProcessEnv(runEnv, "GOPATH")
	goStdout, goStderr, goExit, goRunDur, err := runGOROOTArtifact(runDir, goBin, false, runEnv, opts.Timeout, programArgs...)
	metrics.goRun += goRunDur
	if cmdErr := requireSuccessfulExit(err, goExit); cmdErr != nil {
		return commandFailure("baseline go run", goRunDur, cmdErr, goStdout, goStderr, goExit)
	}
	llgoStdout, llgoStderr, llgoExit, llgoRunDur, err := runGOROOTArtifact(runDir, llgoOut, true, runEnv, opts.Timeout, programArgs...)
	metrics.llgoRun += llgoRunDur
	if cmdErr := requireSuccessfulExit(err, llgoExit); cmdErr != nil {
		return commandFailure("llgo run", llgoRunDur, cmdErr, llgoStdout, llgoStderr, llgoExit)
	}

	logSlowCase(t, tc.RelPath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func runOutputCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	sourceFiles, programArgs := splitSourceFiles(tc.FileName, opts.ProgramArgs)
	env := runnerEnv(repoRoot, goroot, ws.gopath, opts.ExtraEnv)
	metrics := caseMetrics{}

	genWS, err := stageRunOutputWorkspace(ws, "go", tc.Dir, sourceFiles)
	if err != nil {
		return err
	}

	goModVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}

	goGen, goGenRun, err := generateRunOutput(genWS, goCmd, env, sourceFiles, programArgs, opts.Timeout, false, "go", goModVersion)
	metrics.goRun += goGenRun
	if err != nil {
		return err
	}

	goWS, err := stageRunOutputWorkspace(ws, "go-generated", genWS.workDir, []string{goGen})
	if err != nil {
		return err
	}
	llgoWS, err := stageRunOutputWorkspace(ws, "llgo-generated", genWS.workDir, []string{goGen})
	if err != nil {
		return err
	}

	var (
		goStdout, goStderr     []byte
		goExit                 int
		goBuildDur, goRunDur   time.Duration
		goErr                  error
		llgoStdout, llgoStderr []byte
		llgoExit               int
		llgoBuildDur           time.Duration
		llgoRunDur             time.Duration
		llgoErr                error
		genWG                  sync.WaitGroup
	)
	genWG.Add(2)
	go func() {
		defer genWG.Done()
		goStdout, goStderr, goExit, goBuildDur, goRunDur, goErr = runGeneratedProgram(goWS, goCmd, env, goGen, "go", buildTimeout, opts.Timeout)
	}()
	go func() {
		defer genWG.Done()
		llgoStdout, llgoStderr, llgoExit, llgoBuildDur, llgoRunDur, llgoErr = runGeneratedProgram(llgoWS, llgoBin, env, goGen, "llgo", buildTimeout, opts.Timeout)
	}()
	genWG.Wait()
	metrics.goBuild += goBuildDur
	metrics.goRun += goRunDur
	metrics.llgoBuild += llgoBuildDur
	metrics.llgoRun += llgoRunDur
	if goErr != nil {
		return goErr
	}
	if llgoErr != nil {
		return llgoErr
	}

	logSlowCase(t, tc.RelPath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func stageRunOutputWorkspace(base caseWorkspace, label, srcDir string, sourceFiles []string) (caseWorkspace, error) {
	workDir := filepath.Join(base.rootDir, label+"-work")
	if err := stageSelectedFiles(workDir, srcDir, sourceFiles); err != nil {
		return caseWorkspace{}, err
	}
	toolWS := base
	toolWS.workDir = workDir
	return toolWS, nil
}

func splitSourceFiles(entry string, args []string) ([]string, []string) {
	files := []string{entry}
	i := 0
	for i < len(args) {
		arg := filepath.Clean(args[i])
		if strings.HasSuffix(arg, ".go") && !filepath.IsAbs(arg) {
			files = append(files, arg)
			i++
			continue
		}
		break
	}
	return files, args[i:]
}

func runInDirCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if err := overlayDir(ws.workDir, srcDir); err != nil {
		return err
	}
	modVersion := opts.GoModVersion
	if modVersion == "" {
		modVersion = "1.14"
	}
	modName := filepath.Base(srcDir)
	if err := os.WriteFile(filepath.Join(ws.workDir, "go.mod"), []byte(fmt.Sprintf("module %s\ngo %s\n", modName, modVersion)), 0o644); err != nil {
		return err
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, append(opts.ExtraEnv, "GO111MODULE=on"))
	buildFlags := append([]string{}, opts.BuildFlags...)
	return runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, buildFlags, buildFlags, opts.ProgramArgs, buildTimeout, opts.Timeout)
}

func runDirCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, preserveLayout bool, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if preserveLayout {
		if err := overlayDir(ws.workDir, srcDir); err != nil {
			return err
		}
	} else {
		if err := stageRundirLayout(ws.workDir, srcDir, opts.SingleFilePkgs); err != nil {
			return err
		}
	}
	modVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}
	if err := ensureModuleWorkspace(ws.workDir, "test", modVersion); err != nil {
		return err
	}
	extraEnv := append([]string{}, opts.ExtraEnv...)
	extraEnv = append(extraEnv, "GO111MODULE=on")
	env := runnerEnv(repoRoot, goroot, ws.gopath, extraEnv)
	goBuildFlags, llgoBuildFlags := directoryBuildFlags(opts)
	return runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, goBuildFlags, llgoBuildFlags, opts.ProgramArgs, buildTimeout, opts.Timeout)
}

func directoryBuildFlags(opts directiveOptions) (goFlags, llgoFlags []string) {
	goFlags = append(goFlags, opts.BuildFlags...)
	llgoFlags = append(llgoFlags, opts.BuildFlags...)
	if len(opts.CompilerFlags) != 0 {
		value := strings.Join(opts.CompilerFlags, " ")
		goFlags = append(goFlags, "-gcflags="+value)
		llgoFlags = append(llgoFlags, "-gcflags="+value)
	}
	if len(opts.LinkerFlags) != 0 {
		value := strings.Join(opts.LinkerFlags, " ")
		goFlags = append(goFlags, "-ldflags="+value)
		llgoFlags = append(llgoFlags, "-ldflags="+value)
	}
	return goFlags, llgoFlags
}

func runBuildAndCompare(t *testing.T, casePath, workDir, rootDir string, env []string, goCmd, llgoBin string, goBuildFlags, llgoBuildFlags, programArgs []string, buildTimeout, runTimeout time.Duration) error {
	t.Helper()
	goBin := gorootArtifactPath(rootDir, "go", false)
	llgoOut := gorootArtifactPath(rootDir, "llgo", true)
	metrics := caseMetrics{}
	targetEnv := gorootTargetEnv(env)
	llgoBuildFlags = gorootWasmCaseBuildFlags(casePath, llgoBuildFlags)
	var (
		goBuildStdout, goBuildStderr     []byte
		goBuildExit                      int
		goBuildDur                       time.Duration
		goBuildErr                       error
		llgoBuildStdout, llgoBuildStderr []byte
		llgoBuildExit                    int
		llgoBuildDur                     time.Duration
		llgoBuildErr                     error
		buildWG                          sync.WaitGroup
	)
	buildWG.Add(2)
	go func() {
		defer buildWG.Done()
		goBuildStdout, goBuildStderr, goBuildExit, goBuildDur, goBuildErr = runProgram(workDir, goCmd, baselineCgoEnv(targetEnv), buildTimeout, gorootBuildArgs(false, goBuildFlags, goBin, ".")...)
	}()
	go func() {
		defer buildWG.Done()
		llgoBuildStdout, llgoBuildStderr, llgoBuildExit, llgoBuildDur, llgoBuildErr = runProgram(workDir, llgoBin, targetEnv, buildTimeout, gorootBuildArgs(true, llgoBuildFlags, llgoOut, ".")...)
	}()
	buildWG.Wait()
	metrics.goBuild += goBuildDur
	metrics.llgoBuild += llgoBuildDur
	if cmdErr := requireSuccessfulExit(goBuildErr, goBuildExit); cmdErr != nil {
		return commandFailure("baseline go build", goBuildDur, cmdErr, goBuildStdout, goBuildStderr, goBuildExit)
	}
	if err := ensureBuiltBinary(goBin, "baseline go build"); err != nil {
		return err
	}
	if cmdErr := requireSuccessfulExit(llgoBuildErr, llgoBuildExit); cmdErr != nil {
		return commandFailure("llgo build", llgoBuildDur, cmdErr, llgoBuildStdout, llgoBuildStderr, llgoBuildExit)
	}
	if err := ensureBuiltBinary(llgoOut, "llgo build"); err != nil {
		return err
	}

	goStdout, goStderr, goExit, goRunDur, err := runGOROOTArtifact(workDir, goBin, false, env, runTimeout, programArgs...)
	metrics.goRun += goRunDur
	if cmdErr := requireSuccessfulExit(err, goExit); cmdErr != nil {
		return commandFailure("baseline go run", goRunDur, cmdErr, goStdout, goStderr, goExit)
	}
	llgoStdout, llgoStderr, llgoExit, llgoRunDur, err := runGOROOTArtifact(workDir, llgoOut, true, env, runTimeout, programArgs...)
	metrics.llgoRun += llgoRunDur
	if cmdErr := requireSuccessfulExit(err, llgoExit); cmdErr != nil {
		return commandFailure("llgo run", llgoRunDur, cmdErr, llgoStdout, llgoStderr, llgoExit)
	}

	logSlowCase(t, casePath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func compareOutputs(goStdout, goStderr []byte, goExit int, llgoStdout, llgoStderr []byte, llgoExit int) error {
	goStdout = normalizeOutput(goStdout)
	goStderr = normalizeOutput(goStderr)
	llgoStdout = normalizeOutput(filterNoise(llgoStdout))
	llgoStderr = normalizeOutput(filterNoise(llgoStderr))
	if !bytes.Equal(llgoStdout, goStdout) {
		return fmt.Errorf("stdout mismatch\nllgo:\n%s\n\ngo:\n%s", llgoStdout, goStdout)
	}
	if !bytes.Equal(llgoStderr, goStderr) {
		return fmt.Errorf("stderr mismatch\nllgo:\n%s\n\ngo:\n%s", llgoStderr, goStderr)
	}
	if llgoExit != goExit {
		return fmt.Errorf("exit code mismatch: llgo=%d go=%d", llgoExit, goExit)
	}
	return nil
}

func directoryHasSubdirectories(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			return true, nil
		}
	}
	return false, nil
}

func caseSourceDir(tc testCase) string {
	base := strings.TrimSuffix(tc.FileName, filepath.Ext(tc.FileName)) + ".dir"
	return filepath.Join(tc.Dir, base)
}
