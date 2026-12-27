package compile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/xgo-dev/llgo/toolchain"
)

func TestCompileOptionsFromToolchain(t *testing.T) {
	if got := CompileOptionsFromToolchain(nil); got.CC != "" || got.Linker != "" {
		t.Fatalf("nil toolchain = %+v, want zero options", got)
	}
	nt := &toolchain.NativeToolchain{
		Clang:   "/opt/llvm/bin/clang",
		ClangXX: "/opt/llvm/bin/clang++",
		Linker:  "/opt/llvm/bin/ld.lld",
	}
	if got := CompileOptionsFromToolchain(nt); got.CC != nt.Clang || got.Linker != nt.Linker {
		t.Fatalf("host toolchain options = %+v, want CC=%q Linker=%q", got, nt.Clang, nt.Linker)
	}
	nt.EspClang = "/cache/esp-clang/bin/clang"
	if got := CompileOptionsFromToolchain(nt); got.CC != nt.EspClang {
		t.Fatalf("esp toolchain CC = %q, want %q", got.CC, nt.EspClang)
	}
	cxxOnly := &toolchain.NativeToolchain{ClangXX: "/opt/llvm/bin/clang++"}
	if got := CompileOptionsFromToolchain(cxxOnly); got.CC != cxxOnly.ClangXX {
		t.Fatalf("clang++-only toolchain CC = %q, want %q", got.CC, cxxOnly.ClangXX)
	}
}

func TestIsCompiled(t *testing.T) {
	t.Run("IsCompiled Not Exists", func(t *testing.T) {
		cfg := CompileConfig{
			Groups: []CompileGroup{
				{
					OutputFileName: "fakefile1.a",
				},
			},
		}

		if cfg.Groups[0].IsCompiled(t.TempDir()) {
			t.Errorf("unexpected result: should be false")
		}
	})
	t.Run("IsCompiled Exists", func(t *testing.T) {
		dir := t.TempDir()
		tmpFile, err := os.CreateTemp(dir, "test*.a")
		if err != nil {
			t.Fatal(err)
		}
		tmpFile.Close()
		cfg := CompileConfig{
			Groups: []CompileGroup{
				{
					OutputFileName: tmpFile.Name(),
				},
			},
		}

		if !cfg.Groups[0].IsCompiled(dir) {
			t.Errorf("unexpected result: should be true")
		}
	})
}

