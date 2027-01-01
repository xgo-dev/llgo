package compiler

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestFramedStreamSpillRoundTripAndVerification(t *testing.T) {
	origThreshold := streamSpillThreshold
	streamSpillThreshold = 64 << 10
	defer func() { streamSpillThreshold = origThreshold }()

	large := bytes.Repeat([]byte("llgo-stream-frame-payload-0123456789"), (int(streamSpillThreshold)/36)+64)
	if uint64(len(large)) <= streamSpillThreshold {
		t.Fatalf("test payload len=%d must exceed streamSpillThreshold=%d", len(large), streamSpillThreshold)
	}

	t.Run("gob_struct_spill", func(t *testing.T) {
		var wire bytes.Buffer
		in := &lowerReply{CGU: large}
		if err := send(&wire, "lower.result", in); err != nil {
			t.Fatalf("send large gob: %v", err)
		}
		msg, err := receive(&wire)
		if err != nil {
			t.Fatalf("receive large gob: %v", err)
		}
		if msg.Kind != "lower.result" {
			t.Fatalf("Kind = %q, want lower.result", msg.Kind)
		}
		if msg.file == nil {
			t.Fatal("expected oversized frame to spill to temp file")
		}
		spillPath := msg.path
		var out lowerReply
		if err := msg.decode(&out); err != nil {
			msg.close()
			t.Fatalf("decode large gob: %v", err)
		}
		msg.close()
		if !bytes.Equal(out.CGU, large) {
			t.Fatal("decoded payload mismatch")
		}
		if _, err := os.Stat(spillPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("spill temp file %q was not removed after close: %v", spillPath, err)
		}
	})

	t.Run("raw_bytes_spill", func(t *testing.T) {
		var wire bytes.Buffer
		if err := send(&wire, "body.result", large); err != nil {
			t.Fatalf("send large raw: %v", err)
		}
		msg, err := receive(&wire)
		if err != nil {
			t.Fatalf("receive large raw: %v", err)
		}
		if msg.file == nil {
			t.Fatal("expected oversized raw frame to spill to temp file")
		}
		spillPath := msg.path
		var got []byte
		if err := msg.decode(&got); err != nil {
			msg.close()
			t.Fatalf("decode large raw: %v", err)
		}
		msg.close()
		if !bytes.Equal(got, large) {
			t.Fatal("decoded raw payload mismatch")
		}
		if _, err := os.Stat(spillPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("spill temp file %q was not removed after raw close: %v", spillPath, err)
		}
	})

	t.Run("corrupt_oversized_checksum", func(t *testing.T) {
		var wire bytes.Buffer
		if err := send(&wire, "body.result", large); err != nil {
			t.Fatalf("send: %v", err)
		}
		raw := wire.Bytes()
		raw[len(raw)-1] ^= 0xff
		if _, err := receive(bytes.NewReader(raw)); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("expected checksum mismatch on corrupt oversized frame, got %v", err)
		}
	})

	t.Run("truncated_oversized_frame", func(t *testing.T) {
		var hdr bytes.Buffer
		h := frameHeader{Version: protocolVersion, Size: uint64(streamSpillThreshold + 4096)}
		copy(h.Kind[:], "lower")
		if err := binary.Write(&hdr, binary.LittleEndian, &h); err != nil {
			t.Fatal(err)
		}
		hdr.Write(make([]byte, 128))
		if _, err := receive(&hdr); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected ErrUnexpectedEOF on truncated oversized frame, got %v", err)
		}
	})
}

func TestRespondExportRejectsUnlistedPath(t *testing.T) {
	var called int
	req := &CompileRequest{}
	req.SetDepExportLookup([]string{"allowed"}, func(path string) ([]byte, bool) {
		called++
		return []byte("blob:" + path), true
	})
	for _, bad := range []any{"secret", 42} {
		var wire, reply bytes.Buffer
		if err := send(&wire, "export", bad); err != nil {
			t.Fatal(err)
		}
		msg, err := receive(&wire)
		if err != nil {
			t.Fatal(err)
		}
		if err := req.respondExport(msg, &reply); err == nil || reply.Len() != 0 {
			t.Fatalf("accepted unlisted export %v: %v", bad, err)
		}
	}
	if called != 0 {
		t.Fatalf("lookup invoked %d times for rejected export requests", called)
	}
}

