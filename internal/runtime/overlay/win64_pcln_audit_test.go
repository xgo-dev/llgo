package overlay_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

// TestWindowsAMD64ShardedRuntimePreservesPanicPCLNScanAtO2 guards against the
// Windows amd64 COFF -O2 regression where runtime.ehPCLNFindEntryNoAlloc,
// runtime.rtPCLNStart, and runtime.rtPCLNEnd land in the same runtime shard
// and LLVM IPSCCP deletes the entire [rtPCLNStart(), rtPCLNEnd()) linear scan
// loop (causing child-goroutine panics with uninitialized rtPCLNTablePtr to
// print "unknown() ???:0 +0x48").
func TestWindowsAMD64ShardedRuntimePreservesPanicPCLNScanAtO2(t *testing.T) {
	t.Parallel()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available; skipping Windows amd64 sharded PCLN scan audit")
	}

	spec := resolveSpec(t, "windows", "amd64")
	configs := []struct {
		name string
		cfg  runtimePipelineConfig
	}{
		{name: "freestanding", cfg: freestandingClosedO2Config()},
		{name: "full", cfg: fullClosedO2Config()},
	}

	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			art := getSharedRuntimePipeline(t, spec, tc.cfg)
			shards, err := lir.ShardCGU(art.cgu, lir.ShardOptions{
				TargetShardWeight: 4096,
				SoloFuncWeight:    16384,
				MinFuncsToShard:   16,
				MaxShards:         8,
				FixedBuckets:      8,
			})
			if err != nil {
				t.Fatalf("ShardCGU: %v", err)
			}

			var targetShard *lir.CGU
			for _, sc := range shards {
				fn := sc.Func("runtime.ehPCLNFindEntryNoAlloc")
				if fn != nil && fn.NumBlocks() > 0 {
					targetShard = sc
					break
				}
			}
			if targetShard == nil {
				t.Fatal("runtime.ehPCLNFindEntryNoAlloc definition not found in any runtime shard")
			}

			ir, err := llvm.EmitIR(targetShard, backend.Options{
				Target:   spec,
				OptLevel: backend.OptO2,
				PCLNMode: backend.PCLNEmbedded,
			})
			if err != nil {
				t.Fatalf("EmitIR(%s): %v", targetShard.ID, err)
			}

			tmpDir := t.TempDir()
			llPath := filepath.Join(tmpDir, "shard.ll")
			asmPath := filepath.Join(tmpDir, "shard.s")
			if err := os.WriteFile(llPath, []byte(ir), 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(be.ClangPath(), "-x", "ir", "-S", "-O2", "--target=x86_64-pc-windows-msvc", llPath, "-o", asmPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				if strings.Contains(string(out), "No available targets") {
					t.Skipf("clang lacks x86_64-pc-windows-msvc target: %s", string(out))
				}
				t.Fatalf("clang -S -O2 win64 failed on %s: %v\n%s", targetShard.ID, err, string(out))
			}

			asmBytes, err := os.ReadFile(asmPath)
			if err != nil {
				t.Fatal(err)
			}
			asmText := string(asmBytes)
			fnMarker := "\"runtime.ehPCLNFindEntryNoAlloc\":"
			start := strings.Index(asmText, fnMarker)
			if start < 0 {
				fnMarker = "runtime.ehPCLNFindEntryNoAlloc:"
				start = strings.Index(asmText, fnMarker)
			}
			if start < 0 {
				t.Fatalf("missing runtime.ehPCLNFindEntryNoAlloc symbol in compiled %s asm", targetShard.ID)
			}
			body := asmText[start:]
			if end := strings.Index(body, ".seh_endproc"); end > 0 {
				body = body[:end]
			}
			for _, want := range []string{"runtime.rtPCLNStart", "runtime.rtPCLNEnd"} {
				if !strings.Contains(body, want) {
					t.Fatalf("%s (%s): compiled runtime.ehPCLNFindEntryNoAlloc lost %s at -O2:\n%s",
						tc.name, targetShard.ID, want, body)
				}
			}
		})
	}
}
