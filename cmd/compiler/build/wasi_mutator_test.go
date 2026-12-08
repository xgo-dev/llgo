package build

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestSingleWASIMutatorProof(t *testing.T) {
	const preview1 = "wasi_snapshot_preview1"
	t.Run("missing artifact", func(t *testing.T) {
		if wasiMutatorRejection(filepath.Join(t.TempDir(), "missing.wasm")) == "" {
			t.Fatal("accepted a missing link artifact")
		}
	})
	t.Run("missing linear memory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.wasm")
		if err := os.WriteFile(path, []byte("\x00asm\x01\x00\x00\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
		if reason := wasiMutatorRejection(path); reason != "expected one Wasm memory" {
			t.Fatalf("unexpected rejection for a module without linear memory: %q", reason)
		}
	})
	for _, tc := range []struct {
		name, module, importName, memoryExport, funcExport string
		memoryFlags                                        byte
		want                                               bool
	}{
		{"closed", preview1, "fd_write", "memory", "_start", 3, true},
		{"threads", "wasi", "thread-spawn", "memory", "_start", 3, false},
		{"thread extension", preview1, "thread-spawn", "memory", "_start", 3, false},
		{"opaque import", "env", "callback", "memory", "_start", 3, false},
		{"opaque export", preview1, "fd_write", "memory", "callback", 3, false},
		{"unshared", preview1, "fd_write", "memory", "_start", 1, false},
		{"memory64", preview1, "fd_write", "memory", "_start", 7, false},
		{"allocator without start", preview1, "fd_write", "memory", "malloc", 3, false},
		{"memory export is a function", preview1, "fd_write", "heap", "memory", 3, false},
		{"start export is memory", preview1, "fd_write", "_start", "free", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			module := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
			section := func(id byte, payload []byte) {
				module = append(module, id)
				module = binary.AppendUvarint(module, uint64(len(payload)))
				module = append(module, payload...)
			}
			name := func(bytes []byte, id string) []byte {
				bytes = binary.AppendUvarint(bytes, uint64(len(id)))
				return append(bytes, id...)
			}
			section(1, []byte{1, 0x60, 0, 0})
			imports := name(name([]byte{2}, "env"), "memory")
			imports = append(imports, 2, tc.memoryFlags, 1, 8)
			imports = name(name(imports, tc.module), tc.importName)
			section(2, append(imports, 0, 0))
			section(3, []byte{1, 0})
			exports := append(name([]byte{2}, tc.funcExport), 0, 1)
			exports = append(name(exports, tc.memoryExport), 2, 0)
			section(7, exports)
			section(10, []byte{1, 2, 0, 0x0b})
			path := filepath.Join(t.TempDir(), "app.wasm")
			if err := os.WriteFile(path, module, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := wasiMutatorRejection(path) == ""; got != tc.want {
				t.Fatalf("single mutator proven = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWASIMutatorProbeCannotStage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if _, _, err := probeWASIMutatorLink(&context{}, &mainLinkPlan{}, dir, false); !os.IsNotExist(err) {
		t.Fatalf("probe staging error = %v, want a missing directory error", err)
	}
}

func TestWASISizeAllocatorProbeRetry(t *testing.T) {
	for _, test := range []struct {
		diag string
		want bool
	}{
		{"wasm-ld: error: duplicate symbol: malloc\n>>> defined in /tmp/probe/emmalloc.o", true},
		{"wasm-ld: error: cannot open /tmp/probe/emmalloc.o", true},
		{"wasm-ld: error: undefined symbol: userFunction\nclang command: /tmp/probe/emmalloc.o", false},
	} {
		if got := wasiSizeAllocatorLinkFailure(test.diag); got != test.want {
			t.Errorf("retry for %q = %t, want %t", test.diag, got, test.want)
		}
	}
}