func TestEncodedImportBoundedAndClearable(t *testing.T) {
	// Small package caches & shares EncodedImport, and ClearEncodedImport drops it.
	small := goir.NewPackage("example.com/small", 8, 8)
	small.Freeze()
	a, err := small.EncodedImport()
	if err != nil || len(a) == 0 {
		t.Fatalf("small EncodedImport(1): len=%d err=%v", len(a), err)
	}
	b, err := small.EncodedImport()
	if err != nil || &a[0] != &b[0] {
		t.Fatalf("expected small EncodedImport to share cached slice")
	}
	small.ClearEncodedImport()
	c, err := small.EncodedImport()
	if err != nil || !bytes.Equal(a, c) || &a[0] == &c[0] {
		t.Fatalf("expected ClearEncodedImport to drop cached slice and re-encode cleanly")
	}

	// Oversized package (>256 KiB) encodes on demand without pinning importBytes.
	big := goir.NewPackage("example.com/big", 8, 8)
	blob := goir.EmbedBlob{Sym: "big.data", Name: "blob.bin"}
	blob.SetData(bytes.Repeat([]byte("A"), 300<<10))
	big.AddEmbed(blob)
	big.Freeze()
	x, err := big.EncodedImport()
	if err != nil || len(x) <= 256<<10 {
		t.Fatalf("big EncodedImport(1): len=%d err=%v", len(x), err)
	}
	y, err := big.EncodedImport()
	if err != nil || !bytes.Equal(x, y) {
		t.Fatalf("big EncodedImport(2): err=%v", err)
	}
	if &x[0] == &y[0] {
		t.Fatal("oversized package permanently cached importBytes")
	}
}

func TestBodyLookupClearDropsLoadedPackages(t *testing.T) {
	p := goir.NewPackage("dep", 8, 8)
	p.Freeze()
	lookup := bodyLookup{
		source: &BodySource{
			Paths: []string{"dep"},
			Load:  func(string) (*goir.Package, error) { return p, nil },
		},
	}
	_, _ = lookup.read("dep.F")
	if len(lookup.loaded) != 1 {
		t.Fatalf("expected 1 loaded package before clear, got %d", len(lookup.loaded))
	}
	lookup.clear()
	if lookup.loaded != nil || lookup.source != nil {
		t.Fatalf("bodyLookup.clear failed to release loaded map/source")
	}
}

func TestFactsEncodingSharedFileAndChecksum(t *testing.T) {
	req, _ := codegenFixture(t)
	req.FactsEncoding = NewFactsEncoding(req.Facts)
	defer req.FactsEncoding.Close()

	in, err := lowerPayload(req)
	if err != nil {
		t.Fatalf("lowerPayload: %v", err)
	}
	if in.FactsPath == "" || len(in.Facts) != 0 {
		t.Fatalf("expected shared FactsPath with empty inline Facts, got path=%q inline=%d", in.FactsPath, len(in.Facts))
	}
	path := in.FactsPath

	// Second call reuses the exact same file path without creating another file.
	in2, err := lowerPayload(req)
	if err != nil {
		t.Fatalf("lowerPayload(2): %v", err)
	}
	if in2.FactsPath != path || in2.FactsDigest != in.FactsDigest {
		t.Fatalf("second lowerPayload did not reuse shared facts file")
	}

	// Validating and reconstructing request from FactsPath succeeds.
	restored, err := in.request(nil)
	if err != nil || restored.Facts == nil {
		t.Fatalf("in.request from FactsPath failed: %v", err)
	}

	// Corrupt digest must be rejected cleanly.
	bad := *in
	bad.FactsDigest[0] ^= 0xff
	if _, err := bad.request(nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch on corrupt FactsDigest, got %v", err)
	}

	// Close deletes the owned temporary file cleanly.
	if err := req.FactsEncoding.Close(); err != nil {
		t.Fatalf("FactsEncoding.Close: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shared facts temp file %q was not removed on Close: %v", path, err)
	}
}

