package crosscompile

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcquireAndReleaseLock(t *testing.T) {
	if err := releaseLock(nil); err != nil {
		t.Fatalf("releaseLock(nil) = %v, want nil", err)
	}

	tempDir := t.TempDir()
	lockPath := filepath.Join(tempDir, "test.lock")

	lockFile, err := acquireLock(lockPath)
	if err != nil {
		t.Fatalf("Failed to acquire lock: %v", err)
	}
	if _, err := os.Stat(lockPath); os.IsNotExist(err) {
		t.Error("Lock file should exist")
	}
	if err := releaseLock(lockFile); err != nil {
		t.Errorf("Failed to release lock: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("Lock file should remain after release: %v", err)
	}

	lockFile, err = acquireLock(lockPath)
	if err != nil {
		t.Fatalf("Failed to reacquire lock: %v", err)
	}
	if err := releaseLock(lockFile); err != nil {
		t.Errorf("Failed to release reacquired lock: %v", err)
	}

	closedLock, err := acquireLock(filepath.Join(tempDir, "closed.lock"))
	if err != nil {
		t.Fatalf("Failed to acquire lock for error test: %v", err)
	}
	if err := closedLock.Close(); err != nil {
		t.Fatalf("Failed to close lock for error test: %v", err)
	}
	if err := releaseLock(closedLock); err == nil {
		t.Fatal("Expected release of a closed lock to fail")
	} else if !strings.Contains(err.Error(), "failed to release lock") {
		t.Fatalf("Unexpected closed lock release error: %v", err)
	}
}

func TestAcquireAndReleaseLockErrors(t *testing.T) {
	wantErr := errors.New("injected lock failure")
	var opened *os.File
	got, err := acquireLockWith(filepath.Join(t.TempDir(), "failed.lock"), func(file *os.File) error {
		opened = file
		return wantErr
	})
	if got != nil || !errors.Is(err, wantErr) {
		t.Fatalf("acquireLockWith = (%v, %v), want (nil, %v)", got, err, wantErr)
	}
	if opened == nil {
		t.Fatal("lock callback did not receive the opened file")
	}
	if err := opened.Close(); err == nil {
		t.Fatal("failed lock file remained open")
	}
}

func TestLockReleaseError(t *testing.T) {
	unlockErr := errors.New("unlock")
	closeErr := errors.New("close")
	for _, test := range []struct {
		name      string
		unlockErr error
		closeErr  error
		want      string
	}{
		{name: "success"},
		{name: "unlock", unlockErr: unlockErr, want: "failed to release lock: unlock"},
		{name: "close", closeErr: closeErr, want: "failed to close lock file: close"},
		{name: "unlock takes precedence", unlockErr: unlockErr, closeErr: closeErr, want: "failed to release lock: unlock"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := lockReleaseError(test.unlockErr, test.closeErr)
			if test.want == "" {
				if err != nil {
					t.Fatalf("lockReleaseError() = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != test.want {
				t.Fatalf("lockReleaseError() = %v, want %q", err, test.want)
			}
		})
	}
}

func TestAcquireLockConcurrency(t *testing.T) {
	tempDir := t.TempDir()
	lockPath := filepath.Join(tempDir, "concurrent.lock")

	var wg sync.WaitGroup
	var results []int
	var resultsMu sync.Mutex
	var active atomic.Int32

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			lockFile, err := acquireLock(lockPath)
			if err != nil {
				t.Errorf("Goroutine %d failed to acquire lock: %v", id, err)
				return
			}
			if n := active.Add(1); n != 1 {
				t.Errorf("Goroutine %d entered an occupied critical section (%d active)", id, n)
			}

			resultsMu.Lock()
			results = append(results, id)
			resultsMu.Unlock()

			time.Sleep(10 * time.Millisecond)
			active.Add(-1)

			if err := releaseLock(lockFile); err != nil {
				t.Errorf("Goroutine %d failed to release lock: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	if len(results) != 5 {
		t.Errorf("Expected 5 successful lock acquisitions, got %d", len(results))
	}
}

func TestDownloadFile(t *testing.T) {
	testContent := "test file content"
	server := createTestServer(t, map[string]string{
		"test.txt": testContent,
	})
	defer server.Close()

	tempDir := t.TempDir()
	targetFile := filepath.Join(tempDir, "downloaded.txt")

	if err := downloadFile(server.URL+"/test.txt", targetFile); err != nil {
		t.Fatalf("Failed to download file: %v", err)
	}
	content, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("Failed to read downloaded file: %v", err)
	}
	if string(content) != testContent {
		t.Errorf("Expected content %q, got %q", testContent, string(content))
	}
	if err := downloadFile(server.URL+"/nonexistent.txt", targetFile); err == nil {
		t.Error("Expected error for non-existent file, got nil")
	}
}

func TestFileSHA256Errors(t *testing.T) {
	for _, filename := range []string{filepath.Join(t.TempDir(), "missing"), t.TempDir()} {
		if checksum, err := fileSHA256(filename); err == nil || checksum != "" {
			t.Errorf("fileSHA256(%q) = %q, %v; want no checksum and an error", filename, checksum, err)
		}
	}
}

func TestExtractTarGz(t *testing.T) {
	files := map[string]string{
		"test-dir/file1.txt": "content of file1",
		"test-dir/file2.txt": "content of file2",
		"file3.txt":          "content of file3",
	}
	archivePath := createTestTarGz(t, files)

	tempDir := t.TempDir()
	if err := extractTarGz(archivePath, tempDir); err != nil {
		t.Fatalf("Failed to extract tar.gz: %v", err)
	}
	for name, expectedContent := range files {
		content, err := os.ReadFile(filepath.Join(tempDir, name))
		if err != nil {
			t.Errorf("Failed to read extracted file %s: %v", name, err)
			continue
		}
		if string(content) != expectedContent {
			t.Errorf("File %s: expected content %q, got %q", name, expectedContent, string(content))
		}
	}
}

func TestExtractTarGzPathTraversal(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "malicious.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name:     "../../../etc/passwd",
		Mode:     0o644,
		Size:     5,
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("pwned")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	err = extractTarGz(archivePath, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "illegal file path") {
		t.Fatalf("Expected 'illegal file path' error, got: %v", err)
	}
}

func TestExtractTarGzSymlinkAndHardlinkGuards(t *testing.T) {
	writeArchive := func(t *testing.T, headers []*tar.Header) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "links.tar.gz")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		gzw := gzip.NewWriter(f)
		tw := tar.NewWriter(gzw)
		for _, hdr := range headers {
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gzw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("escaping symlink", func(t *testing.T) {
		p := writeArchive(t, []*tar.Header{{
			Name:     "dir/escape",
			Typeflag: tar.TypeSymlink,
			Linkname: "../../outside",
		}})
		if err := extractTarGz(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "illegal symlink target") {
			t.Fatalf("escaping symlink error = %v", err)
		}
	})

	t.Run("absolute symlink", func(t *testing.T) {
		p := writeArchive(t, []*tar.Header{{
			Name:     "dir/abs",
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/passwd",
		}})
		if err := extractTarGz(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "illegal symlink target") {
			t.Fatalf("absolute symlink error = %v", err)
		}
	})

	t.Run("escaping hardlink", func(t *testing.T) {
		p := writeArchive(t, []*tar.Header{{
			Name:     "dir/hard",
			Typeflag: tar.TypeLink,
			Linkname: "../outside",
		}})
		if err := extractTarGz(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "illegal hardlink target") {
			t.Fatalf("escaping hardlink error = %v", err)
		}
	})
}

func TestExtractTarGzStripsSpecialModeBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are Unix-only")
	}
	archivePath := filepath.Join(t.TempDir(), "suid.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	body := []byte("#!/bin/sh\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "bin/tool",
		Mode:     0o4755, // setuid + 0755
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	if err := extractTarGz(archivePath, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dest, "bin", "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		t.Fatalf("extracted file retained special mode bits: %v", info.Mode())
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("extracted executable lost owner execute bit: %v", info.Mode())
	}
}

func TestExtractTarGzRelativeDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	archive := createTestTarGz(t, map[string]string{"nested/file.txt": "content"})
	if err := extractTarGz(archive, "output"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join("output", "nested", "file.txt"))
	if err != nil || string(content) != "content" {
		t.Fatalf("nested file = %q, %v", content, err)
	}
}

