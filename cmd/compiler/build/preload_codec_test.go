// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPreloadExecutableReceiptBinaryCodec(t *testing.T) {
	want := preloadExecutableReceipt{
		Version:           preloadExecutableReceiptVersion,
		InvocationKey:     "inv-key-123",
		Action:            "act-hash-456",
		OutputPath:        "/tmp/out/app",
		ExcludeOutputPath: "/tmp/out/app",
		OutputHash:        "deadbeef",
		OutputMode:        0o755,
		DriverJob:         "job-789",
		Args:              []string{"-o", "/tmp/out/app", "/tmp/a.o"},
		LinkFiles:         []preloadFileHash{{Path: "/tmp/a.o", Hash: "h1"}},
		LinkMissing:       []string{"/tmp/missing.a"},
		ExternLinks:       []preloadExternLink{{Spec: "pkg-config foo", Args: []string{"-lfoo"}}},
		LocalFiles:        []preloadFileHash{{Path: "/proj/main.go", Hash: "h2"}},
		ExternalFiles:     []preloadFileHash{{Path: "/goroot/src/fmt/print.go", Hash: "h3"}},
		LocalTestFiles:    []cachedTestFileMeta{{Path: "/proj/main_test.go", ContentHash: "th1", Matched: true, HeaderSig: "ts1"}},
		ExternalTestFiles: []cachedTestFileMeta{{Path: "/goroot/src/fmt/fmt_test.go", ContentHash: "th2", Matched: false}},
		LocalDirs:         []depfileDirStat{{Path: "/proj", Exists: true, Hash: "dh1"}},
		ExternalDirs:      []depfileDirStat{{Path: "/goroot/src/fmt", Exists: true, Hash: "dh2"}},
		WatchedMiss:       []string{"/proj/go.sum"},
	}
	raw := marshalPreloadExecutableReceipt(&want)

	ver, invKey, outPath, ok := peekPreloadExecutableHeader(raw)
	if !ok || ver != want.Version || invKey != want.InvocationKey || outPath != want.OutputPath {
		t.Fatalf("peekPreloadExecutableHeader = (%d, %q, %q, %v), want (%d, %q, %q, true)",
			ver, invKey, outPath, ok, want.Version, want.InvocationKey, want.OutputPath)
	}

	var got preloadExecutableReceipt
	if err := unmarshalPreloadExecutableReceipt(raw, &got); err != nil {
		t.Fatalf("unmarshalPreloadExecutableReceipt failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Truncated and trailing-garbage payloads must be rejected.
	for _, bad := range [][]byte{nil, []byte("short"), raw[:len(raw)-1], append(append([]byte(nil), raw...), 0)} {
		var dst preloadExecutableReceipt
		if err := unmarshalPreloadExecutableReceipt(bad, &dst); err == nil {
			t.Fatalf("expected error for malformed payload of len %d", len(bad))
		}
	}
	if _, _, _, ok := peekPreloadExecutableHeader([]byte("BADMAGIC")); ok {
		t.Fatal("expected bad magic peek to fail")
	}
}

func TestCachedPkgGraphBinaryCodec(t *testing.T) {
	want := cachedPkgGraph{
		Version:             preloadPkgGraphVersion,
		Key:                 "graph-key-1",
		GraphJSON:           []byte(`[{"id":"example.com/app"}]`),
		PatchImports:        []string{"runtime"},
		ExcludeOutputPath:   "/proj/app",
		LocalGoFiles:        []cachedGoFileMeta{{Path: "/proj/main.go", ContentHash: "c1", HeaderSig: "s1", Sensitive: false}},
		ExternalGoFiles:     []cachedGoFileMeta{{Path: "/goroot/src/fmt/print.go", ContentHash: "c2", HeaderSig: "s2", Sensitive: true}},
		LocalTestFiles:      []cachedTestFileMeta{{Path: "/proj/main_test.go", ContentHash: "th1", Matched: true, HeaderSig: "ts1"}},
		ExternalTestFiles:   []cachedTestFileMeta{{Path: "/goroot/src/fmt/fmt_test.go", ContentHash: "th2", Matched: false}},
		LocalStrictFiles:    []preloadFileHash{{Path: "/proj/go.mod", Hash: "m1"}},
		ExternalStrictFiles: []preloadFileHash{{Path: "/goroot/src/fmt/ignored.go", Hash: "m2"}},
		LocalDirs:           []depfileDirStat{{Path: "/proj", Exists: true, Hash: "d1"}},
		ExternalDirs:        []depfileDirStat{{Path: "/goroot/src/fmt", Exists: true, Hash: "d2"}},
		WatchedMiss:         []string{"/proj/vendor/modules.txt"},
	}
	raw := marshalCachedPkgGraph(&want)

	var got cachedPkgGraph
	if err := unmarshalCachedPkgGraph(raw, &got); err != nil {
		t.Fatalf("unmarshalCachedPkgGraph failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	for _, bad := range [][]byte{nil, []byte("BAD"), raw[:len(raw)-3], append(append([]byte(nil), raw...), 1)} {
		var dst cachedPkgGraph
		if err := unmarshalCachedPkgGraph(bad, &dst); err == nil {
			t.Fatalf("expected error for malformed graph payload of len %d", len(bad))
		}
	}
}

func TestPreloadLocalRootPartitionAndScanCache(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.go")
	if err := os.WriteFile(f, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isUnderLocalRoot(f, dir) {
		t.Fatalf("expected %s to be under %s", f, dir)
	}
	if isUnderLocalRoot(dir+"-sibling/a.go", dir) {
		t.Fatalf("expected sibling prefix not to match %s", dir)
	}

	sc := newPreloadScanCache()
	h1, err := sc.digestFile(f)
	if err != nil || h1 == "" {
		t.Fatalf("digestFile failed: %v", err)
	}
	h2, err := sc.digestFile(f)
	if err != nil || h2 != h1 {
		t.Fatalf("cached digestFile mismatch: %q vs %q (%v)", h2, h1, err)
	}

	sd := new(sourceDigests)
	if !sd.verifyOrRecord(f, h1) {
		t.Fatal("initial verifyOrRecord should succeed")
	}
	if !sd.verifyOrRecord(f, h1) {
		t.Fatal("matching verifyOrRecord should succeed")
	}
	if sd.mutated() {
		t.Fatal("unexpected mutated flag")
	}
	if sd.verifyOrRecord(f, "different-hash") {
		t.Fatal("mismatched verifyOrRecord should fail")
	}
	if !sd.mutated() {
		t.Fatal("expected mutated flag after mismatch")
	}
}