func TestExecCompilePackageDirectExportFilesAndFallback(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	local := new(Local)
	var depSrc strings.Builder
	depSrc.WriteString("package dep\nconst X = 40\n")
	for i := range 80 {
		depSrc.WriteString("func Helper")
		depSrc.WriteByte(byte('A' + i/26))
		depSrc.WriteByte(byte('a' + i%26))
		depSrc.WriteString("(a, b int) int { return a + b }\n")
	}
	depOut, err := local.CompilePackage(t.Context(), &CompileRequest{
		PkgPath: "dep", Target: spec, ExportOnly: true,
		Files: []SourceFile{{Name: "dep.go", Data: []byte(depSrc.String())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fbOut, err := local.CompilePackage(t.Context(), &CompileRequest{
		PkgPath: "fb", Target: spec, ExportOnly: true,
		Files: []SourceFile{{Name: "fb.go", Data: []byte("package fb\nconst Y = 2\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write dep export data with a non-zero header offset (matching L1 cache format).
	l1Path := t.TempDir() + "/dep.l1"
	const headerOff = 16
	diskBlob := append(bytes.Repeat([]byte{'H'}, headerOff), depOut.ExportData...)
	if err := os.WriteFile(l1Path, diskBlob, 0o600); err != nil {
		t.Fatal(err)
	}

	req := &CompileRequest{
		PkgPath: "p", Target: spec,
		Files: []SourceFile{{Name: "p.go", Data: []byte("package p\nimport (\"dep\"; \"fb\")\nfunc V() int { return dep.X + fb.Y }\n")}},
	}
	var rpcReads []string
	req.SetDepExportLookup([]string{"dep", "fb", "unused"}, func(path string) ([]byte, bool) {
		rpcReads = append(rpcReads, path)
		if path == "dep" {
			return depOut.ExportData, true
		}
		if path == "fb" {
			return fbOut.ExportData, true
		}
		return nil, false
	})

	child := subprocess(t)
	var rpcStats ExecStats
	if _, err := child.CompilePackage(WithExecStats(t.Context(), &rpcStats), req); err != nil {
		t.Fatalf("Exec.CompilePackage (RPC baseline): %v", err)
	}
	rpcReads = nil

	req.SetDepExportFileLookup(func(path string) (ExportFileRef, bool) {
		if path == "dep" {
			return ExportFileRef{Path: l1Path, Offset: headerOff}, true
		}
		if path == "fb" {
			// Simulate a stale/missing file path to verify transparent RPC fallback.
			return ExportFileRef{Path: l1Path + ".missing", Offset: 0}, true
		}
		return ExportFileRef{}, false
	})

	var fileStats ExecStats
	got, err := child.CompilePackage(WithExecStats(t.Context(), &fileStats), req)
	if err != nil {
		t.Fatalf("Exec.CompilePackage: %v", err)
	}
	if got.Package == nil || !got.Package.Func("p.V").IsDefined() {
		t.Fatalf("missing compiled function p.V")
	}
	// dep was read directly from disk (no RPC), fb fell back to RPC, unused was never fetched.
	if len(rpcReads) != 1 || rpcReads[0] != "fb" {
		t.Fatalf("expected only fallback RPC for [fb], got %v", rpcReads)
	}
	if fileStats.BytesSent.Load() >= rpcStats.BytesSent.Load()-int64(len(depOut.ExportData))/2 {
		t.Fatalf("direct export file did not save pipe bytes: fileSent=%d rpcSent=%d depLen=%d",
			fileStats.BytesSent.Load(), rpcStats.BytesSent.Load(), len(depOut.ExportData))
	}
}
