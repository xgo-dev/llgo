package dag

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/target"
)

func TestCacheKeysIncludeCompilerBinaryDigest(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cfg := build.Config{OptLevel: build.OptO0, Mode: build.ModeExe}
	src := sha256.Sum256([]byte("src"))
	dep := sha256.Sum256([]byte("dep"))

	orig := compilerDigestFunc
	t.Cleanup(func() { compilerDigestFunc = orig })

	dA := sha256.Sum256([]byte("compiler-binary-A"))
	dB := sha256.Sum256([]byte("compiler-binary-B"))

	compilerDigestFunc = func() [32]byte { return dA }
	diskA := deriveDiskKey("llgo-disk-l1-v3", src)
	s12A := computeStage12Key("llgo-l2-v3", src, [][32]byte{dep})
	planA := computePlanConfigSalt(spec, build.ModeExe)
	cgA := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless)

	// Same compiler binary digest must produce identical keys.
	if got := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless); got != cgA {
		t.Fatalf("same compiler digest produced non-deterministic codegen key: %x != %x", got, cgA)
	}

	compilerDigestFunc = func() [32]byte { return dB }
	diskB := deriveDiskKey("llgo-disk-l1-v3", src)
	s12B := computeStage12Key("llgo-l2-v3", src, [][32]byte{dep})
	planB := computePlanConfigSalt(spec, build.ModeExe)
	cgB := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless)

	if diskA == diskB {
		t.Fatal("deriveDiskKey must invalidate when compiler binary digest changes")
	}
	if s12A == s12B {
		t.Fatal("computeStage12Key must invalidate when compiler binary digest changes")
	}
	if planA == planB {
		t.Fatal("computePlanConfigSalt must invalidate when compiler binary digest changes")
	}
	if cgA == cgB {
		t.Fatal("computeCodegenConfigDigest must invalidate when compiler binary digest changes")
	}

	// Verify the default process digest is non-zero and stable across calls.
	compilerDigestFunc = orig
	p1 := compilerDigestFunc()
	p2 := compilerDigestFunc()
	if p1 == ([32]byte{}) {
		t.Fatal("processCompilerDigest returned zero digest")
	}
	if p1 != p2 {
		t.Fatalf("processCompilerDigest not stable: %x != %x", p1, p2)
	}
}

func TestCodegenDigestUsesResolvedDStack(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{OptLevel: build.OptO2}
	t.Setenv("LLGO_NO_DSTACK", "")
	enabled := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless)
	disabled := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeNone)
	t.Setenv("LLGO_NO_DSTACK", "1")
	if enabled == computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless) {
		t.Fatal("DStack change reused the stackless object key")
	}
	if disabled != computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeNone) {
		t.Fatal("DStack setting invalidated a mode that cannot use it")
	}
}
