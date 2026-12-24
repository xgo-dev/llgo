package dag_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CompilerRTTIFixes verifies all six Stage 2-6 compiler, coroutine, and
// RTTI correctness fixes natively against stock Go (and under GOGC=0 stress):
//  1. [][N]T slice-of-arrays GEP stride & fmt.Sscanf / fmt.Sscan
//  2. clear(slice) on scalar/pointer slices & regexp.FindAllString
//  3. SwissMap memhash32/memhash64 parity on 4-byte/8-byte keys (>8 growth)
//  4. LinkOnceODR ptrToThis invariance (context.Cause, reflect.Type.Method)
//     and anonymous-struct UncommonType methods (io.MultiWriter)
//  5. for range map across coroutine suspension under GOGC=0
//  6. Recoverable panic unwinding on uncomparable interface equality
func TestE2E_CompilerRTTIFixes(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/comprettie2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"regexp"
	"strings"
)

type box struct {
	label string
	n     int
}

func testSliceOfArrays() string {
	rows := [][2]uint16{{10, 20}, {30, 40}, {50, 60}}
	sum := 0
	for i := range rows {
		sum += int(rows[i][0]) + int(rows[i][1])
	}
	var a int
	var b string
	n, err := fmt.Sscanf("99 hello", "%d %s", &a, &b)
	var c int
	n2, err2 := fmt.Sscan("42", &c)
	return fmt.Sprintf("soa=%d/%d:%v:%d:%s/%d:%v:%d", sum, n, err, a, b, n2, err2, c)
}

func testClearAndRegexp() string {
	nums := []uint32{1, 2, 3, 4}
	clear(nums)
	strs := []string{"alpha", "beta", "gamma"}
	clear(strs)
	boxes := []box{{"x", 7}, {"y", 9}}
	clear(boxes)
	matches := regexp.MustCompile("a+").FindAllString("a aa aaa", -1)
	return fmt.Sprintf("clr=%v|%q|%v|%s", nums, strs, boxes, strings.Join(matches, ","))
}

func testMapsGrowAndHash() string {
	mi := make(map[int]int)
	ms := make(map[int]string)
	mu := make(map[uint32]int)
	mp := make(map[*int]int)
	ptrs := make([]*int, 32)
	for i := range 100 {
		mi[i] = i * 3
		ms[i] = fmt.Sprintf("v%d", i)
		mu[uint32(i)] = i * 5
		if i < len(ptrs) {
			v := i
			ptrs[i] = &v
			mp[ptrs[i]] = i + 1
		}
	}
	clone := maps.Clone(mi)
	maps.DeleteFunc(clone, func(k, _ int) bool { return k%2 == 1 })
	sumI, sumU, sumP := 0, 0, 0
	for i := range 100 {
		if mi[i] != i*3 || ms[i] != fmt.Sprintf("v%d", i) {
			panic("int/string map mismatch")
		}
		sumI += clone[i]
		sumU += mu[uint32(i)]
	}
	for i, p := range ptrs {
		if mp[p] != i+1 {
			panic("ptr map mismatch")
		}
		sumP += mp[p]
	}
	return fmt.Sprintf("maps=%d/%d/%d/%d", len(clone), sumI, sumU, sumP)
}

func testRTTIAndAnonStruct() string {
	cause := errors.New("boom-cause")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	gotCause := context.Cause(ctx)

	var buf bytes.Buffer
	type namedBuf struct{ *bytes.Buffer }
	anon := struct {
		io.Writer
		fmt.Stringer
	}{Writer: &buf, Stringer: namedBuf{&buf}}
	mw := io.MultiWriter(anon)
	_, err := io.WriteString(mw, "anon-mw")
	if err != nil {
		panic(err)
	}
	rt := reflect.TypeOf(&buf)
	m, ok := rt.MethodByName("WriteString")
	return fmt.Sprintf("rtti=%v|%s|%t:%s", gotCause, buf.String(), ok, m.Name)
}

func testMapRangeAcrossSuspend() string {
	m := make(map[int]*box)
	for i := 1; i <= 10; i++ {
		m[i] = &box{label: fmt.Sprintf("b%d", i), n: i}
	}
	ch := make(chan int, 1)
	done := make(chan int, 1)
	go func() {
		sum := 0
		for k, v := range m {
			delta := <-ch
			if v == nil || v.n != k {
				panic("corrupted map iter value")
			}
			sum += k + delta
		}
		done <- sum
	}()
	for range 10 {
		ch <- 10
	}
	return fmt.Sprintf("iter=%d", <-done)
}

func testRecoverableIfaceEqPanic() (res string) {
	defer func() {
		if r := recover(); r != nil {
			res = "eqpanic=recovered"
		}
	}()
	var a any = []int{1, 2}
	var b any = []int{1, 2}
	if a == b {
		return "eqpanic=equal"
	}
	return "eqpanic=unequal"
}

func main() {
	fmt.Println(testSliceOfArrays())
	fmt.Println(testClearAndRegexp())
	fmt.Println(testMapsGrowAndHash())
	fmt.Println(testRTTIAndAnonStruct())
	fmt.Println(testMapRangeAcrossSuspend())
	fmt.Println(testRecoverableIfaceEqPanic())
}
`)

	want := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "comprettie2e")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	got := runNativeBinaryRaw(t, res.OutputPath)
	if !bytes.Equal(got, want) {
		t.Fatalf("default GC output mismatch:\ngot:\n%s\nwant:\n%s", string(got), string(want))
	}

	cmd := exec.Command(res.OutputPath)
	cmd.Env = append(cmd.Environ(), "GOGC=0")
	gotGC0, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("GOGC=0 run failed: %v\noutput:\n%s", err, string(gotGC0))
	}
	if !bytes.Equal(gotGC0, want) {
		t.Fatalf("GOGC=0 output mismatch:\ngot:\n%s\nwant:\n%s", string(gotGC0), string(want))
	}
}
