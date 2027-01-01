package dag

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestExportHeaderHeaderTypedefAndOverlay(t *testing.T) {
	drv, _, err := SharedTestDriver()
	if err != nil {
		t.Skipf("shared driver unavailable: %v", err)
	}

	t.Run("HeaderTypedef", func(t *testing.T) {
		dir := t.TempDir()
		writeUnitFile(t, dir, "go.mod", "module example.com/exphdr\n\ngo 1.24\n")
		writeUnitFile(t, dir, "types.h", "typedef long custom_id_t;\n")
		writeUnitFile(t, dir, "lib.go", `package main

/*
#include "types.h"
*/
import "C"

//export WrapID
func WrapID(x C.custom_id_t) C.custom_id_t {
	return x + 1
}

func main() {}
`)
		cfg := build.Config{
			Dir:      dir,
			Mode:     build.ModeCArchive,
			CacheDir: sharedPkgCache(t),
		}
		hdr, err := drv.EmitCExportHeader(t.Context(), cfg, ".")
		if err != nil {
			t.Fatalf("EmitCExportHeader(HeaderTypedef): %v", err)
		}
		got := string(hdr)
		if !strings.Contains(got, `#include "types.h"`) {
			t.Fatalf("header missing #include \"types.h\":\n%s", got)
		}
		if !strings.Contains(got, "extern custom_id_t WrapID(custom_id_t x);") {
			t.Fatalf("header missing resolved typedef export:\n%s", got)
		}
	})

	t.Run("SourceOverlay", func(t *testing.T) {
		dir := t.TempDir()
		writeUnitFile(t, dir, "go.mod", "module example.com/expoverlay\n\ngo 1.24\n")
		diskFile := filepath.Join(dir, "lib.go")
		writeUnitFile(t, dir, "lib.go", "package main\n\nfunc main() {}\n")

		ovSrc := []byte(`package main

//export FromOverlay
func FromOverlay(a int32) int32 {
	return a * 2
}

func main() {}
`)
		cfg := build.Config{
			Dir:      dir,
			Mode:     build.ModeCShared,
			CacheDir: sharedPkgCache(t),
			Overlay:  map[string][]byte{diskFile: ovSrc},
		}
		hdr, err := drv.EmitCExportHeader(t.Context(), cfg, ".")
		if err != nil {
			t.Fatalf("EmitCExportHeader(Overlay): %v", err)
		}
		if !strings.Contains(string(hdr), "extern GoInt32 FromOverlay(GoInt32 a);") {
			t.Fatalf("header missing overlay export:\n%s", string(hdr))
		}

		// Also verify -overlay JSON file resolution via effectiveUserOverlay.
		ovReplPath := filepath.Join(dir, "alt_lib.go")
		if err := os.WriteFile(ovReplPath, ovSrc, 0o644); err != nil {
			t.Fatal(err)
		}
		ovJSON, err := json.Marshal(map[string]map[string]string{
			"Replace": {diskFile: ovReplPath},
		})
		if err != nil {
			t.Fatal(err)
		}
		ovFile := filepath.Join(dir, "overlay.json")
		if err := os.WriteFile(ovFile, ovJSON, 0o644); err != nil {
			t.Fatal(err)
		}
		cfgFile := build.Config{
			Dir:         dir,
			Mode:        build.ModeCShared,
			CacheDir:    sharedPkgCache(t),
			OverlayFile: "overlay.json",
		}
		hdr2, err := drv.EmitCExportHeader(t.Context(), cfgFile, ".")
		if err != nil {
			t.Fatalf("EmitCExportHeader(OverlayFile): %v", err)
		}
		if !strings.Contains(string(hdr2), "extern GoInt32 FromOverlay(GoInt32 a);") {
			t.Fatalf("header missing OverlayFile export:\n%s", string(hdr2))
		}
	})

	t.Run("UnresolvedTypedefReturnsError", func(t *testing.T) {
		dir := t.TempDir()
		writeUnitFile(t, dir, "go.mod", "module example.com/expbad\n\ngo 1.24\n")
		writeUnitFile(t, dir, "lib.go", `package main

import "C"

//export Broken
func Broken(x C.nonexistent_typedef_t) C.nonexistent_typedef_t {
	return x
}

func main() {}
`)
		cfg := build.Config{
			Dir:      dir,
			Mode:     build.ModeCArchive,
			CacheDir: sharedPkgCache(t),
		}
		if _, err := drv.EmitCExportHeader(t.Context(), cfg, "."); err == nil {
			t.Fatal("expected error for unresolved C typedef in //export, got nil")
		} else if !strings.Contains(err.Error(), "nonexistent_typedef_t") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
