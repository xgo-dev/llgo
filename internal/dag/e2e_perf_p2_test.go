package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_PerfP2_DecolorDevirtStackMapAndSHA256 exercises all PR 2 subsystems
// end-to-end on the host target and compares output byte-for-byte against Go:
//   - I2I devirtualization soundness via compress/gzip -> flate.NewReader(bytes.NewReader)
//   - Cross-package pointer-receiver interface dispatch (io.Writer -> *sinkWriter)
//   - Non-escaping small local maps (FlagStackMap) holding heap pointers under GOGC=0
//   - Signature-partitioned indirect calls alongside a suspending goroutine closure
//   - crypto/sha256 (exercising Darwin arm64 hardware SHA2 via internal/cpu init)
func TestE2E_PerfP2_DecolorDevirtStackMapAndSHA256(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/p2e2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
)

type sinkWriter struct {
	n int
}

func (s *sinkWriter) Write(p []byte) (int, error) {
	s.n += len(p)
	return len(p), nil
}

func applyOp(a, b int, op func(int, int) int) int {
	return op(a, b)
}

func useStackMap(round int) int {
	m := make(map[string]*string, 4)
	v1 := fmt.Sprintf("alpha-%d", round)
	v2 := fmt.Sprintf("beta-%d", round)
	m["a"] = &v1
	m["b"] = &v2
	// Trigger allocations while stack map header holds heap pointers.
	junk := make([]byte, 1024)
	junk[0] = byte(round)
	return len(*m["a"]) + len(*m["b"]) + int(junk[0]&1)
}

func main() {
	// 1. compress/gzip round-trip (I2I flate.Reader assertion on *bytes.Reader).
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	orig := "llgo-newgen-p2-" + string(bytes.Repeat([]byte("xyz"), 128))
	if _, err := gw.Write([]byte(orig)); err != nil {
		panic(err)
	}
	if err := gw.Close(); err != nil {
		panic(err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		panic(err)
	}
	got, err := io.ReadAll(gr)
	if err != nil {
		panic(err)
	}
	if string(got) != orig {
		panic("gzip mismatch")
	}

	// 2. Cross-package pointer-receiver io.Writer dispatch.
	sw := &sinkWriter{}
	var w io.Writer = sw
	if _, err := io.WriteString(w, "hello-devirt"); err != nil {
		panic(err)
	}

	// 3. Signature-partitioned indirect call + suspending goroutine closure.
	ch := make(chan int, 1)
	go func() {
		ch <- applyOp(19, 23, func(x, y int) int { return x + y })
	}()
	sum := <-ch

	// 4. Stack-allocated small map under GC pressure.
	smTotal := 0
	for i := range 20 {
		smTotal += useStackMap(i)
	}

	// 5. crypto/sha256 digest.
	h := sha256.Sum256(got)
	fmt.Printf("gzip=%d sink=%d sum=%d sm=%d sha=%x\n", len(got), sw.n, sum, smTotal, h[:8])
}
`)

	want := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "p2e2e")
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

	cmd := exec.Command(res.OutputPath)
	cmd.Env = append(os.Environ(), "GOGC=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary under GOGC=0 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), want) {
		t.Fatalf("output mismatch vs stock Go:\ngot:  %q\nwant: %q", stdout.String(), string(want))
	}
}
