package dag

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/packages"
)

func TestCodegenMemoryHelpers(t *testing.T) {
	t.Run("ReleasePkg", func(t *testing.T) {
		var nilEntry *l2Entry
		nilEntry.releasePkg() // Must be a safe no-op.

		p := goir.NewPackage("main", 8, 8)
		e := &l2Entry{pkgPath: "main", pkg: p, exportPkg: p}
		e.releasePkg()
		if e.pkgSnapshot() != nil || e.exportPkg != nil {
			t.Fatalf("releasePkg failed to clear pkg/exportPkg")
		}
	})

	t.Run("EntrySourceBytes", func(t *testing.T) {
		if got := entrySourceBytes(nil, nil); got != 0 {
			t.Fatalf("nil node entrySourceBytes = %d, want 0", got)
		}
		dir := t.TempDir()
		diskFile := filepath.Join(dir, "disk.go")
		if err := os.WriteFile(diskFile, []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ovFile := filepath.Join(dir, "ov.go")
		node := &packages.GraphNode{
			Dir:     dir,
			GoFiles: []string{diskFile, ovFile},
		}
		overlay := map[string][]byte{ovFile: []byte("package main\nfunc main() {}\n")}
		want := int64(len("package main\n") + len(overlay[ovFile]))
		if got := entrySourceBytes(node, overlay); got != want {
			t.Fatalf("entrySourceBytes = %d, want %d", got, want)
		}
	})

	t.Run("MaybeReclaimGiantPkgMemory", func(t *testing.T) {
		maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold - 1)
		maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold)
	})

	t.Run("CodegenTaskParallelCapForLimit", func(t *testing.T) {
		normal := []weightedCodegenTask{{weight: 4096}, {weight: 8192}}
		heavy := []weightedCodegenTask{{weight: heavyShardWeightThreshold}, {weight: heavyShardWeightThreshold * 2}}
		single := []weightedCodegenTask{{weight: heavyShardWeightThreshold * 4}}

		if got := codegenTaskParallelCapForLimit(16, single, 1<<30); got != 16 {
			t.Fatalf("single task cap = %d, want 16", got)
		}
		if got := codegenTaskParallelCapForLimit(16, normal, 1<<30); got != 16 {
			t.Fatalf("normal shards cap = %d, want 16", got)
		}
		if got := codegenTaskParallelCapForLimit(16, heavy, math.MaxInt64); got != heavyShardMaxParallel {
			t.Fatalf("heavy shards unlimited cap = %d, want %d", got, heavyShardMaxParallel)
		}
		if got := codegenTaskParallelCapForLimit(16, heavy, 2<<30); got != 2 {
			t.Fatalf("heavy shards 2GiB cap = %d, want 2", got)
		}
		if got := codegenTaskParallelCapForLimit(16, heavy, 1<<30); got != 1 {
			t.Fatalf("heavy shards 1GiB cap = %d, want 1", got)
		}
		if got := codegenTaskParallelCapForLimit(1, heavy, 4<<30); got != 1 {
			t.Fatalf("heavy shards workerCap=1 = %d, want 1", got)
		}
	})
}