// TestFakeCompilerHelper acts as a portable self-reexec fake clang and llvm-ar
// so unit tests verify CompileGroup behavior deterministically on Linux, macOS,
// and Windows even when no host compiler is installed.
func TestFakeCompilerHelper(t *testing.T) {
	mode := os.Getenv("LLGO_COMPILE_HELPER_MODE")
	if mode == "" {
		return
	}
	args := os.Args
	sep := slices.Index(args, "--")
	if sep < 0 {
		os.Exit(10)
	}
	toolArgs := args[sep+1:]
	switch mode {
	case "cc":
		var outPath, lang, srcPath string
		for i := 0; i < len(toolArgs); i++ {
			switch toolArgs[i] {
			case "-o":
				if i+1 < len(toolArgs) {
					outPath = toolArgs[i+1]
					i++
				}
			case "-x":
				if i+1 < len(toolArgs) {
					lang = toolArgs[i+1]
					i++
				}
			case "-c":
				if i+1 < len(toolArgs) {
					srcPath = toolArgs[i+1]
					i++
				}
			}
		}
		if outPath == "" || srcPath == "" {
			fmt.Fprintln(os.Stderr, "missing -o or -c argument")
			os.Exit(2)
		}
		srcBytes, err := os.ReadFile(srcPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if strings.Contains(string(srcBytes), "#error") || slices.Contains(toolArgs, "-nostdinc") {
			fmt.Fprintf(os.Stderr, "fake compile error in %s\n", srcPath)
			os.Exit(4)
		}
		payload := fmt.Sprintf("lang=%s\nsrc=%s\nbody=%s\n", lang, filepath.ToSlash(srcPath), strings.TrimSpace(string(srcBytes)))
		if err := os.WriteFile(outPath, []byte(payload), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(5)
		}
		os.Exit(0)
	case "ar":
		if len(toolArgs) < 3 || toolArgs[0] != "rcs" || !strings.HasPrefix(toolArgs[2], "@") {
			fmt.Fprintf(os.Stderr, "unexpected ar args: %v\n", toolArgs)
			os.Exit(6)
		}
		archivePath := toolArgs[1]
		rspPath := strings.TrimPrefix(toolArgs[2], "@")
		rspData, err := os.ReadFile(rspPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(7)
		}
		var out bytes.Buffer
		for _, line := range strings.Split(strings.TrimSpace(string(rspData)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			objPath := strings.Trim(line, `"`)
			objData, err := os.ReadFile(filepath.FromSlash(objPath))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(8)
			}
			fmt.Fprintf(&out, "---MEMBER---\n%s", objData)
		}
		if err := os.WriteFile(archivePath, out.Bytes(), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(9)
		}
		os.Exit(0)
	default:
		os.Exit(11)
	}
}

func fakeToolEnv(mode string) []string {
	return append(slices.Clone(os.Environ()), "LLGO_COMPILE_HELPER_MODE="+mode)
}

func writeFakeArchiverScript(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		// On Windows, test-only helper invocations pass -test.run via CCArgs/Archiver;
		// .cmd scripts avoid POSIX sh dependency.
		script := filepath.Join(dir, "fake-ar.cmd")
		body := fmt.Sprintf("@echo off\r\nset LLGO_COMPILE_HELPER_MODE=ar\r\n\"%s\" -test.run=^TestFakeCompilerHelper$ -- %%*\r\n", os.Args[0])
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return script
	}
	script := filepath.Join(dir, "fake-ar")
	body := fmt.Sprintf("#!/bin/sh\nLLGO_COMPILE_HELPER_MODE=ar exec %q -test.run='^TestFakeCompilerHelper$' -- \"$@\"\n", os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestCompileOfflineWithFakeTools(t *testing.T) {
	toolDir, err := os.MkdirTemp("", "llgo-compile-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(toolDir) })
	fakeAr := writeFakeArchiverScript(t, toolDir)
	baseOpts := CompileOptions{
		CC:       os.Args[0],
		CCArgs:   []string{"-test.run=^TestFakeCompilerHelper$", "--"},
		Archiver: fakeAr,
		Env:      fakeToolEnv("cc"),
		Stdout:   io.Discard,
		Stderr:   io.Discard,
	}

	t.Run("CAndAsmLanguagesAndOrder", func(t *testing.T) {
		srcRoot := t.TempDir()
		var files []string
		for i := range 4 {
			sub := filepath.Join(srcRoot, fmt.Sprintf("source %d", 3-i))
			if err := os.Mkdir(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			ext := ".c"
			if i == 2 {
				ext = ".S"
			}
			f := filepath.Join(sub, "same"+ext)
			if err := os.WriteFile(f, fmt.Appendf(nil, "SYM_%d", i), 0o644); err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		outDir := t.TempDir()
		group := CompileGroup{OutputFileName: "ordered.a", Files: files}
		if err := group.Compile(outDir, baseOpts); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(outDir, "ordered.a"))
		if err != nil {
			t.Fatal(err)
		}
		members := strings.Split(strings.TrimPrefix(string(raw), "---MEMBER---\n"), "---MEMBER---\n")
		if len(members) != 4 {
			t.Fatalf("archive members = %d, want 4", len(members))
		}
		for i, m := range members {
			wantSym := fmt.Sprintf("body=SYM_%d", i)
			if !strings.Contains(m, wantSym) {
				t.Errorf("member %d = %q, want %q", i, m, wantSym)
			}
			wantLang := "lang=c"
			if i == 2 {
				wantLang = "lang=assembler-with-cpp"
			}
			if !strings.Contains(m, wantLang) {
				t.Errorf("member %d = %q, want %q", i, m, wantLang)
			}
		}
	})

	t.Run("FailureDoesNotPublishArchiveOrLeaveObjects", func(t *testing.T) {
		srcRoot := t.TempDir()
		group := CompileGroup{OutputFileName: "failed.a"}
		for i := range 8 {
			f := filepath.Join(srcRoot, fmt.Sprintf("source%d.c", i))
			body := fmt.Sprintf("int Foo%d(void) { return %d; }\n", i, i)
			if i == 0 {
				body = "#error deliberately invalid source\n"
			}
			if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			group.Files = append(group.Files, f)
		}
		outDir := t.TempDir()
		tempRoot := t.TempDir()
		for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(name, tempRoot)
		}
		err := group.Compile(outDir, baseOpts)
		if err == nil || !strings.Contains(err.Error(), group.Files[0]) {
			t.Fatalf("error = %v, want failing source path %q", err, group.Files[0])
		}
		if _, statErr := os.Stat(filepath.Join(outDir, group.OutputFileName)); !os.IsNotExist(statErr) {
			t.Fatalf("failed compilation published an archive: %v", statErr)
		}
		entries, readErr := os.ReadDir(tempRoot)
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("temporary objects remain: %v, %v", entries, readErr)
		}
	})
}

func TestCompile(t *testing.T) {
	t.Run("Skip compile", func(t *testing.T) {
		tmpDir := t.TempDir()
		tmpFile, err := os.CreateTemp(tmpDir, "test*.a")
		if err != nil {
			t.Fatal(err)
		}
		tmpFile.Close()
		group := CompileGroup{
			OutputFileName: tmpFile.Name(),
		}
		err = group.Compile(tmpDir, CompileOptions{
			CC:     "clang",
			Linker: "lld",
		})
		if err != nil {
			t.Errorf("unexpected result: should be nil: %v", err)
		}
	})

	t.Run("TmpDir Fail", func(t *testing.T) {
		tmpDir := filepath.Join(t.TempDir(), "test-compile")
		if err := os.Mkdir(tmpDir, 0o755); err != nil {
			t.Fatal(err)
		}
		badTempRoot := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(badTempRoot, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		// A mode-000 directory is still writable on Windows and by privileged
		// Unix users. A regular file is never a valid temporary-directory root.
		t.Setenv("TMPDIR", badTempRoot)
		t.Setenv("TMP", badTempRoot)
		t.Setenv("TEMP", badTempRoot)

		group := CompileGroup{
			OutputFileName: "nop.a",
		}
		err := group.Compile(tmpDir, CompileOptions{
			CC:     "clang",
			Linker: "lld",
		})
		if err == nil {
			t.Errorf("unexpected result: should not be nil")
		}
	})

	t.Run("CompileHostClang", func(t *testing.T) {
		clangPath, err := exec.LookPath("clang")
		if err != nil {
			t.Skip("clang not found on PATH")
		}
		arPath, err := exec.LookPath("llvm-ar")
		if err != nil {
			t.Skip("llvm-ar not found on PATH")
		}
		nmPath, err := exec.LookPath("llvm-nm")
		if err != nil {
			t.Skip("llvm-nm not found on PATH")
		}

		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "test.c")
		if err := os.WriteFile(srcFile, []byte("int Foo(int x) { return x + 1; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		group := CompileGroup{
			OutputFileName: "nop.a",
			Files:          []string{srcFile},
		}
		if err := group.Compile(tmpDir, CompileOptions{
			CC:       clangPath,
			Archiver: arPath,
			Stdout:   io.Discard,
			Stderr:   io.Discard,
		}); err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		archivePath := filepath.Join(tmpDir, "nop.a")
		out, err := exec.Command(nmPath, archivePath).CombinedOutput()
		if err != nil {
			t.Fatalf("llvm-nm failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "Foo") {
			t.Fatalf("cannot find symbol Foo in archive:\n%s", out)
		}

		asmFile := filepath.Join(tmpDir, "test.S")
		if err := os.WriteFile(asmFile, []byte("\t.text\n\t.globl _test_asm_sym\n_test_asm_sym:\n\tnop\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		asmGroup := CompileGroup{
			OutputFileName: "asm.a",
			Files:          []string{asmFile},
		}
		if err := asmGroup.Compile(tmpDir, CompileOptions{
			CC:       clangPath,
			Archiver: arPath,
			CCFLAGS:  []string{"--target=x86_64-linux-gnu"},
			Stdout:   io.Discard,
			Stderr:   io.Discard,
		}); err != nil {
			t.Fatalf("compile asm failed: %v", err)
		}
	})
}

func TestObjectFilePattern(t *testing.T) {
	if got, want := objectFilePattern(filepath.Join("source tree", "foo:bar.c")), "foo-bar.c-*.o"; got != want {
		t.Fatalf("objectFilePattern = %q, want %q", got, want)
	}
}

func TestWriteArchiveResponseFile(t *testing.T) {
	t.Run("quoted object paths", func(t *testing.T) {
		dir := t.TempDir()
		objFiles := []string{
			filepath.Join(dir, "first.o"),
			filepath.Join(dir, "directory with spaces", "second.o"),
		}
		responseFile, err := writeArchiveResponseFile(dir, objFiles)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(responseFile)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("\"%s\"\n\"%s\"\n", filepath.ToSlash(objFiles[0]), filepath.ToSlash(objFiles[1]))
		if string(got) != want {
			t.Fatalf("response file = %q, want %q", got, want)
		}
	})

	t.Run("write error", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "missing")
		if _, err := writeArchiveResponseFile(missingDir, []string{"object.o"}); err == nil {
			t.Fatal("writeArchiveResponseFile succeeded in a missing directory")
		}
	})
}

func TestCompileArchiveErrorIncludesContext(t *testing.T) {
	outputDir := t.TempDir()
	group := CompileGroup{OutputFileName: "broken.a"}
	err := group.Compile(outputDir, CompileOptions{
		CC:     filepath.Join(t.TempDir(), "missing-clang"),
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	if err == nil {
		t.Fatal("Compile succeeded without llvm-ar")
	}
	want := "llvm-ar rcs " + filepath.Join(outputDir, group.OutputFileName)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Compile error = %q, want context %q", err, want)
	}
}

func TestCompileFilesConcurrency(t *testing.T) {
	for _, tc := range []struct {
		procs, files, want int
	}{
		{8, 0, 0},
		{8, 1, 1},
		{1, 9, 1},
		{2, 9, 2},
		{8, 9, 4},
	} {
		t.Run(fmt.Sprintf("procs%d-files%d", tc.procs, tc.files), func(t *testing.T) {
			previous := runtime.GOMAXPROCS(tc.procs)
			t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
			synctest.Test(t, func(t *testing.T) {
				started := make(chan int, tc.files)
				release := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					done <- compileFiles(tc.files, func(index int) error {
						started <- index
						<-release
						return nil
					})
				}()
				// Every started compile is now blocked on release. This checks
				// the actual concurrency without sleeps or wall-clock thresholds.
				synctest.Wait()
				if got := len(started); got != tc.want {
					t.Errorf("concurrent compiles = %d, want %d", got, tc.want)
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				close(started)
				seen := make(map[int]bool)
				for index := range started {
					if index < 0 || index >= tc.files || seen[index] {
						t.Fatalf("unexpected or repeated source index %d", index)
					}
					seen[index] = true
				}
				if len(seen) != tc.files {
					t.Fatalf("compiled %d files, want %d", len(seen), tc.files)
				}
			})
		})
	}
}

func TestCompileFilesFailureWaitsForActiveCompiles(t *testing.T) {
	previous := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	synctest.Test(t, func(t *testing.T) {
		started := make(chan int, 20)
		finished := make(chan int, 20)
		fail := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		wantErr := errors.New("compiler failed")
		go func() {
			done <- compileFiles(20, func(index int) error {
				started <- index
				if index == 0 {
					<-fail
					finished <- index
					return wantErr
				}
				<-release
				finished <- index
				return nil
			})
		}()
		synctest.Wait()
		close(fail)
		synctest.Wait()
		var err error
		returned := false
		select {
		case err = <-done:
			returned = true
			t.Error("returned while compiler processes were still active")
		default:
		}
		if len(started) != 4 || len(finished) != 1 {
			t.Errorf("before releasing active compiles: started=%d finished=%d", len(started), len(finished))
		}
		close(release)
		if !returned {
			err = <-done
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("error = %v, want %v", err, wantErr)
		}
		if len(started) != 4 || len(finished) != 4 {
			t.Fatalf("started=%d finished=%d, want only the four active compiles", len(started), len(finished))
		}
	})
}

func TestCompileObjectCreationFailureCleansUp(t *testing.T) {
	tempRoot := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tempRoot)
	}
	// Exceed the filesystem's component limit so a worker fails before Clang
	// starts. Filesystem errors must also reach the caller without publishing
	// an archive or leaving the group's temporary directory behind.
	group := CompileGroup{
		OutputFileName: "failed.a",
		Files:          []string{strings.Repeat("x", 300) + ".c"},
	}
	outputDir := t.TempDir()
	err := group.Compile(outputDir, CompileOptions{
		CC:     "missing-clang",
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" {
		t.Fatalf("Compile error = %v, want object creation failure", err)
	}
	if _, err := os.Stat(filepath.Join(outputDir, group.OutputFileName)); !os.IsNotExist(err) {
		t.Fatalf("failed object creation published an archive: %v", err)
	}
	entries, err := os.ReadDir(tempRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary objects remain: %v, %v", entries, err)
	}
}

func TestLibConfig_String(t *testing.T) {
	tests := []struct {
		name     string
		config   LibConfig
		expected string
	}{
		{
			name: "Normal name and version",
			config: LibConfig{
				Name:    "picolibc",
				Version: "1.0",
			},
			expected: "picolibc-1.0",
		},
		{
			name: "Empty name",
			config: LibConfig{
				Name:    "",
				Version: "2.5",
			},
			expected: "-2.5",
		},
		{
			name: "Empty version",
			config: LibConfig{
				Name:    "musl",
				Version: "",
			},
			expected: "musl-",
		},
		{
			name: "Both empty",
			config: LibConfig{
				Name:    "",
				Version: "",
			},
			expected: "-",
		},
		{
			name: "Special characters",
			config: LibConfig{
				Name:    "glibc++",
				Version: "v3.2.1",
			},
			expected: "glibc++-v3.2.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.config.String(); got != tt.expected {
				t.Errorf("String() = %v, want %v", got, tt.expected)
			}
		})
	}
}
