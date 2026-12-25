package dag_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func hostSupportsMapsAES() bool {
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}
	switch runtime.GOARCH {
	case "amd64":
		var hasAES, hasSSSE3, hasSSE41 bool
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "flags") {
				continue
			}
			for _, f := range strings.Fields(line) {
				switch f {
				case "aes":
					hasAES = true
				case "ssse3":
					hasSSSE3 = true
				case "sse4_1":
					hasSSE41 = true
				}
			}
			if hasAES && hasSSSE3 && hasSSE41 {
				return true
			}
		}
	case "arm64":
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "Features") {
				continue
			}
			for _, f := range strings.Fields(line) {
				if f == "aes" {
					return true
				}
			}
		}
	}
	return false
}

// TestE2E_PerfHotLoopsParity verifies end-to-end runtime semantics at -O2 for:
//  1. 5-body nbody simulation checksum parity (with inbounds GEPs + FMA contraction).
//  2. Go 1.20+ strict non-contraction across explicit float64(...)/float32(...) conversions.
//  3. Fast map[int], map[int32], and map[string] lookup, grow, delete, tombstone reuse,
//     and reflect.Value.MapIndex hash parity under both fallback and hardware AES paths.
func TestE2E_PerfHotLoopsParity(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("nbody-fma-and-maps-parity", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/perfhot-e2e\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"math"
	"reflect"
)

func runNBody() uint64 {
	const N = 500000
	x := [5]float64{0, 4.8414314424647209, 8.34336671824457987, 12.8943695621391310, 15.3796971148509165}
	y := [5]float64{0, -1.16032004402742839, 4.12479856412430479, -15.1111514016986312, -25.9193146099879641}
	z := [5]float64{0, -0.103622044471123109, -0.403523417114321381, -0.223307578892655734, 0.179258772950371181}
	vx := [5]float64{0, 0.00166007664274403694 * 365.24, -0.00276742510726862411 * 365.24, 0.00296460137564761618 * 365.24, 0.00268067772490389322 * 365.24}
	vy := [5]float64{0, 0.00769901118419740425 * 365.24, 0.00499852801234917238 * 365.24, 0.00237847173959480950 * 365.24, 0.00162824170038242295 * 365.24}
	vz := [5]float64{0, -0.0000690460016972063023 * 365.24, 0.0000230417297573763929 * 365.24, -0.0000296589568540237556 * 365.24, -0.0000951592254519715870 * 365.24}
	m := [5]float64{39.47841760435743, 0.03769367487038949, 0.011286326131968767, 0.0017237240570597112, 0.0020336868699246304}
	const dt = 0.01
	for step := 0; step < N; step++ {
		for i := 0; i < 5; i++ {
			for j := i + 1; j < 5; j++ {
				dx := x[i] - x[j]
				dy := y[i] - y[j]
				dz := z[i] - z[j]
				d2 := dx*dx + dy*dy + dz*dz
				mag := dt / (d2 * math.Sqrt(d2))
				vx[i] -= dx * m[j] * mag
				vy[i] -= dy * m[j] * mag
				vz[i] -= dz * m[j] * mag
				vx[j] += dx * m[i] * mag
				vy[j] += dy * m[i] * mag
				vz[j] += dz * m[i] * mag
			}
		}
		for i := 0; i < 5; i++ {
			x[i] += dt * vx[i]
			y[i] += dt * vy[i]
			z[i] += dt * vz[i]
		}
	}
	e := x[1] + y[2] + z[3] + vx[4]
	return math.Float64bits(math.Round(e*1e6) / 1e6)
}

//go:noinline
func nonFMA64Add(a, b, c float64) float64 {
	return float64(a*b) + c
}

//go:noinline
func nonFMA64Sub(a, b, c float64) float64 {
	return float64(a*b) - c
}

//go:noinline
func nonFMA64RSub(a, b, c float64) float64 {
	return c - float64(a*b)
}

//go:noinline
func nonFMA32Add(a, b, c float32) float32 {
	return float32(a*b) + c
}

//go:noinline
func nonFMA32Sub(a, b, c float32) float32 {
	return float32(a*b) - c
}

//go:noinline
func nonFMA32RSub(a, b, c float32) float32 {
	return c - float32(a*b)
}

func freshKey(n, idx int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + (idx+i*7)%26)
	}
	return string(b)
}

