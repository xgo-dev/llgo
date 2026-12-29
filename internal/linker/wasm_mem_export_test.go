package linker

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func buildTestWasmWithExports(exports []struct {
	name string
	kind byte
	idx  uint64
}) []byte {
	var payload []byte
	payload = binary.AppendUvarint(payload, uint64(len(exports)))
	for _, ex := range exports {
		payload = binary.AppendUvarint(payload, uint64(len(ex.name)))
		payload = append(payload, ex.name...)
		payload = append(payload, ex.kind)
		payload = binary.AppendUvarint(payload, ex.idx)
	}
	var out []byte
	out = append(out, wasmBinaryHeader...)
	// Memory section (id=5): 1 memory with min=1 page
	out = append(out, 5, 3, 1, 0, 1)
	// Export section (id=7)
	out = append(out, 7)
	out = binary.AppendUvarint(out, uint64(len(payload)))
	out = append(out, payload...)
	return out
}

func parseWasmExports(t *testing.T, raw []byte) map[string]struct {
	kind byte
	idx  uint64
} {
	t.Helper()
	if !bytes.HasPrefix(raw, wasmBinaryHeader) {
		t.Fatalf("missing wasm header")
	}
	pos := len(wasmBinaryHeader)
	got := make(map[string]struct {
		kind byte
		idx  uint64
	})
	for pos < len(raw) {
		secID := raw[pos]
		pos++
		secLen, n := binary.Uvarint(raw[pos:])
		if n <= 0 {
			t.Fatalf("bad section length")
		}
		pos += n
		payload := raw[pos : pos+int(secLen)]
		pos += int(secLen)
		if secID != 7 {
			continue
		}
		count, cn := binary.Uvarint(payload)
		if cn <= 0 {
			t.Fatalf("bad export count")
		}
		off := cn
		for range count {
			nLen, nn := binary.Uvarint(payload[off:])
			off += nn
			name := string(payload[off : off+int(nLen)])
			off += int(nLen)
			kind := payload[off]
			off++
			idx, in := binary.Uvarint(payload[off:])
			off += in
			got[name] = struct {
				kind byte
				idx  uint64
			}{kind: kind, idx: idx}
		}
	}
	return got
}

func TestEnsureWasmMemExport(t *testing.T) {
	raw := buildTestWasmWithExports([]struct {
		name string
		kind byte
		idx  uint64
	}{
		{name: "memory", kind: 0x02, idx: 0},
		{name: "run", kind: 0x00, idx: 0},
	})

	patched, changed, err := ensureWasmMemExport(raw)
	if err != nil {
		t.Fatalf("ensureWasmMemExport: %v", err)
	}
	if !changed {
		t.Fatalf("expected ensureWasmMemExport to add mem alias")
	}
	exports := parseWasmExports(t, patched)
	for _, name := range []string{"memory", "mem"} {
		ex, ok := exports[name]
		if !ok || ex.kind != 0x02 || ex.idx != 0 {
			t.Fatalf("export %q = %+v (ok=%v), want memory[0]", name, ex, ok)
		}
	}
	if _, ok := exports["run"]; !ok {
		t.Fatalf("missing preserved export 'run'")
	}

	// Second pass must be a no-op (idempotent).
	patched2, changed2, err := ensureWasmMemExport(patched)
	if err != nil {
		t.Fatalf("second ensureWasmMemExport: %v", err)
	}
	if changed2 || !bytes.Equal(patched2, patched) {
		t.Fatalf("expected idempotent second call, changed=%v", changed2)
	}
}
