package crosscompile

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestWindowsArchiveTools(t *testing.T) {
	t.Setenv("ProgramW6432", "")
	t.Setenv("ProgramFiles(x86)", "")
	touch := func(t *testing.T, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("7-Zip", func(t *testing.T) {
		root := t.TempDir()
		sevenZip := filepath.Join(root, "7-Zip", "7z.exe")
		touch(t, sevenZip)
		if got := windowsSevenZip(root); got != sevenZip {
			t.Fatalf("windowsSevenZip() = %q, want %q", got, sevenZip)
		}
	})

	t.Run("7-ZipFromPath", func(t *testing.T) {
		binDir := t.TempDir()
		sevenZip := filepath.Join(binDir, "7z.exe")
		touch(t, sevenZip)
		t.Setenv("PATH", binDir)
		if got := windowsSevenZip(""); got != sevenZip {
			t.Fatalf("windowsSevenZip() = %q, want %q", got, sevenZip)
		}
	})

	for _, variable := range []string{"ProgramW6432", "ProgramFiles(x86)"} {
		t.Run("7-ZipFrom"+variable, func(t *testing.T) {
			root := t.TempDir()
			sevenZip := filepath.Join(root, "7-Zip", "7z.exe")
			touch(t, sevenZip)
			t.Setenv(variable, root)
			t.Setenv("PATH", t.TempDir())
			if got := windowsSevenZip(t.TempDir()); got != sevenZip {
				t.Fatalf("redirected ProgramFiles lookup = %q, want %q", got, sevenZip)
			}
		})
	}

	t.Run("NativeFallback", func(t *testing.T) {
		systemRoot := t.TempDir()
		nativeTar := filepath.Join(systemRoot, "System32", "tar.exe")
		touch(t, nativeTar)
		if got := windowsTarCommand(systemRoot); got != nativeTar {
			t.Fatalf("windowsTarCommand() = %q, want %q", got, nativeTar)
		}
	})

	t.Run("PathFallback", func(t *testing.T) {
		if got := windowsTarCommand(""); got != "tar" {
			t.Fatalf("windowsTarCommand() = %q, want tar", got)
		}
	})
}

func TestExtractTarXzWith7ZipCommand(t *testing.T) {
	if mode := os.Getenv("LLGO_7ZIP_HELPER"); mode != "" {
		switch mode {
		case "decompress":
			if os.Getenv("LLGO_7ZIP_FAIL") == mode {
				os.Exit(2)
			}
			_, _ = os.Stdout.WriteString("streamed tar payload")
		case "extract":
			payload, err := io.ReadAll(os.Stdin)
			if err != nil {
				os.Exit(3)
			}
			if err := os.WriteFile(os.Getenv("LLGO_7ZIP_OUTPUT"), payload, 0o644); err != nil {
				os.Exit(4)
			}
			if os.Getenv("LLGO_7ZIP_FAIL") == mode {
				os.Exit(5)
			}
		default:
			os.Exit(6)
		}
		os.Exit(0)
	}

	output := filepath.Join(t.TempDir(), "payload")
	t.Setenv("LLGO_7ZIP_OUTPUT", output)
	command := func(_ string, args ...string) *exec.Cmd {
		mode := "extract"
		if slices.Contains(args, "-so") {
			mode = "decompress"
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestExtractTarXzWith7ZipCommand$")
		cmd.Env = append(os.Environ(), "LLGO_7ZIP_HELPER="+mode)
		return cmd
	}

	if err := extractTarXzWith7ZipCommand("7z", "input.tar.xz", "output", command); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), "streamed tar payload"; got != want {
		t.Fatalf("streamed payload = %q, want %q", got, want)
	}

	for _, test := range []struct {
		mode string
		want string
	}{
		{mode: "decompress", want: "7-Zip xz decompression"},
		{mode: "extract", want: "7-Zip tar extraction"},
	} {
		t.Run(test.mode+" failure", func(t *testing.T) {
			t.Setenv("LLGO_7ZIP_FAIL", test.mode)
			if err := extractTarXzWith7ZipCommand("7z", "input.tar.xz", "output", command); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want substring %q", err, test.want)
			}
		})
	}

	t.Run("extract start failure", func(t *testing.T) {
		calls := 0
		factory := func(_ string, _ ...string) *exec.Cmd {
			calls++
			if calls == 2 {
				return exec.Command(filepath.Join(t.TempDir(), "missing"))
			}
			return command("7z", "-so")
		}
		if err := extractTarXzWith7ZipCommand("7z", "input.tar.xz", "output", factory); err == nil || !strings.Contains(err.Error(), "start 7-Zip tar extraction") {
			t.Fatalf("error = %v, want extract start failure", err)
		}
	})

	t.Run("decompress start failure", func(t *testing.T) {
		calls := 0
		factory := func(_ string, _ ...string) *exec.Cmd {
			calls++
			if calls == 1 {
				return exec.Command(filepath.Join(t.TempDir(), "missing"))
			}
			return command("7z", "-si")
		}
		if err := extractTarXzWith7ZipCommand("7z", "input.tar.xz", "output", factory); err == nil || !strings.Contains(err.Error(), "start 7-Zip xz decompression") {
			t.Fatalf("error = %v, want decompressor start failure", err)
		}
	})
}

