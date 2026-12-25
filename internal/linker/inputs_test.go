package linker

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanResolveExternalInputs(t *testing.T) {
	dir := t.TempDir()
	objA := filepath.Join(dir, "main.o")
	arcV1 := filepath.Join(dir, "libfoo.a")
	arcBar := filepath.Join(dir, "libbar.a")
	soBar := filepath.Join(dir, "libbar.so")
	winLib := filepath.Join(dir, "custom.lib")
	listFile := filepath.Join(dir, "objs.filelist")
	extraObj := filepath.Join(dir, "extra.o")

	write := func(p, body string) [32]byte {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		return sha256.Sum256([]byte(body))
	}
	_ = write(objA, "obj-main")
	sumFoo1 := write(arcV1, "foo-v1")
	sumBarA := write(arcBar, "bar-static")
	sumBarSO := write(soBar, "bar-shared")
	sumWin := write(winLib, "win-lib-v1")
	sumExtra := write(extraObj, "extra-obj")
	sumList := write(listFile, extraObj+"\n")

	// 1. Darwin direct ld: -Wl,-force_load unwrapped to -force_load + -L/-l + cfg.Inputs skipped.
	pDarwin, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:      &toolchain.NativeToolchain{SDKPath: "/SDK"},
		Output:     filepath.Join(dir, "app"),
		Inputs:     []Input{{Path: objA, Kind: InputObject}},
		LibDirs:    []string{dir},
		Libs:       []string{"bar", "System"},
		ExtraFlags: []string{"-Wl,-force_load," + arcV1, "-Wl,-filelist," + listFile},
	})
	if err != nil {
		t.Fatalf("PlanLink(darwin): %v", err)
	}
	gotDarwin := pDarwin.ResolveExternalInputs()
	if len(gotDarwin) != 4 {
		t.Fatalf("darwin external inputs = %+v (len %d), want 4 (libbar.a, libfoo.a, filelist, extra.o)", gotDarwin, len(gotDarwin))
	}
	if gotDarwin[0].Path != arcBar || gotDarwin[0].Digest != sumBarA || gotDarwin[0].Explicit {
		t.Fatalf("darwin[0] = %+v, want searched %s", gotDarwin[0], arcBar)
	}
	if gotDarwin[1].Path != arcV1 || gotDarwin[1].Digest != sumFoo1 || !gotDarwin[1].Explicit || !gotDarwin[1].Readable {
		t.Fatalf("darwin[1] = %+v, want explicit %s", gotDarwin[1], arcV1)
	}
	if gotDarwin[2].Path != listFile || gotDarwin[2].Digest != sumList {
		t.Fatalf("darwin[2] = %+v, want filelist %s", gotDarwin[2], listFile)
	}
	if gotDarwin[3].Path != extraObj || gotDarwin[3].Digest != sumExtra {
		t.Fatalf("darwin[3] = %+v, want listed %s", gotDarwin[3], extraObj)
	}

	// Updating libfoo.a in place MUST immediately change the resolved digest.
	sumFoo2 := write(arcV1, "foo-v2")
	gotDarwin2 := pDarwin.ResolveExternalInputs()
	if gotDarwin2[1].Digest != sumFoo2 || gotDarwin2[1].Digest == sumFoo1 {
		t.Fatalf("in-place archive update not reflected: got %x want %x", gotDarwin2[1].Digest, sumFoo2)
	}

	// 2. Linux clang driver: -Wl,--whole-archive,<path>,--no-whole-archive + -lbar vs -Bstatic -lbar + -l:libfoo.a.
	pLinux, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Output:     filepath.Join(dir, "app.elf"),
		Inputs:     []Input{{Path: objA, Kind: InputObject}},
		LibDirs:    []string{dir},
		ExtraFlags: []string{"-Wl,--whole-archive," + arcV1 + ",--no-whole-archive", "-lbar", "-Wl,-Bstatic,-lbar,-Bdynamic", "-l:libfoo.a"},
	})
	if err != nil {
		t.Fatalf("PlanLink(linux): %v", err)
	}
	gotLinux := pLinux.ResolveExternalInputs()
	if len(gotLinux) != 4 {
		t.Fatalf("linux external inputs = %+v (len %d), want 4", gotLinux, len(gotLinux))
	}
	if gotLinux[0].Path != arcV1 || gotLinux[0].Digest != sumFoo2 {
		t.Fatalf("linux[0] = %+v, want %s", gotLinux[0], arcV1)
	}
	if gotLinux[1].Path != soBar || gotLinux[1].Digest != sumBarSO {
		t.Fatalf("linux[1] = %+v, want dynamic %s", gotLinux[1], soBar)
	}
	if gotLinux[2].Path != arcBar || gotLinux[2].Digest != sumBarA {
		t.Fatalf("linux[2] = %+v, want -Bstatic %s", gotLinux[2], arcBar)
	}
	if gotLinux[3].Path != arcV1 || gotLinux[3].Digest != sumFoo2 {
		t.Fatalf("linux[3] = %+v, want -l:libfoo.a %s", gotLinux[3], arcV1)
	}

	// 3. Windows lld-link: /WHOLEARCHIVE:<path>, /LIBPATH: + custom.lib, skipping kernel32.lib & cfg.Inputs.
	pWin, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output:     filepath.Join(dir, "app.exe"),
		Inputs:     []Input{{Path: objA, Kind: InputObject}},
		LibDirs:    []string{dir},
		Libs:       []string{"custom"},
		ExtraFlags: []string{"/WHOLEARCHIVE:" + arcV1},
	})
	if err != nil {
		t.Fatalf("PlanLink(windows): %v", err)
	}
	gotWin := pWin.ResolveExternalInputs()
	if len(gotWin) != 2 {
		t.Fatalf("windows external inputs = %+v (len %d), want 2 (custom.lib + WHOLEARCHIVE)", gotWin, len(gotWin))
	}
	if gotWin[0].Path != winLib || gotWin[0].Digest != sumWin || gotWin[0].Explicit {
		t.Fatalf("windows[0] = %+v, want searched %s", gotWin[0], winLib)
	}
	if gotWin[1].Path != arcV1 || gotWin[1].Digest != sumFoo2 || !gotWin[1].Explicit {
		t.Fatalf("windows[1] = %+v, want explicit %s", gotWin[1], arcV1)
	}

	// 4. Missing explicit external archive must be surfaced as Explicit=true, Readable=false.
	missingPath := filepath.Join(dir, "missing.a")
	pMissing, err := PlanLink(Config{
		Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Output:     filepath.Join(dir, "app"),
		Inputs:     []Input{{Path: objA, Kind: InputObject}},
		ExtraFlags: []string{"-Wl,-force_load," + missingPath},
	})
	if err != nil {
		t.Fatalf("PlanLink(missing): %v", err)
	}
	gotMissing := pMissing.ResolveExternalInputs()
	if len(gotMissing) != 1 || !gotMissing[0].Explicit || gotMissing[0].Readable {
		t.Fatalf("missing archive = %+v, want 1 Explicit=true Readable=false entry", gotMissing)
	}
}
