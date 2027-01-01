package irgate_test

import (
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func binaryBSSSize(t *testing.T, binPath string) uint64 {
	t.Helper()
	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		var total uint64
		for _, sec := range f.Sections {
			if sec.Name == "__bss" || sec.Name == "__common" {
				total += sec.Size
			}
		}
		return total
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		var total uint64
		for _, sec := range f.Sections {
			if sec.Name == ".bss" {
				total += sec.Size
			}
		}
		return total
	}
	if f, err := pe.Open(binPath); err == nil {
		defer f.Close()
		var total uint64
		for _, sec := range f.Sections {
			if sec.Name == ".bss" {
				total += uint64(sec.VirtualSize)
			}
		}
		return total
	}
	return 0
}

func TestE2E_IPADeadMemProfilePruning(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)
	onlyRT := map[string]bool{"runtime": true}

	// 1. Plain Go binary that imports runtime + fmt, sets/reads
	// runtime.MemProfileRate = 1, allocates objects, runs GC, and NEVER
	// reaches runtime.MemProfile or runtime/pprof.
	plainDir := t.TempDir()
	plainBin := filepath.Join(t.TempDir(), "plain-app")
	if spec.IsWindows() {
		plainBin += ".exe"
	}
	writeTestFile(t, plainDir, "go.mod", "module example.com/plainapp\n\ngo 1.24\n")
	writeTestFile(t, plainDir, "main.go", `package main

import (
	"fmt"
	"runtime"
)

var sink []*[64]byte

func main() {
	if runtime.MemProfileRate != 512*1024 {
		panic("unexpected default MemProfileRate")
	}
	runtime.MemProfileRate = 1
	if runtime.MemProfileRate != 1 {
		panic("MemProfileRate write not observed")
	}
	sink = make([]*[64]byte, 0, 256)
	for i := range 256 {
		b := new([64]byte)
		b[0] = byte(i)
		sink = append(sink, b)
	}
	runtime.GC()
	runtime.GC()
	fmt.Printf("PLAIN-OK:%d:%d\n", runtime.MemProfileRate, len(sink))
}
`)

	plainCfg := build.Config{Dir: plainDir, Target: spec, OptLevel: build.OptO2, OutputPath: plainBin}

	// 2. MemProfile-using Go binary compiled with the SAME Driver & CacheDir:
	// must NOT reuse pruned runtime artifacts and must accurately record heap allocations.
	profDir := t.TempDir()
	profBin := filepath.Join(t.TempDir(), "prof-app")
	if spec.IsWindows() {
		profBin += ".exe"
	}
	writeTestFile(t, profDir, "go.mod", "module example.com/profapp\n\ngo 1.24\n")
	writeTestFile(t, profDir, "main.go", `package main

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/pprof"
)

var sink []*[64]byte

func main() {
	runtime.MemProfileRate = 1
	sink = make([]*[64]byte, 0, 512)
	for i := range 512 {
		b := new([64]byte)
		b[0] = byte(i)
		sink = append(sink, b)
	}
	runtime.GC()
	runtime.GC()

	var recs []runtime.MemProfileRecord
	for {
		n, ok := runtime.MemProfile(recs, false)
		if ok {
			recs = recs[:n]
			break
		}
		recs = make([]runtime.MemProfileRecord, n+16)
	}
	var liveBytes int64
	for _, r := range recs {
		liveBytes += r.InUseBytes()
	}
	if liveBytes < 512*64 {
		panic(fmt.Sprintf("MemProfile liveBytes=%d, want >= %d", liveBytes, 512*64))
	}
	var buf bytes.Buffer
	if err := pprof.WriteHeapProfile(&buf); err != nil {
		panic(err)
	}
	if buf.Len() == 0 {
		panic("empty WriteHeapProfile output")
	}
	fmt.Printf("PROF-OK:%d\n", len(recs))
}
`)
	profCfg := build.Config{Dir: profDir, Target: spec, OptLevel: build.OptO2, OutputPath: profBin}

	// 4. Conservative library/plugin build modes must NOT prune MemProfile even on plain code.
	minDir := t.TempDir()
	writeTestFile(t, minDir, "go.mod", "module example.com/minrt\n\ngo 1.24\n")
	writeTestFile(t, minDir, "main.go", `package main

import "runtime"

func main() {
	runtime.MemProfileRate = 1
	runtime.GC()
}
`)

	t.Run("parallel_builds", func(t *testing.T) {
		t.Run("plain", func(t *testing.T) {
			t.Parallel()
			plainInspected, _, err := drv.InspectSelectedPackages(context.Background(), plainCfg, false, onlyRT, ".")
			if err != nil {
				t.Fatalf("InspectPackages(plain): %v", err)
			}
			plainRT := plainInspected["runtime"]
			if plainRT == nil || plainRT.CGU == nil || plainRT.Facts == nil {
				t.Fatal("missing inspected runtime package for plain binary")
			}
			if plainRT.Facts.UsesMemProfile() {
				t.Fatal("plain binary must report UsesMemProfile() == false")
			}
			for _, g := range plainRT.CGU.Globals {
				if strings.Contains(g.Sym, "gcMProf") {
					t.Fatalf("pruned runtime CGU unexpectedly contains global %s", g.Sym)
				}
			}
			if strings.Contains(plainRT.IR, "gcMProfBucketBoot") || strings.Contains(plainRT.IR, "gcMProfObjBoot") {
				t.Fatal("pruned runtime IR unexpectedly contains gcMProf bootstrap tables")
			}
			if _, err := drv.Build(context.Background(), plainCfg, "."); err != nil {
				t.Fatalf("Build(plain): %v", err)
			}
			plainOut, err := runBuiltBinaryCombinedOutput(context.Background(), plainBin)
			if err != nil || strings.TrimSpace(string(plainOut)) != "PLAIN-OK:1:256" {
				t.Fatalf("run plain binary failed: err=%v out=%q", err, string(plainOut))
			}
			plainSyms := binarySymbolNames(t, plainBin)
			assertSymbolsAbsent(t, plainSyms,
				"gcMProfBucketBoot", "gcMProfObjBoot", "gcMProfHashHeads",
				"gcMProfLock", "gcMProfLog2Tab", "gcMProfSample", "gcMProfCharge",
				"gcMProfBacktrace", "gcMProfExpRand", "gcMProfTextBounds",
			)
		})

		t.Run("prof", func(t *testing.T) {
			t.Parallel()
			profInspected, _, err := drv.InspectSelectedPackages(context.Background(), profCfg, false, onlyRT, ".")
			if err != nil {
				t.Fatalf("InspectPackages(prof): %v", err)
			}
			profRT := profInspected["runtime"]
			if profRT == nil || profRT.Facts == nil {
				t.Fatal("missing inspected runtime package for prof binary")
			}
			if !profRT.Facts.UsesMemProfile() {
				t.Fatal("MemProfile-using binary must report UsesMemProfile() == true")
			}
			if _, err := drv.Build(context.Background(), profCfg, "."); err != nil {
				t.Fatalf("Build(prof): %v", err)
			}
			profOut, err := runBuiltBinaryCombinedOutput(context.Background(), profBin)
			if err != nil || !strings.HasPrefix(strings.TrimSpace(string(profOut)), "PROF-OK:") {
				t.Fatalf("run prof binary failed: err=%v out=%q", err, string(profOut))
			}
		})

		for _, tc := range []struct {
			name string
			mode build.BuildMode
		}{
			{"conservative_c-archive", build.ModeCArchive},
			{"conservative_c-shared", build.ModeCShared},
			{"conservative_plugin", build.ModePlugin},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				libCfg := build.Config{Dir: minDir, Target: spec, OptLevel: build.OptO2, Mode: tc.mode}
				insp, _, err := drv.InspectSelectedPackages(context.Background(), libCfg, false, onlyRT, ".")
				if err != nil {
					t.Fatalf("InspectPackages(%s): %v", tc.name, err)
				}
				rtArt := insp["runtime"]
				if rtArt == nil || rtArt.CGU == nil {
					t.Fatalf("%s: missing runtime artifact", tc.name)
				}
				foundMProf := false
				for _, g := range rtArt.CGU.Globals {
					if strings.Contains(g.Sym, "gcMProfBucketBoot") {
						foundMProf = true
						break
					}
				}
				if !foundMProf {
					t.Fatalf("%s build mode must conservatively retain MemProfile tables", tc.name)
				}
			})
		}
	})

	// 3. Re-building plain binary on the same warm Driver & CacheDir after prof
	// completed must hit cache and still stay 100% free of gcMProf* symbols.
	plainBin2 := filepath.Join(t.TempDir(), "plain-app-warm")
	if spec.IsWindows() {
		plainBin2 += ".exe"
	}
	plainCfg2 := plainCfg
	plainCfg2.OutputPath = plainBin2
	if _, _, err := drv.BuildWithMetrics(context.Background(), plainCfg2, "."); err != nil {
		t.Fatalf("Build(plain warm): %v", err)
	}
	assertSymbolsAbsent(t, binarySymbolNames(t, plainBin2),
		"gcMProfBucketBoot", "gcMProfObjBoot", "gcMProfHashHeads", "gcMProfSample",
	)

	plainInfo, _ := os.Stat(plainBin)
	profInfo, _ := os.Stat(profBin)
	if plainInfo != nil && profInfo != nil {
		t.Logf("binary size: plain=%d B (bss=%d B), prof=%d B (bss=%d B)",
			plainInfo.Size(), binaryBSSSize(t, plainBin), profInfo.Size(), binaryBSSSize(t, profBin))
	}
}
