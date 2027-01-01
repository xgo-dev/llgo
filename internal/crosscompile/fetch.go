package crosscompile

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const espClangLicenseFile = "XGo-LLVM-Apache-2.0-WITH-LLVM-exception.txt"

// checkDownloadAndExtractWasiSDK downloads and extracts WASI SDK.
func checkDownloadAndExtractWasiSDK(dir string) (wasiSdkRoot string, err error) {
	wasiSdkRoot = filepath.Join(dir, wasiMacosSubdir)

	// Check if already exists.
	if _, err := os.Stat(wasiSdkRoot); err == nil {
		return wasiSdkRoot, nil
	}

	// Lock the parent directory since extraction publishes into dir.
	lockPath := dir + ".lock"
	lockFile, err := acquireLock(lockPath)
	if err != nil {
		return "", fmt.Errorf("failed to acquire lock: %w", err)
	}
	defer releaseLock(lockFile)

	// Double-check after acquiring lock.
	if _, err := os.Stat(wasiSdkRoot); err == nil {
		return wasiSdkRoot, nil
	}

	err = downloadAndExtractArchive(wasiSdkUrl, dir, "WASI SDK")
	return wasiSdkRoot, err
}

// checkDownloadAndExtractESPClang downloads and extracts ESP Clang binaries and libraries.
func checkDownloadAndExtractESPClang(baseURL, asset, expectedSHA256, dir string) error {
	return checkDownloadAndExtractESPClangWithConfig(EnvConfig{}, baseURL, asset, expectedSHA256, dir, runtime.GOOS)
}

func checkDownloadAndExtractESPClangWithConfig(cfg EnvConfig, baseURL, asset, expectedSHA256, dir, goos string) error {
	description := "ESP Clang " + strings.TrimSuffix(strings.TrimPrefix(asset, "clang-esp-"), ".tar.xz")
	return installESPClang(cfg, dir, goos, func(extracted string) error {
		return downloadAndExtractArchiveWithChecksum(baseURL+"/"+asset, extracted, description, expectedSHA256)
	})
}

// Release packages carry the original archive so ZIP does not duplicate tool
// aliases stored as tar hard links. Extract into a writable per-user cache;
// installation directories can be read-only (WinGet, DEB and RPM).
func checkInstallESPClangArchive(archive, expectedSHA256, dir string) error {
	return checkInstallESPClangArchiveWithConfig(EnvConfig{}, archive, expectedSHA256, dir, runtime.GOOS)
}

func checkInstallESPClangArchiveWithConfig(cfg EnvConfig, archive, expectedSHA256, dir, goos string) error {
	return installESPClang(cfg, dir, goos, func(extracted string) error {
		actual, err := fileSHA256(archive)
		if err != nil {
			return fmt.Errorf("read bundled ESP Clang archive: %w", err)
		}
		if !strings.EqualFold(actual, expectedSHA256) {
			return fmt.Errorf("bundled ESP Clang checksum mismatch: got %s, want %s", actual, expectedSHA256)
		}
		if err := os.MkdirAll(extracted, 0o755); err != nil {
			return err
		}
		if err := extractTarXz(archive, extracted); err != nil {
			return fmt.Errorf("extract bundled ESP Clang archive: %w", err)
		}
		return nil
	})
}

func installESPClang(cfg EnvConfig, dir, goos string, extract func(string) error) error {
	// Check if an intact installation already exists.
	if usable, err := espClangUsable(dir, goos); err == nil && usable {
		return nil
	}

	// Lock the final destination.
	lockPath := dir + ".lock"
	lockFile, err := acquireLock(lockPath)
	if err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}
	defer releaseLock(lockFile)

	// Double-check after acquiring lock.
	if usable, err := espClangUsable(dir, goos); err == nil && usable {
		return nil
	}

	// Use temporary extraction directory for atomic publish.
	tempExtractDir := dir + ".extract"
	if err := os.RemoveAll(tempExtractDir); err != nil {
		return err
	}
	defer os.RemoveAll(tempExtractDir)
	if err := extract(tempExtractDir); err != nil {
		return err
	}

	// Move esp-clang subdirectory to final destination, replacing any hollow
	// or incomplete cache directory left behind by interrupted extraction or
	// external pruning.
	espClangDir := filepath.Join(tempExtractDir, "esp-clang")
	if err := installESPClangLicenseWithConfig(cfg, espClangDir); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to remove incomplete esp-clang directory: %w", err)
	}
	if err := os.Rename(espClangDir, dir); err != nil {
		return fmt.Errorf("failed to rename esp-clang directory: %w", err)
	}

	return nil
}