func checkMaps() uint64 {
	var acc uint64

	// Nil and empty maps.
	var nilInt map[int]int
	var nilStr map[string]int
	if nilInt[1] != 0 || nilStr["x"] != 0 {
		panic("nil map non-zero")
	}
	emptyInt := make(map[int]int)
	emptyStr := make(map[string]int)
	if _, ok := emptyInt[1]; ok {
		panic("empty int hit")
	}
	if _, ok := emptyStr["x"]; ok {
		panic("empty str hit")
	}

	// Small + large map[int] across multi-table growth, delete, and re-insert.
	mi := make(map[int]int)
	for i := 0; i < 4096; i++ {
		mi[i*7+3] = i*13 + 1
	}
	for i := 0; i < 4096; i += 2 {
		delete(mi, i*7+3)
	}
	for i := 0; i < 4096; i += 4 {
		mi[i*7+3] = i*19 + 5
	}
	rvI := reflect.ValueOf(mi)
	for i := 0; i < 4096; i++ {
		k := i*7 + 3
		v1 := mi[k]
		v2, ok := mi[k]
		if v1 != v2 {
			panic("map[int] v1 != v2")
		}
		rv := rvI.MapIndex(reflect.ValueOf(k))
		if ok != rv.IsValid() || (ok && int(rv.Int()) != v2) {
			panic("map[int] reflect mismatch")
		}
		if i%4 == 0 {
			if !ok || v1 != i*19+5 {
				panic("map[int] reinsert mismatch")
			}
		} else if i%2 == 0 {
			if ok || v1 != 0 {
				panic("map[int] deleted key still present")
			}
		} else {
			if !ok || v1 != i*13+1 {
				panic("map[int] surviving key mismatch")
			}
		}
		acc += uint64(v1)
	}

	// Small + large map[int32].
	m32 := make(map[int32]int32)
	for i := int32(0); i < 512; i++ {
		m32[i*11-7] = i*3 + 2
	}
	for i := int32(0); i < 512; i += 3 {
		delete(m32, i*11-7)
	}
	rv32 := reflect.ValueOf(m32)
	for i := int32(0); i < 512; i++ {
		k := i*11 - 7
		v, ok := m32[k]
		rv := rv32.MapIndex(reflect.ValueOf(k))
		if ok != rv.IsValid() || (ok && int32(rv.Int()) != v) {
			panic("map[int32] reflect mismatch")
		}
		acc += uint64(v)
	}

	// map[string] covering every length 0..64 plus 127, 128, 129, 256 (both
	// shared backing storage and freshly allocated equal keys), plus small
	// single-group map and grown multi-group map.
	lens := make([]int, 0, 70)
	for l := 0; l <= 64; l++ {
		lens = append(lens, l)
	}
	lens = append(lens, 127, 128, 129, 256)

	msSmall := make(map[string]int)
	for i := 0; i < 6; i++ {
		msSmall[freshKey(i+1, i)] = i + 100
	}
	for i := 0; i < 6; i++ {
		if got, ok := msSmall[freshKey(i+1, i)]; !ok || got != i+100 {
			panic("small map[string] mismatch")
		}
	}

	ms := make(map[string]int)
	stored := make([]string, 0, len(lens)*4)
	for _, l := range lens {
		for rep := 0; rep < 4; rep++ {
			k := freshKey(l, rep*31+l)
			ms[k] = l*1000 + rep + 1
			stored = append(stored, k)
		}
	}
	// Delete every third unique key and re-verify via mapaccess1, mapaccess2, and reflect.
	deleted := make(map[string]bool)
	for i, k := range stored {
		if i%3 == 0 && k != "" {
			delete(ms, k)
			deleted[k] = true
		}
	}
	rvS := reflect.ValueOf(ms)
	for _, k := range stored {
		kFresh := string([]byte(k))
		v1 := ms[k]
		v2, ok := ms[kFresh]
		if v1 != v2 {
			panic("map[string] shared vs fresh key mismatch")
		}
		rv := rvS.MapIndex(reflect.ValueOf(kFresh))
		if ok != rv.IsValid() || (ok && int(rv.Int()) != v2) {
			panic("map[string] reflect mismatch")
		}
		if deleted[k] && ok {
			panic("map[string] deleted key still present")
		}
		acc += uint64(v1)
	}
	return acc
}