func TestExtractTarGzRejectsAbsoluteMember(t *testing.T) {
	t.Setenv("GODEBUG", "tarinsecurepath=1")
	root := t.TempDir()
	outside := filepath.Join(root, "outside.txt")
	archive := createTestTarGz(t, map[string]string{filepath.ToSlash(outside): "content"})
	if err := extractTarGz(archive, filepath.Join(root, "output")); err == nil || !strings.Contains(err.Error(), "illegal file path") {
		t.Fatalf("absolute member error = %v", err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside file created: %v", err)
	}
}

func TestDownloadAndExtractArchive(t *testing.T) {
	files := map[string]string{
		"test-app/bin/app":    "#!/bin/bash\necho hello",
		"test-app/lib/lib.so": "fake library content",
		"test-app/README":     "This is a test application",
	}
	archivePath := createTestTarGz(t, files)
	archiveContent, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	server := createTestServer(t, map[string]string{
		"test-app.tar.gz": string(archiveContent),
	})
	defer server.Close()

	destDir := filepath.Join(t.TempDir(), "extracted")
	if err := downloadAndExtractArchive(server.URL+"/test-app.tar.gz", destDir, "Test App"); err != nil {
		t.Fatalf("Failed to download and extract: %v", err)
	}
	for name, expectedContent := range files {
		content, err := os.ReadFile(filepath.Join(destDir, name))
		if err != nil {
			t.Errorf("Failed to read extracted file %s: %v", name, err)
			continue
		}
		if string(content) != expectedContent {
			t.Errorf("File %s: expected content %q, got %q", name, expectedContent, string(content))
		}
	}
}

func TestDownloadAndExtractArchiveUnsupportedFormat(t *testing.T) {
	server := createTestServer(t, map[string]string{"test.7z": "fake content"})
	defer server.Close()

	err := downloadAndExtractArchive(server.URL+"/test.7z", filepath.Join(t.TempDir(), "extracted"), "Test Archive")
	if err == nil || !strings.Contains(err.Error(), "unsupported archive format") {
		t.Fatalf("Expected 'unsupported archive format' error, got: %v", err)
	}
}

func TestExtractZip(t *testing.T) {
	tempDir := t.TempDir()
	zipPath := filepath.Join(tempDir, "test.zip")
	destDir := filepath.Join(tempDir, "extracted")

	t.Run("SuccessfulExtraction", func(t *testing.T) {
		if err := createTestZip(zipPath); err != nil {
			t.Fatalf("Failed to create test zip: %v", err)
		}
		if err := extractZip(zipPath, destDir); err != nil {
			t.Fatalf("extractZip failed: %v", err)
		}
		verifyExtraction(t, destDir)
	})

	t.Run("InvalidZipFile", func(t *testing.T) {
		if err := os.WriteFile(zipPath, []byte("not a zip file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := extractZip(zipPath, destDir); err == nil {
			t.Error("Expected error for invalid zip file, got nil")
		}
	})

	t.Run("NonDirectoryDestination", func(t *testing.T) {
		if err := createTestZip(zipPath); err != nil {
			t.Fatal(err)
		}
		notDirectory := filepath.Join(tempDir, "not-a-directory")
		if err := os.WriteFile(notDirectory, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := extractZip(zipPath, notDirectory); err == nil {
			t.Error("Expected error for non-directory destination, got nil")
		}
	})
}

func TestExtractZipRejectsEscapingPaths(t *testing.T) {
	t.Setenv("GODEBUG", "zipinsecurepath=1")
	root := t.TempDir()
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	names := []string{"../outside.txt", "child/../../outside.txt", filepath.ToSlash(outside), "../outside-dir/"}
	if runtime.GOOS == "windows" {
		names = append(names, `..\outside.txt`, `C:\outside.txt`, `C:outside.txt`, `\\server\share\outside.txt`)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			var data bytes.Buffer
			writer := zip.NewWriter(&data)
			entry, err := writer.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(name, "/") {
				if _, err := io.WriteString(entry, "replaced"); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(root, "input.zip")
			if err := os.WriteFile(archive, data.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, "extracted")
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := extractZip(archive, dest); err == nil || !strings.Contains(err.Error(), "unsafe ZIP entry path") {
				t.Fatalf("entry %q: error = %v", name, err)
			}
			content, err := os.ReadFile(outside)
			if err != nil || string(content) != "original" {
				t.Fatalf("outside file changed: %q, %v", content, err)
			}
			if _, err := os.Stat(filepath.Join(root, "outside-dir")); !os.IsNotExist(err) {
				t.Fatalf("outside directory created: %v", err)
			}
			t.Setenv("GODEBUG", "zipinsecurepath=0")
			if err := extractZip(archive, dest); err == nil {
				t.Fatal("archive/zip rejection was ignored")
			}
			if err := os.Remove(archive); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExtractZipRejectsEscapingSymlink(t *testing.T) {
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	hdr := &zip.FileHeader{Name: "nested/escape"}
	hdr.SetMode(os.ModeSymlink | 0o777)
	entry, err := writer.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, "../../outside.txt"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "symlink.zip")
	if err := os.WriteFile(archive, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractZip(archive, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unsafe ZIP symlink target") {
		t.Fatalf("escaping zip symlink error = %v", err)
	}
}

func TestExtractZipCreatesFileParents(t *testing.T) {
	for _, directoryRecords := range []bool{false, true} {
		t.Run(fmt.Sprint(directoryRecords), func(t *testing.T) {
			var data bytes.Buffer
			writer := zip.NewWriter(&data)
			entry, err := writer.Create("nested/deep/file.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(entry, "content"); err != nil {
				t.Fatal(err)
			}
			if directoryRecords {
				for _, name := range []string{"nested/", "nested/deep/"} {
					if _, err := writer.Create(name); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			archive := filepath.Join(root, "input.zip")
			if err := os.WriteFile(archive, data.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, "output")
			if err := extractZip(archive, dest); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(filepath.Join(dest, "nested", "deep", "file.txt"))
			if err != nil || string(content) != "content" {
				t.Fatalf("nested file = %q, %v", content, err)
			}
		})
	}
}

func TestExtractZipRelativeDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := createTestZip("input.zip"); err != nil {
		t.Fatal(err)
	}
	if err := extractZip("input.zip", "output"); err != nil {
		t.Fatal(err)
	}
	verifyExtraction(t, "output")
}

func createTestZip(zipPath string) error {
	zipFile, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	defer zipFile.Close()

	zipWriter := zip.NewWriter(zipFile)
	defer zipWriter.Close()

	dirHeader := &zip.FileHeader{
		Name:     "testdir/",
		Method:   zip.Deflate,
		Modified: time.Now(),
	}
	dirHeader.SetMode(os.ModeDir | 0o755)
	if _, err := zipWriter.CreateHeader(dirHeader); err != nil {
		return err
	}

	file1, err := zipWriter.Create("file1.txt")
	if err != nil {
		return err
	}
	if _, err := file1.Write([]byte("Hello from file1")); err != nil {
		return err
	}

	nestedFile, err := zipWriter.Create("testdir/nested.txt")
	if err != nil {
		return err
	}
	if _, err := nestedFile.Write([]byte("Nested content")); err != nil {
		return err
	}
	return nil
}

func verifyExtraction(t *testing.T, destDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(destDir, "testdir")); err != nil {
		t.Errorf("Directory not extracted: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(destDir, "file1.txt"))
	if err != nil {
		t.Errorf("Failed to read file1: %v", err)
	}
	if string(content) != "Hello from file1" {
		t.Errorf("File1 content mismatch. Got: %s", content)
	}
	content, err = os.ReadFile(filepath.Join(destDir, "testdir", "nested.txt"))
	if err != nil {
		t.Errorf("Failed to read nested file: %v", err)
	}
	if string(content) != "Nested content" {
		t.Errorf("Nested content mismatch. Got: %s", content)
	}
}