func installESPClangLicense(clangDir string) error {
	return installESPClangLicenseWithConfig(EnvConfig{}, clangDir)
}

// installESPClangLicenseWithConfig places LLGo's canonical LLVM license next to
// an ESP Clang toolchain so component license expectations stay consistent.
func installESPClangLicenseWithConfig(cfg EnvConfig, clangDir string) error {
	license, err := os.ReadFile(filepath.Join(cfg.ResolveLLGORoot(), "LICENSES", espClangLicenseFile))
	if err != nil {
		return fmt.Errorf("read ESP Clang license: %w", err)
	}
	if err := os.WriteFile(filepath.Join(clangDir, "LICENSE-LLVM.txt"), license, 0o644); err != nil {
		return fmt.Errorf("install ESP Clang license: %w", err)
	}
	return nil
}

func checkDownloadAndExtractLib(url, dstDir, internalArchiveSrcDir string) error {
	// Check if already exists.
	if _, err := os.Stat(dstDir); err == nil {
		return nil
	}

	// Lock the final destination.
	lockPath := dstDir + ".lock"
	lockFile, err := acquireLock(lockPath)
	if err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}
	defer releaseLock(lockFile)

	// Double-check after acquiring lock.
	if _, err := os.Stat(dstDir); err == nil {
		return nil
	}
	fmt.Fprintf(os.Stderr, "%s not found in LLGO_ROOT or cache, will download and compile.\n", dstDir)

	description := fmt.Sprintf("lib %s", path.Base(url))

	// Use temporary extraction directory.
	tempExtractDir := dstDir + ".extract"
	if err := downloadAndExtractArchiveWithPrefix(url, tempExtractDir, description, "", internalArchiveSrcDir); err != nil {
		return err
	}
	defer os.RemoveAll(tempExtractDir)

	srcDir := tempExtractDir
	if internalArchiveSrcDir != "" {
		srcDir = filepath.Join(tempExtractDir, filepath.FromSlash(internalArchiveSrcDir))
	}

	if err := os.Rename(srcDir, dstDir); err != nil {
		return fmt.Errorf("failed to rename lib directory: %w", err)
	}

	return nil
}

// acquireLock creates and locks a file to prevent concurrent operations.
func acquireLock(lockPath string) (*os.File, error) {
	return acquireLockWith(lockPath, lockFileHandle)
}

func acquireLockWith(lockPath string, lock func(*os.File) error) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create lock directory: %w", err)
	}

	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("failed to create lock file: %w", err)
	}
	if err := lock(lockFile); err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("failed to acquire lock: %w", err)
	}
	return lockFile, nil
}

// releaseLock unlocks and closes the lock file. The file must remain in place:
// removing it could let a new caller lock a different file while another caller
// still holds the original one.
func releaseLock(lockFile *os.File) error {
	if lockFile == nil {
		return nil
	}
	unlockErr := unlockFileHandle(lockFile)
	closeErr := lockFile.Close()
	return lockReleaseError(unlockErr, closeErr)
}

func lockReleaseError(unlockErr, closeErr error) error {
	if unlockErr != nil {
		return fmt.Errorf("failed to release lock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close lock file: %w", closeErr)
	}
	return nil
}

// DownloadAndExtractArchive downloads and extracts an archive into destDir
// without SHA-256 verification.
func DownloadAndExtractArchive(url, destDir, description string) error {
	return downloadAndExtractArchive(url, destDir, description)
}

