package dag

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestSourceDigestEnvSingleModFileReadAndNoAsmDoubleHash(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	modContent := "module example.com/digestbench\n\ngo 1.24\n// " + strings.Repeat("m", 4040) + "\n"
	modPath := filepath.Join(root, "alt.mod")
	if err := os.WriteFile(modPath, []byte(modContent), 0o644); err != nil {
		t.Fatal(err)
	}

	const numPkgs = 32
	nodes := make([]*packages.GraphNode, numPkgs)
	goPayload := []byte("package p\n// " + strings.Repeat("g", 2000) + "\nfunc F() int { return 1 }\n")
	asmPayload := []byte("// " + strings.Repeat("a", 4090) + "\n")
	hdrPayload := []byte("#define X 1\n// " + strings.Repeat("h", 1000) + "\n")

	for i := range numPkgs {
		dir := filepath.Join(root, fmt.Sprintf("pkg%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		g1 := filepath.Join(dir, "a.go")
		g2 := filepath.Join(dir, "b.go")
		sArm := filepath.Join(dir, "asm_arm64.s")
		sAmd := filepath.Join(dir, "asm_amd64.s")
		s386 := filepath.Join(dir, "asm_386.s")
		sRisc := filepath.Join(dir, "asm_riscv64.s")
		hdr := filepath.Join(dir, "defs.h")
		for p, data := range map[string][]byte{
			g1: goPayload, g2: goPayload,
			sArm: asmPayload, sAmd: asmPayload, s386: asmPayload, sRisc: asmPayload,
			hdr: hdrPayload,
		} {
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		nodes[i] = &packages.GraphNode{
			ID:          fmt.Sprintf("example.com/digestbench/pkg%02d", i),
			PkgPath:     fmt.Sprintf("example.com/digestbench/pkg%02d", i),
			Name:        fmt.Sprintf("pkg%02d", i),
			Dir:         dir,
			GoFiles:     []string{g1, g2},
			AsmFiles:    []string{sArm},
			HeaderFiles: []string{hdr},
		}
	}

	// Verify collectSiblingNativeFilesWithIndex excludes lowercase .s files
	// (including node.AsmFiles and other-arch .s siblings) while keeping .h/.S.
	ovIdx := newOverlayIndex(nil)
	sibs0 := collectSiblingNativeFilesWithIndex(nodes[0], ovIdx)
	if len(sibs0) != 1 || filepath.Base(sibs0[0]) != "defs.h" {
		t.Fatalf("unexpected siblings for pkg00: %v (want only defs.h)", sibs0)
	}
	upperS := filepath.Join(nodes[0].Dir, "native.S")
	if err := os.WriteFile(upperS, []byte(".text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sibsWithUpperS := collectSiblingNativeFilesWithIndex(nodes[0], ovIdx)
	if len(sibsWithUpperS) != 2 || filepath.Base(sibsWithUpperS[0]) != "defs.h" || filepath.Base(sibsWithUpperS[1]) != "native.S" {
		t.Fatalf("uppercase .S must stay in siblings, got: %v", sibsWithUpperS)
	}
	if err := os.Remove(upperS); err != nil {
		t.Fatal(err)
	}

	nowVal := time.Now()
	si := NewStatIndex(DefaultStatTickMargin, func() time.Time { return nowVal })
	var statCalls, asmStatCalls, modStatCalls atomic.Int64
	cleanMod := filepath.Clean(modPath)
	origStat := si.statMeta
	si.statMeta = func(path string) (fileMeta, error) {
		statCalls.Add(1)
		if filepath.Ext(path) == ".s" {
			asmStatCalls.Add(1)
		}
		if filepath.Clean(path) == cleanMod {
			modStatCalls.Add(1)
		}
		return origStat(path)
	}
	drv := &Driver{statIndex: si}
	cfg := build.Config{Dir: root, ModFile: modPath, Target: spec}

	runPass := func(label string) ([][32]byte, int64, int64, int64) {
		statCalls.Store(0)
		asmStatCalls.Store(0)
		modStatCalls.Store(0)
		t0 := time.Now()
		srcEnv, err := newSourceDigestEnv(cfg, drv.statIndex)
		if err != nil {
			t.Fatal(err)
		}
		digests := make([][32]byte, numPkgs)
		for i, n := range nodes {
			d, _, err := drv.computeNodeSourceDigestWithEnv(n, n.PkgPath, spec, nil, nil, ovIdx, srcEnv)
			if err != nil {
				t.Fatal(err)
			}
			digests[i] = srcEnv.mixBuildOptions(d)
		}
		dur := time.Since(t0)
		sc, ac, mc := statCalls.Load(), asmStatCalls.Load(), modStatCalls.Load()
		t.Logf("[AFTER synthetic 32-pkg %s] statCalls=%d asmStatCalls=%d modStatCalls=%d dur=%v",
			label, sc, ac, mc, dur)
		return digests, sc, ac, mc
	}

	// Pass 1: cold within racy window (2 stats per file: pre-stat + post-stat).
	// 32 pkgs * (2 go + 1 asm + 1 hdr) * 2 + 1 modfile * 2 = 258 total stats, 64 asm stats, 2 modfile stats (1 read).
	dCold, scCold, acCold, mcCold := runPass("cold_smudged")
	if scCold != 258 || acCold != 64 || mcCold != 2 {
		t.Fatalf("cold stats = (total=%d asm=%d mod=%d), want (258, 64, 2)", scCold, acCold, mcCold)
	}

	// Advance clock past tickMargin and settle.
	nowVal = nowVal.Add(10 * time.Second)
	runPass("settle")

	// Pass 3: warm settled (1 stat per file on ctime-bearing OSes; 2 stats per
	// file on ctime-less OSes such as Windows where StatIndex conservatively
	// keeps entries smudged and re-hashes each Digest call once).
	// 32 pkgs * (2 go + 1 active asm + 1 hdr) + 1 modfile = 129 Digest calls.
	warmStatsPerDigest := int64(1)
	if !statHasCtime {
		warmStatsPerDigest = 2
	}
	wantWarmTotal := 129 * warmStatsPerDigest
	wantWarmAsm := 32 * warmStatsPerDigest
	wantWarmMod := 1 * warmStatsPerDigest
	dWarm, scWarm, acWarm, mcWarm := runPass("warm_settled")
	if scWarm != wantWarmTotal || acWarm != wantWarmAsm || mcWarm != wantWarmMod {
		t.Fatalf("warm stats = (total=%d asm=%d mod=%d), want (%d, %d, %d)",
			scWarm, acWarm, mcWarm, wantWarmTotal, wantWarmAsm, wantWarmMod)
	}
	for i := range numPkgs {
		if dCold[i] != dWarm[i] {
			t.Fatalf("pkg%02d digest drifted between cold and warm", i)
		}
	}

	// Verify bit-identical mixBuildOptions vs mixBuildOptionsDigest.
	base, _, err := drv.computeNodeSourceDigestWithIndex(nodes[0], nodes[0].PkgPath, spec, nil, nil, ovIdx)
	if err != nil {
		t.Fatal(err)
	}
	mixedLegacy, err := mixBuildOptionsDigest(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if mixedLegacy != dWarm[0] {
		t.Fatalf("mixBuildOptionsDigest diverged from sourceDigestEnv.mixBuildOptions")
	}

	// Verify editing an active .s file invalidates pkg00's digest.
	if err := os.WriteFile(nodes[0].AsmFiles[0], append(asmPayload, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	dAfterAsm, _, _, _ := runPass("after_asm_edit")
	if dAfterAsm[0] == dWarm[0] {
		t.Fatal("editing active node.AsmFiles .s did not invalidate source digest")
	}
	if dAfterAsm[1] != dWarm[1] {
		t.Fatal("editing pkg00 .s unexpectedly invalidated pkg01")
	}

	// Verify editing a sibling .h file invalidates pkg00's digest.
	if err := os.WriteFile(nodes[0].HeaderFiles[0], append(hdrPayload, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	dAfterHdr, _, _, _ := runPass("after_hdr_edit")
	if dAfterHdr[0] == dAfterAsm[0] {
		t.Fatal("editing sibling .h did not invalidate source digest")
	}

	// Verify editing -modfile invalidates all packages via newSourceDigestEnv.
	if err := os.WriteFile(modPath, []byte(modContent+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dAfterMod, _, _, _ := runPass("after_modfile_edit")
	if dAfterMod[0] == dAfterHdr[0] || dAfterMod[1] == dWarm[1] {
		t.Fatal("editing -modfile did not invalidate build digests")
	}

	// Verify changing a CGo env var invalidates sourceDigestEnv.
	t.Setenv("CGO_CFLAGS", "-DTEST_DIGEST_ENV=1")
	dAfterEnv, _, _, _ := runPass("after_cgo_env_edit")
	if dAfterEnv[0] == dAfterMod[0] {
		t.Fatal("changing CGO_CFLAGS did not invalidate source digest")
	}
}

func TestSourceDigestEnvRealMultiPkgMeasurement(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	realRoot := t.TempDir()
	realModBody := "module example.com/realbench\n\ngo 1.24\n// " + strings.Repeat("x", 4000) + "\n"
	if err := os.WriteFile(filepath.Join(realRoot, "go.mod"), []byte(realModBody), 0o644); err != nil {
		t.Fatal(err)
	}
	altRealMod := filepath.Join(realRoot, "alt.mod")
	if err := os.WriteFile(altRealMod, []byte(realModBody), 0o644); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main
import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
)
func main() {
	sum := sha256.Sum256([]byte("hello"))
	b, _ := json.Marshal(sum[:])
	z := new(big.Int).SetBytes(sum[:])
	fmt.Println(len(b), z.BitLen(), reflect.TypeOf(z).String())
}
`
	if err := os.WriteFile(filepath.Join(realRoot, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	realDrv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer realDrv.Close()
	realCfg := build.Config{Dir: realRoot, ModFile: altRealMod, Target: spec}
	graph, err := realDrv.LoadPackageGraph(realCfg, ".")
	if err != nil {
		t.Fatal(err)
	}

	realNow := time.Now().Add(10 * time.Second)
	realSI := NewStatIndex(DefaultStatTickMargin, func() time.Time { return realNow })
	var rStats, rAsmStats, rModStats, rAsmBytes atomic.Int64
	cleanMod := filepath.Clean(altRealMod)
	origStat := realSI.statMeta
	realSI.statMeta = func(path string) (fileMeta, error) {
		rStats.Add(1)
		if filepath.Ext(path) == ".s" {
			rAsmStats.Add(1)
		}
		if filepath.Clean(path) == cleanMod {
			rModStats.Add(1)
		}
		return origStat(path)
	}
	realDrv.statIndex = realSI
	ovIdx := newOverlayIndex(nil)
	topo := graph.TopologicalOrder()

	t0 := time.Now()
	srcEnv, err := newSourceDigestEnv(realCfg, realDrv.statIndex)
	if err != nil {
		t.Fatal(err)
	}
	pkgCount := 0
	var activeAsmCount int64
	for _, n := range topo {
		if n.PkgPath == "unsafe" {
			continue
		}
		pkgCount++
		d, _, err := realDrv.computeNodeSourceDigestWithEnv(n, n.PkgPath, spec, nil, nil, ovIdx, srcEnv)
		if err != nil {
			t.Fatal(err)
		}
		_ = srcEnv.mixBuildOptions(d)
		activeAsmCount += int64(len(n.AsmFiles))
		for _, p := range n.AsmFiles {
			if info, serr := os.Stat(p); serr == nil {
				rAsmBytes.Add(info.Size())
			}
		}
	}
	t.Logf("[AFTER real graph (%d pkgs) cold] statCalls=%d asmStatCalls=%d asmHashedBytes=%d modStatCalls=%d modfileReads=1 modfileBytes=%d dur=%v",
		pkgCount, rStats.Load(), rAsmStats.Load(), rAsmBytes.Load(), rModStats.Load(), len(realModBody), time.Since(t0))
	if rModStats.Load() != 2 {
		t.Fatalf("cold real build expected 2 modfile stats (1 Digest call), got %d", rModStats.Load())
	}
	if rAsmStats.Load() != 2*activeAsmCount {
		t.Fatalf("cold real build expected %d active .s stats (2 per active .s, zero non-target/double hashes), got %d", 2*activeAsmCount, rAsmStats.Load())
	}

	rStats.Store(0)
	rAsmStats.Store(0)
	rModStats.Store(0)
	t1 := time.Now()
	srcEnv2, err := newSourceDigestEnv(realCfg, realDrv.statIndex)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range topo {
		if n.PkgPath == "unsafe" {
			continue
		}
		d, _, err := realDrv.computeNodeSourceDigestWithEnv(n, n.PkgPath, spec, nil, nil, ovIdx, srcEnv2)
		if err != nil {
			t.Fatal(err)
		}
		_ = srcEnv2.mixBuildOptions(d)
	}
	warmStatsPerDigest := int64(1)
	warmModReads := 0
	warmModBytes := 0
	if !statHasCtime {
		warmStatsPerDigest = 2
		warmModReads = 1
		warmModBytes = len(realModBody)
	}
	t.Logf("[AFTER real graph (%d pkgs) warm] statCalls=%d asmStatCalls=%d modStatCalls=%d modfileReads=%d modfileBytes=%d dur=%v",
		pkgCount, rStats.Load(), rAsmStats.Load(), rModStats.Load(), warmModReads, warmModBytes, time.Since(t1))
	if rModStats.Load() != warmStatsPerDigest {
		t.Fatalf("warm real build expected %d modfile stat(s) (1 Digest call across %d pkgs), got %d", warmStatsPerDigest, pkgCount, rModStats.Load())
	}
	if rAsmStats.Load() != warmStatsPerDigest*activeAsmCount {
		t.Fatalf("warm real build expected %d active .s stats, got %d", warmStatsPerDigest*activeAsmCount, rAsmStats.Load())
	}
}