func TestExtractTarXzForWindowsUses7Zip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test helper is a POSIX shell script")
	}
	programFiles := t.TempDir()
	sevenZip := filepath.Join(programFiles, "7-Zip", "7z.exe")
	if err := os.MkdirAll(filepath.Dir(sevenZip), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$2" = "-so" ]; then
  printf 'streamed tar payload'
else
  cat > "$LLGO_7ZIP_OUTPUT"
fi
`
	if err := os.WriteFile(sevenZip, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "payload")
	t.Setenv("LLGO_7ZIP_OUTPUT", output)
	if err := extractTarXzForGOOS("windows", programFiles, "", "input.tar.xz", "output"); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), "streamed tar payload"; got != want {
		t.Fatalf("streamed payload = %q, want %q", got, want)
	}
}

func TestCheckDownloadAndExtractLib(t *testing.T) {
	files := map[string]string{
		"lib-src/file1.c":       "int func1() { return 1; }",
		"lib-src/file2.c":       "int func2() { return 2; }",
		"lib-src/include/lib.h": "#define LIB_VERSION 1",
	}
	archivePath := createTestTarGz(t, files)
	archiveContent, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	server := createTestServer(t, map[string]string{
		"test-lib.tar.gz": string(archiveContent),
	})
	defer server.Close()

	tempDir := t.TempDir()
	destDir := filepath.Join(tempDir, "test-lib")

	t.Run("LibAlreadyExists", func(t *testing.T) {
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := checkDownloadAndExtractLib(server.URL+"/test-lib.tar.gz", destDir, ""); err != nil {
			t.Errorf("Expected no error when lib exists, got: %v", err)
		}
	})

	t.Run("DownloadAndExtractWithInternalDir", func(t *testing.T) {
		_ = os.RemoveAll(destDir)
		if err := checkDownloadAndExtractLib(server.URL+"/test-lib.tar.gz", destDir, "lib-src"); err != nil {
			t.Fatalf("Failed to download and extract lib: %v", err)
		}
		for name, expectedContent := range files {
			relPath := strings.TrimPrefix(name, "lib-src/")
			content, err := os.ReadFile(filepath.Join(destDir, relPath))
			if err != nil {
				t.Errorf("Failed to read extracted file %s: %v", relPath, err)
				continue
			}
			if string(content) != expectedContent {
				t.Errorf("File %s: expected content %q, got %q", relPath, expectedContent, string(content))
			}
		}
	})

	t.Run("DownloadFailure", func(t *testing.T) {
		_ = os.RemoveAll(destDir)
		if err := checkDownloadAndExtractLib(server.URL+"/nonexistent.tar.gz", destDir, ""); err == nil {
			t.Error("Expected error for non-existent archive, got nil")
		}
	})

	t.Run("RenameFailure", func(t *testing.T) {
		_ = os.RemoveAll(destDir)
		if err := checkDownloadAndExtractLib(server.URL+"/test-lib.tar.gz", destDir, "wrong-dir"); err == nil {
			t.Error("Expected error for missing internal dir, got nil")
		}
	})
}

func TestWasiSDKExtractionAndDownload(t *testing.T) {
	t.Run("Existing", func(t *testing.T) {
		tempDir := t.TempDir()
		wasiSdkDir := filepath.Join(tempDir, wasiMacosSubdir)
		binDir := filepath.Join(wasiSdkDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "clang"), []byte("fake clang"), 0o755); err != nil {
			t.Fatal(err)
		}
		sdkRoot, err := checkDownloadAndExtractWasiSDK(tempDir)
		if err != nil || sdkRoot != wasiSdkDir {
			t.Fatalf("checkDownloadAndExtractWasiSDK = %q, %v; want %q", sdkRoot, err, wasiSdkDir)
		}
	})

	t.Run("DownloadWhenNotExists", func(t *testing.T) {
		files := map[string]string{
			"wasi-sdk-25.0-x86_64-macos/bin/clang":       "fake wasi clang binary",
			"wasi-sdk-25.0-x86_64-macos/lib/libm.a":      "fake math library",
			"wasi-sdk-25.0-x86_64-macos/include/stdio.h": "#include <stdio.h>",
		}
		archivePath := createTestTarGz(t, files)
		archiveContent, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		server := createTestServer(t, map[string]string{
			"wasi-sdk-25.0-x86_64-macos.tar.gz": string(archiveContent),
		})
		defer server.Close()

		oldURL := wasiSdkUrl
		wasiSdkUrl = server.URL + "/wasi-sdk-25.0-x86_64-macos.tar.gz"
		t.Cleanup(func() { wasiSdkUrl = oldURL })

		extractDir := filepath.Join(t.TempDir(), "crosscompile", "wasi")
		sdkRoot, err := checkDownloadAndExtractWasiSDK(extractDir)
		if err != nil {
			t.Fatalf("checkDownloadAndExtractWasiSDK failed: %v", err)
		}
		expectedRoot := filepath.Join(extractDir, wasiMacosSubdir)
		if sdkRoot != expectedRoot {
			t.Errorf("Expected SDK root %q, got %q", expectedRoot, sdkRoot)
		}
		for name, expectedContent := range files {
			content, err := os.ReadFile(filepath.Join(extractDir, name))
			if err != nil || string(content) != expectedContent {
				t.Errorf("File %s: got %q, %v; want %q", name, content, err, expectedContent)
			}
		}
	})
}

func TestESPClangDownloadAndLicense(t *testing.T) {
	t.Run("SkipExisting", func(t *testing.T) {
		espClangDir := filepath.Join(t.TempDir(), "esp-clang")
		binDir := filepath.Join(espClangDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		clangPath := filepath.Join(binDir, "clang")
		if err := os.WriteFile(clangPath, []byte("fake esp clang"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := checkDownloadAndExtractESPClang("", "", "", espClangDir); err != nil {
			t.Fatalf("checkDownloadAndExtractESPClang failed: %v", err)
		}
		if _, err := os.Stat(clangPath); err != nil {
			t.Errorf("ESP Clang binary should exist: %v", err)
		}
	})

	t.Run("DownloadWhenNotExists", func(t *testing.T) {
		root := writeTestLLGORoot(t, "", "")
		if err := os.MkdirAll(filepath.Join(root, "LICENSES"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "LICENSES", espClangLicenseFile), []byte("LLVM license\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			"esp-clang/bin/clang":       "fake esp clang binary",
			"esp-clang/lib/libc.a":      "fake c library",
			"esp-clang/include/esp32.h": "#define ESP32 1",
		}
		archivePath := createTestTarXz(t, files)
		archiveContent, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		const filename = "clang-esp-test-linux.tar.xz"
		server := createTestServer(t, map[string]string{filename: string(archiveContent)})
		defer server.Close()

		checksum, err := fileSHA256(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		espClangDir := filepath.Join(t.TempDir(), "esp-clang-test")
		if err := checkDownloadAndExtractESPClang(server.URL, filename, checksum, espClangDir); err != nil {
			t.Fatalf("checkDownloadAndExtractESPClang failed: %v", err)
		}
		for name, expectedContent := range files {
			rel := strings.TrimPrefix(name, "esp-clang/")
			content, err := os.ReadFile(filepath.Join(espClangDir, rel))
			if err != nil || string(content) != expectedContent {
				t.Errorf("File %s: got %q, %v; want %q", rel, content, err, expectedContent)
			}
		}
	})

	t.Run("LicenseFailureCleansUp", func(t *testing.T) {
		archivePath := createTestTarXz(t, map[string]string{"esp-clang/bin/clang": "fake"})
		archiveContent, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		const filename = "clang-esp-test-linux.tar.xz"
		server := createTestServer(t, map[string]string{filename: string(archiveContent)})
		defer server.Close()

		checksum, err := fileSHA256(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		writeTestLLGORoot(t, "", "") // No LICENSES directory
		destDir := filepath.Join(t.TempDir(), "esp-clang")
		err = checkDownloadAndExtractESPClang(server.URL, filename, checksum, destDir)
		if err == nil || !strings.Contains(err.Error(), "read ESP Clang license") {
			t.Fatalf("error = %v, want license read error", err)
		}
		for _, p := range []string{destDir, destDir + ".extract"} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("leftover %s after failure: %v", p, err)
			}
		}
	})

	t.Run("ChecksumMismatchRejected", func(t *testing.T) {
		archivePath := createTestTarGz(t, map[string]string{"esp-clang/bin/clang": "fake"})
		archiveContent, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		server := createTestServer(t, map[string]string{"clang-esp-test-linux.tar.xz": string(archiveContent)})
		defer server.Close()

		dest := filepath.Join(t.TempDir(), "esp-clang")
		err = checkDownloadAndExtractESPClang(server.URL, "clang-esp-test-linux.tar.xz", strings.Repeat("0", 64), dest)
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("checksum mismatch error = %v", err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("destination exists after rejected download: %v", err)
		}
	})
}

func TestInstallESPClangLicense(t *testing.T) {
	root := writeTestLLGORoot(t, "", "")
	if err := os.MkdirAll(filepath.Join(root, "LICENSES"), 0o755); err != nil {
		t.Fatal(err)
	}
	const want = "complete LLVM license\n"
	if err := os.WriteFile(filepath.Join(root, "LICENSES", espClangLicenseFile), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}

	clangDir := t.TempDir()
	if err := installESPClangLicense(clangDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(clangDir, "LICENSE-LLVM.txt"))
	if err != nil || string(got) != want {
		t.Fatalf("installed license = %q, %v; want %q", got, err, want)
	}

	notDir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(notDir, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installESPClangLicense(notDir); err == nil || !strings.Contains(err.Error(), "install ESP Clang license") {
		t.Fatalf("write error = %v", err)
	}

	if err := os.Remove(filepath.Join(root, "LICENSES", espClangLicenseFile)); err != nil {
		t.Fatal(err)
	}
	if err := installESPClangLicense(t.TempDir()); err == nil || !strings.Contains(err.Error(), espClangLicenseFile) {
		t.Fatalf("missing license error = %v", err)
	}
}

func TestExtractTarXzError(t *testing.T) {
	err := extractTarXz(filepath.Join(t.TempDir(), "missing.tar.xz"), t.TempDir())
	if err == nil {
		t.Fatal("extractTarXz succeeded for a missing archive")
	}
	want := "tar -xf:"
	if runtime.GOOS == "windows" && windowsSevenZip(os.Getenv("ProgramFiles")) != "" {
		want = "7-Zip xz decompression:"
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("extractTarXz error = %q, want %q command context", err, want)
	}
}
