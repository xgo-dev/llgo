//go:build !windows

package flash

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindLinuxProcMountVolume(t *testing.T) {
	tmp := t.TempDir()
	volDir := filepath.Join(tmp, "RPI RP2")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	escapedMount := filepath.Join(tmp, `RPI\040RP2`)
	mountsFile := filepath.Join(tmp, "mounts")
	content := "/dev/sda1 " + escapedMount + " vfat rw,relatime 0 0\n"
	if err := os.WriteFile(mountsFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got, ok := findLinuxProcMountVolume(mountsFile, []string{"OTHER", "RPI RP2"})
	if !ok || got != volDir {
		t.Fatalf("findLinuxProcMountVolume = (%q, %v), want (%q, true)", got, ok, volDir)
	}
	if _, ok := findLinuxProcMountVolume(mountsFile, []string{"MISSING"}); ok {
		t.Fatal("expected missing volume not to match")
	}
}