func main() {
	nbodyChk := runNBody()

	// a*b = 1 - 2^-54 rounds to 1.0 in float64; explicit conversion MUST prevent FMA.
	a64 := 1.0 + math.Ldexp(1, -27)
	b64 := 1.0 - math.Ldexp(1, -27)
	r64Add := math.Float64bits(nonFMA64Add(a64, b64, -1.0))
	r64Sub := math.Float64bits(nonFMA64Sub(a64, b64, 1.0))
	r64RSub := math.Float64bits(nonFMA64RSub(a64, b64, 1.0))
	r64FMA := math.Float64bits(math.FMA(a64, b64, -1.0))

	// a*b = 1 - 2^-26 rounds to 1.0 in float32; explicit conversion MUST prevent FMA.
	a32 := float32(1.0) + float32(math.Ldexp(1, -13))
	b32 := float32(1.0) - float32(math.Ldexp(1, -13))
	r32Add := math.Float32bits(nonFMA32Add(a32, b32, -1.0))
	r32Sub := math.Float32bits(nonFMA32Sub(a32, b32, 1.0))
	r32RSub := math.Float32bits(nonFMA32RSub(a32, b32, 1.0))

	if r64Add != 0 || r64Sub != 0 || r64RSub != 0 || r64FMA == 0 {
		panic(fmt.Sprintf("float64 non-FMA failed: add=%x sub=%x rsub=%x fma=%x", r64Add, r64Sub, r64RSub, r64FMA))
	}
	if r32Add != 0 || r32Sub != 0 || r32RSub != 0 {
		panic(fmt.Sprintf("float32 non-FMA failed: add=%x sub=%x rsub=%x", r32Add, r32Sub, r32RSub))
	}

	mapAcc := checkMaps()
	fmt.Printf("nbody=%d f64=%x,%x,%x,%x f32=%x,%x,%x maps=%d\n",
		nbodyChk, r64Add, r64Sub, r64RSub, r64FMA, r32Add, r32Sub, r32RSub, mapAcc)
}
`)

		wantOut := runStockGoRunRaw(t, modDir)
		if !strings.Contains(string(wantOut), "nbody=4614999839090801153") {
			t.Fatalf("unexpected stock Go output: %q", string(wantOut))
		}

		cfg := build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "perfhot-e2e"),
			Target:     spec,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}
		res, err := drv.Build(context.Background(), cfg, ".")
		if err != nil {
			t.Fatalf("Build failed: %v", err)
		}
		gotOut := runNativeBinaryRaw(t, res.OutputPath)
		if !bytes.Equal(gotOut, wantOut) {
			t.Fatalf("stdout mismatch vs stock Go:\ngot : %q\nwant: %q", string(gotOut), string(wantOut))
		}
	})

	// Hardware AES map hash parity test (runs on darwin/arm64 and on linux/{amd64,arm64}
	// hosts whose CPU exposes the AES instructions required by internal/runtime/maps).
	if hostSupportsMapsAES() {
		t.Run("maps-aes-hash-parity", func(t *testing.T) {
			drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/perfhot-aes\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	_ "unsafe"
)

//go:linkname mapsInitAlgAES internal/runtime/maps.initAlgAES
func mapsInitAlgAES()

func makeKey(n, idx int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('A' + (idx+i*13)%26)
	}
	return string(b)
}

func main() {
	mapsInitAlgAES()

	// Cross-check inlined AES hash (mapaccess/mapassign) against out-of-line
	// Plan 9 assembly AES hash (reflect.MapIndex and delete) across all key sizes.
	mi := make(map[int]int)
	for i := 0; i < 4096; i++ {
		mi[i*7+3] = i * 13
	}
	rvI := reflect.ValueOf(mi)
	for i := 0; i < 4096; i++ {
		k := i*7 + 3
		v, ok := mi[k]
		rv := rvI.MapIndex(reflect.ValueOf(k))
		if !ok || v != i*13 || !rv.IsValid() || int(rv.Int()) != v {
			panic("AES map[int] mismatch")
		}
	}
	for i := 0; i < 4096; i += 2 {
		delete(mi, i*7+3)
	}
	if len(mi) != 2048 {
		panic("AES map[int] delete len mismatch")
	}

	m32 := make(map[int32]int32)
	for i := int32(0); i < 512; i++ {
		m32[i*9+1] = i * 5
	}
	rv32 := reflect.ValueOf(m32)
	for i := int32(0); i < 512; i++ {
		k := i*9 + 1
		v, ok := m32[k]
		rv := rv32.MapIndex(reflect.ValueOf(k))
		if !ok || v != i*5 || !rv.IsValid() || int32(rv.Int()) != v {
			panic("AES map[int32] mismatch")
		}
	}

	lens := make([]int, 0, 70)
	for l := 0; l <= 64; l++ {
		lens = append(lens, l)
	}
	lens = append(lens, 127, 128, 129, 256)
	ms := make(map[string]int)
	keys := make([]string, 0, len(lens)*4)
	for _, l := range lens {
		for rep := 0; rep < 4; rep++ {
			k := makeKey(l, rep*17+l)
			ms[k] = l*100 + rep + 1
			keys = append(keys, k)
		}
	}
	rvS := reflect.ValueOf(ms)
	for _, k := range keys {
		kCopy := string([]byte(k))
		v1 := ms[k]
		v2, ok := ms[kCopy]
		rv := rvS.MapIndex(reflect.ValueOf(kCopy))
		if !ok || v1 != v2 || !rv.IsValid() || int(rv.Int()) != v1 {
			panic(fmt.Sprintf("AES map[string] len=%d mismatch", len(k)))
		}
	}
	for _, k := range keys {
		delete(ms, k)
	}
	if len(ms) != 0 {
		panic(fmt.Sprintf("AES map[string] delete left %d entries", len(ms)))
	}
	fmt.Println("aes-ok")
}
`)

			cfg := build.Config{
				Dir:        modDir,
				OutputPath: filepath.Join(t.TempDir(), "perfhot-aes"),
				Target:     spec,
				OptLevel:   build.OptO2,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}
			res, err := drv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build AES parity failed: %v", err)
			}
			gotOut := strings.TrimSpace(string(runNativeBinaryRaw(t, res.OutputPath)))
			if gotOut != "aes-ok" {
				t.Fatalf("unexpected AES parity output: %q", gotOut)
			}
		})
	}
}
