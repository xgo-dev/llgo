package flash

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrMSDVolumeNotFound is returned when no matching mass-storage bootloader
// volume is currently mounted.
var ErrMSDVolumeNotFound = errors.New("flash: MSD volume not found")

// VolumeFinder locates a mounted mass-storage bootloader directory matching
// any of the expected volume labels.
type VolumeFinder interface {
	FindVolume(names []string) (string, error)
}

// VolumeFinderFunc adapts a function to VolumeFinder.
type VolumeFinderFunc func(names []string) (string, error)

func (f VolumeFinderFunc) FindVolume(names []string) (string, error) {
	return f(names)
}

type osVolumeFinder struct{}

func (osVolumeFinder) FindVolume(names []string) (string, error) {
	return findOSMSDVolume(names)
}

// DefaultVolumeFinder returns the native OS mass-storage volume locator.
func DefaultVolumeFinder() VolumeFinder {
	return osVolumeFinder{}
}

func findMSDVolumeInRoots(names []string, roots []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("%w: no volume names specified", ErrMSDVolumeNotFound)
	}
	for _, vol := range names {
		vol = strings.TrimSpace(vol)
		if vol == "" {
			continue
		}
		for _, root := range roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			cand := filepath.Join(root, vol)
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("%w: expected one of %v", ErrMSDVolumeNotFound, names)
}

// msdSourceFormat determines which firmware artifact format ("uf2", "hex", or
// "bin") should be copied onto an MSD bootloader volume.
func msdSourceFormat(firmwareName, binaryFormat string) string {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(firmwareName))) {
	case ".uf2":
		return "uf2"
	case ".hex", ".ihex":
		return "hex"
	case ".bin":
		return "bin"
	}
	switch strings.ToLower(strings.TrimSpace(binaryFormat)) {
	case "uf2":
		return "uf2"
	case "hex", "ihex":
		return "hex"
	case "bin":
		return "bin"
	default:
		return "uf2"
	}
}

// copyFirmwareFile streams src directly into dst and syncs before closing.
// Direct sequential writes (rather than temp+rename) are required because
// virtual FAT UF2/DAPLink bootloaders intercept writes to the target filename.
func copyFirmwareFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		// Some virtual FAT bootloaders automatically unmount upon receiving the
		// last UF2 block, so ignore sync errors after all bytes were written.
		_ = out.Close()
		return nil
	}
	return out.Close()
}