// DownloadAndExtractArchiveWithChecksum downloads an archive, verifies its
// SHA-256 digest when expectedSHA256 is non-empty, and extracts it atomically
// into destDir.
func DownloadAndExtractArchiveWithChecksum(url, destDir, description, expectedSHA256 string) error {
	return downloadAndExtractArchiveWithChecksum(url, destDir, description, expectedSHA256)
}

func downloadAndExtractArchive(url, destDir, description string) error {
	return downloadAndExtractArchiveWithChecksum(url, destDir, description, "")
}

func downloadAndExtractArchiveWithChecksum(url, destDir, description, expectedSHA256 string) error {
	return downloadAndExtractArchiveWithPrefix(url, destDir, description, expectedSHA256, "")
}

func downloadAndExtractArchiveWithPrefix(url, destDir, description, expectedSHA256, subdirPrefix string) error {
	fmt.Fprintf(os.Stderr, "Downloading %s...\n", description)

	tempDir := destDir + ".temp"
	_ = os.RemoveAll(tempDir)
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return fmt.Errorf("failed to create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	urlPath := strings.Split(url, "/")
	filename := urlPath[len(urlPath)-1]
	localFile := filepath.Join(tempDir, filename)
	if err := downloadFile(url, localFile); err != nil {
		return fmt.Errorf("failed to download %s from %s: %w", description, url, err)
	}
	if expectedSHA256 != "" {
		actualSHA256, err := fileSHA256(localFile)
		if err != nil {
			return fmt.Errorf("calculate %s checksum: %w", description, err)
		}
		if !strings.EqualFold(actualSHA256, expectedSHA256) {
			return fmt.Errorf("%s checksum mismatch: got %s, want %s", description, actualSHA256, expectedSHA256)
		}
	}

	fmt.Fprintf(os.Stderr, "Extracting %s...\n", description)
	switch {
	case strings.HasSuffix(filename, ".tar.gz") || strings.HasSuffix(filename, ".tgz"):
		if err := extractTarGzWithPrefix(localFile, tempDir, subdirPrefix); err != nil {
			return fmt.Errorf("failed to extract %s archive: %w", description, err)
		}
	case strings.HasSuffix(filename, ".tar.xz"):
		if err := extractTarXzWithPrefix(localFile, tempDir, subdirPrefix); err != nil {
			return fmt.Errorf("failed to extract %s archive: %w", description, err)
		}
	case strings.HasSuffix(filename, ".zip"):
		if err := extractZipWithPrefix(localFile, tempDir, subdirPrefix); err != nil {
			return fmt.Errorf("failed to extract %s archive: %w", description, err)
		}
	default:
		return fmt.Errorf("unsupported archive format: %s", filename)
	}

	if err := os.Rename(tempDir, destDir); err != nil {
		return fmt.Errorf("failed to rename directory: %w", err)
	}

	fmt.Fprintf(os.Stderr, "%s downloaded and extracted successfully.\n", description)
	return nil
}

// FileSHA256 computes the lowercase hex SHA-256 digest of filename.
func FileSHA256(filename string) (string, error) {
	return fileSHA256(filename)
}

func fileSHA256(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func downloadFile(url, dstPath string) error {
	out, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	resp, err := http.Get(url)
	if err != nil {
		_ = out.Close()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = out.Close()
		return fmt.Errorf("bad status: %s", resp.Status)
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func safeArchiveFileMode(raw os.FileMode) os.FileMode {
	perm := raw & 0o777
	if perm == 0 {
		return 0o644
	}
	return perm
}

func validateSymlinkTarget(entryName, linkTarget string) error {
	if linkTarget == "" || filepath.IsAbs(linkTarget) || strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, `\`) {
		return fmt.Errorf("%s: illegal symlink target %q", entryName, linkTarget)
	}
	rel := filepath.Clean(filepath.Join(filepath.Dir(filepath.FromSlash(entryName)), filepath.FromSlash(linkTarget)))
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%s: illegal symlink target %q", entryName, linkTarget)
	}
	return nil
}

// ExtractTarGz extracts a .tar.gz archive into dest with strict path-traversal,
// link-escape, and permission guards.
func ExtractTarGz(tarGzFile, dest string) error {
	return extractTarGz(tarGzFile, dest)
}

func matchesArchiveSubdirPrefix(entryName, prefix string) bool {
	if prefix == "" {
		return true
	}
	cleanName := path.Clean(strings.TrimPrefix(filepath.ToSlash(entryName), "./"))
	cleanPrefix := strings.Trim(path.Clean(filepath.ToSlash(prefix)), "/")
	return cleanName == cleanPrefix || strings.HasPrefix(cleanName, cleanPrefix+"/")
}

func extractTarGz(tarGzFile, dest string) error {
	return extractTarGzWithPrefix(tarGzFile, dest, "")
}

func extractTarGzWithPrefix(tarGzFile, dest, subdirPrefix string) error {
	file, err := os.Open(tarGzFile)
	if err != nil {
		return err
	}
	defer file.Close()
	gzr, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !filepath.IsLocal(header.Name) {
			return fmt.Errorf("%s: illegal file path", header.Name)
		}
		if !matchesArchiveSubdirPrefix(header.Name, subdirPrefix) {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(header.Name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeArchiveFileMode(os.FileMode(header.Mode)))
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := validateSymlinkTarget(header.Name, header.Linkname); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(header.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			if !filepath.IsLocal(header.Linkname) {
				return fmt.Errorf("%s: illegal hardlink target %q", header.Name, header.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(filepath.Join(dest, filepath.FromSlash(header.Linkname)), target); err != nil {
				return err
			}
		}
	}
	return nil
}

// ExtractTarXz extracts a .tar.xz archive into dest using tar (or 7-Zip/bsdtar on Windows).
func ExtractTarXz(tarXzFile, dest string) error {
	return extractTarXz(tarXzFile, dest)
}

func extractTarXz(tarXzFile, dest string) error {
	return extractTarXzForGOOS(runtime.GOOS, os.Getenv("ProgramFiles"), os.Getenv("SystemRoot"), tarXzFile, dest)
}

func extractTarXzWithPrefix(tarXzFile, dest, subdirPrefix string) error {
	if subdirPrefix == "" {
		return extractTarXz(tarXzFile, dest)
	}
	cleanPrefix := strings.Trim(path.Clean(filepath.ToSlash(subdirPrefix)), "/")
	relPrefix := filepath.FromSlash(cleanPrefix)
	if cleanPrefix == "" || cleanPrefix == "." || !filepath.IsLocal(relPrefix) {
		return fmt.Errorf("%s: illegal archive subdir prefix %q", tarXzFile, subdirPrefix)
	}
	extractDir, err := os.MkdirTemp(filepath.Dir(dest), ".tarxz-extract-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(extractDir)
	if err := extractTarXz(tarXzFile, extractDir); err != nil {
		return err
	}
	src := filepath.Join(extractDir, relPrefix)
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	dst := filepath.Join(dest, relPrefix)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

func extractTarXzForGOOS(goos, programFiles, systemRoot, tarXzFile, dest string) error {
	tarCommand := "tar"
	tarArgs := []string{"-xf", tarXzFile, "-C", dest}
	if goos == "windows" {
		if sevenZip := windowsSevenZip(programFiles); sevenZip != "" {
			return extractTarXzWith7Zip(sevenZip, tarXzFile, dest)
		}
		tarCommand = windowsTarCommand(systemRoot)
	}
	cmd := exec.Command(tarCommand, tarArgs...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tar -xf: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func extractTarXzWith7Zip(sevenZip, tarXzFile, dest string) error {
	return extractTarXzWith7ZipCommand(sevenZip, tarXzFile, dest, exec.Command)
}

func extractTarXzWith7ZipCommand(sevenZip, tarXzFile, dest string, command func(string, ...string) *exec.Cmd) error {
	decompress := command(sevenZip, "x", "-so", tarXzFile)
	extract := command(sevenZip, "x", "-si", "-ttar", "-y", "-o"+dest)
	pipe, err := decompress.StdoutPipe()
	if err != nil {
		return fmt.Errorf("7-Zip xz pipe: %w", err)
	}
	extract.Stdin = pipe
	var decompressStderr, extractStderr bytes.Buffer
	decompress.Stderr = &decompressStderr
	extract.Stdout = io.Discard
	extract.Stderr = &extractStderr

	// Start the consumer first so the decompressor can stream a multi-gigabyte
	// tar without writing a second archive to disk.
	if err := extract.Start(); err != nil {
		return fmt.Errorf("start 7-Zip tar extraction: %w", err)
	}
	if err := decompress.Start(); err != nil {
		_ = extract.Process.Kill()
		_ = extract.Wait()
		return fmt.Errorf("start 7-Zip xz decompression: %w", err)
	}
	extractErr := extract.Wait()
	decompressErr := decompress.Wait()
	if decompressErr != nil {
		return fmt.Errorf("7-Zip xz decompression: %w: %s", decompressErr, strings.TrimSpace(decompressStderr.String()))
	}
	if extractErr != nil {
		return fmt.Errorf("7-Zip tar extraction: %w: %s", extractErr, strings.TrimSpace(extractStderr.String()))
	}
	return nil
}

func windowsSevenZip(programFiles string) string {
	// WoW64 redirects ProgramFiles for an x86 LLGo process. The extractor can
	// still be a native 64-bit executable installed under ProgramW6432.
	for _, root := range []string{programFiles, os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles(x86)")} {
		if root == "" {
			continue
		}
		sevenZip := filepath.Join(root, "7-Zip", "7z.exe")
		if fileExists(sevenZip) {
			return sevenZip
		}
	}
	if sevenZip, err := exec.LookPath("7z.exe"); err == nil {
		return sevenZip
	}
	return ""
}

func windowsTarCommand(systemRoot string) string {
	if systemRoot != "" {
		nativeTar := filepath.Join(systemRoot, "System32", "tar.exe")
		if fileExists(nativeTar) {
			return nativeTar
		}
	}
	return "tar"
}

func fileExists(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}

// ExtractZip extracts a .zip archive into dest with strict path-traversal,
// symlink-escape, and safe permission guards.
func ExtractZip(zipFile, dest string) error {
	return extractZip(zipFile, dest)
}

func extractZip(zipFile, dest string) error {
	return extractZipWithPrefix(zipFile, dest, "")
}

func extractZipWithPrefix(zipFile, dest, subdirPrefix string) error {
	r, err := zip.OpenReader(zipFile)
	if err != nil {
		if r != nil {
			r.Close()
		}
		return err
	}
	defer r.Close()

	decompress := func(file *zip.File) error {
		if !filepath.IsLocal(file.Name) {
			return fmt.Errorf("unsafe ZIP entry path %q", file.Name)
		}
		if !matchesArchiveSubdirPrefix(file.Name, subdirPrefix) {
			return nil
		}
		dstPath := filepath.Join(dest, filepath.FromSlash(file.Name))

		if file.FileInfo().IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}

		if file.Mode()&os.ModeSymlink != 0 {
			rc, err := file.Open()
			if err != nil {
				return err
			}
			linkBytes, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				return readErr
			}
			linkTarget := string(linkBytes)
			if err := validateSymlinkTarget(file.Name, linkTarget); err != nil {
				return fmt.Errorf("unsafe ZIP symlink target %q in %q", linkTarget, file.Name)
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			_ = os.Remove(dstPath)
			return os.Symlink(linkTarget, dstPath)
		}

		rc, err := file.Open()
		if err != nil {
			return err
		}
		defer rc.Close()

		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		w, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeArchiveFileMode(file.Mode()))
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, rc); err != nil {
			_ = w.Close()
			return err
		}
		return w.Close()
	}

	for _, file := range r.File {
		if err = decompress(file); err != nil {
			return err
		}
	}
	return nil
}
