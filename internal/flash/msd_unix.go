//go:build !windows

package flash

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func findOSMSDVolume(names []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("%w: no volume names specified", ErrMSDVolumeNotFound)
	}
	roots := osMSDRoots()
	if mount, err := findMSDVolumeInRoots(names, roots); err == nil {
		return mount, nil
	}
	if runtime.GOOS == "linux" {
		if mount, ok := findLinuxProcMountVolume("/proc/mounts", names); ok {
			return mount, nil
		}
	}
	return "", fmt.Errorf("%w: expected one of %v", ErrMSDVolumeNotFound, names)
}

func osMSDRoots() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/Volumes"}
	case "linux":
		var roots []string
		if user := os.Getenv("USER"); user != "" {
			roots = append(roots,
				filepath.Join("/media", user),
				filepath.Join("/run/media", user),
			)
		}
		roots = append(roots, "/media", "/mnt")
		return roots
	default:
		var roots []string
		roots = append(roots, "/Volumes")
		if user := os.Getenv("USER"); user != "" {
			roots = append(roots,
				filepath.Join("/media", user),
				filepath.Join("/run/media", user),
			)
		}
		roots = append(roots, "/mnt")
		return roots
	}
}

func findLinuxProcMountVolume(procMountsPath string, names []string) (string, bool) {
	f, err := os.Open(procMountsPath)
	if err != nil {
		return "", false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		// Decode octal space escapes (\040) used by /proc/mounts.
		mountPoint := strings.ReplaceAll(fields[1], `\040`, " ")
		base := filepath.Base(mountPoint)
		for _, want := range names {
			if strings.EqualFold(base, strings.TrimSpace(want)) {
				if st, err := os.Stat(mountPoint); err == nil && st.IsDir() {
					return mountPoint, true
				}
			}
		}
	}
	return "", false
}
