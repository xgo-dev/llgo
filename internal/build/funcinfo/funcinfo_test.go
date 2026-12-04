/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package funcinfo

import (
	"fmt"
	"strconv"
	"testing"
	"unsafe"
)

func TestEncodePoolsStringsAndBuildsHash(t *testing.T) {
	table, err := Encode([]Record{
		{Symbol: "example.com/p.a", Name: "example.com/p.A", File: "/src/p/shared.go", Line: 10, Column: 1},
		{Symbol: "example.com/p.b", Name: "example.com/p.B", File: "shared.go", Line: 20, Column: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Records) != 2 {
		t.Fatalf("encoded records = %d, want 2", len(table.Records))
	}
	if table.Records[0].FileRoot == table.Records[1].FileRoot {
		t.Fatalf("distinct file roots should use distinct ids")
	}
	if got := table.File(table.Records[1]); got != "shared.go" {
		t.Fatalf("suffix file string = %q, want shared.go", got)
	}
	if len(table.Hash) == 0 || len(table.Hash)&(len(table.Hash)-1) != 0 {
		t.Fatalf("hash bucket count = %d, want power-of-two non-zero", len(table.Hash))
	}
	if idx, ok := table.LookupSymbol("example.com/p.a"); !ok || idx != 0 {
		t.Fatalf("lookup a = %d, %v; want 0, true", idx, ok)
	}
	if idx, ok := table.LookupSymbol("example.com/p.b"); !ok || idx != 1 {
		t.Fatalf("lookup b = %d, %v; want 1, true", idx, ok)
	}
	if _, ok := table.LookupSymbol("missing"); ok {
		t.Fatalf("lookup missing succeeded")
	}
}

func TestEncodeWithPCLines(t *testing.T) {
	table, err := EncodeWithPCLines(
		[]Record{
			{Symbol: "example.com/p.f", Name: "example.com/p.F", File: "/src/p/f.go", Line: 10, Column: 1},
			{Symbol: "example.com/p.g", Name: "example.com/p.G", File: "/src/p/g.go", Line: 20, Column: 1},
		},
		[]PCLineRecord{
			{ID: 3, Symbol: "missing", File: "missing.go", Line: 30},
			{ID: 2, Symbol: "example.com/p.g", File: "/src/p/call_g.go", Line: 22},
			{ID: 1, Symbol: "example.com/p.f", File: "/src/p/call_f.go", Line: 12},
			{ID: 0, Symbol: "example.com/p.f", File: "zero.go", Line: 1},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(table.PCLines) != 2 {
		t.Fatalf("encoded pclines = %d, want 2", len(table.PCLines))
	}
	if got := table.PCLines[0]; got.ID != 1 || got.Func != 1 || got.Line != 12 {
		t.Fatalf("first pcline = %+v, want id 1 func 1 line 12", got)
	}
	if got := table.PCLines[1]; got.ID != 2 || got.Func != 2 || got.Line != 22 {
		t.Fatalf("second pcline = %+v, want id 2 func 2 line 22", got)
	}
	if got := table.PCLineFile(table.PCLines[0]); got != "/src/p/call_f.go" {
		t.Fatalf("pcline file = %q, want /src/p/call_f.go", got)
	}
}

func TestAssignStringIDsSupportsUint32(t *testing.T) {
	const count = 1 << 16
	strings := make([]string, count)
	for i := range strings {
		strings[i] = "string" + strconv.Itoa(i)
	}
	ids, values, err := assignStringIDs(strings)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids[strings[len(strings)-1]]; got != count {
		t.Fatalf("last string id = %d, want %d", got, count)
	}
	if got := len(values); got != count+1 {
		t.Fatalf("string count = %d, want %d", got, count+1)
	}
}

func TestEncodedRecordSizes(t *testing.T) {
	if got := unsafe.Sizeof(EncodedRecord{}); got != EncodedRecordSize {
		t.Fatalf("encoded record size = %d, want %d", got, EncodedRecordSize)
	}
	if got := unsafe.Sizeof(EncodedPCLineRecord{}); got != EncodedPCLineRecordSize {
		t.Fatalf("encoded pcline record size = %d, want %d", got, EncodedPCLineRecordSize)
	}
}

func TestEncodeRoundTripsSingleRecord(t *testing.T) {
	table, err := Encode([]Record{{Symbol: "s", Name: "n", File: "f", Line: 1, Column: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(table.Records), 1; got != want {
		t.Fatalf("records = %d, want %d", got, want)
	}
	rec := table.Records[0]
	if got, want := table.Symbol(rec), "s"; got != want {
		t.Fatalf("symbol = %q, want %q", got, want)
	}
	if got, want := table.Name(rec), "n"; got != want {
		t.Fatalf("name = %q, want %q", got, want)
	}
	if got, want := table.File(rec), "f"; got != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
	if rec.Line != 1 {
		t.Fatalf("source line = %d, want 1", rec.Line)
	}
}

func TestEncodePacksWrapperFlagWithoutGrowingRecord(t *testing.T) {
	table, err := Encode([]Record{{Symbol: "s", Name: "n", File: "f", Line: 17, Flags: RecordFlagWrapper}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := table.Records[0].Line, uint32(17)|EncodedLineWrapper; got != want {
		t.Fatalf("encoded line = %#x, want %#x", got, want)
	}
	if _, err := Encode([]Record{{Symbol: "bad", Flags: 2}}); err == nil {
		t.Fatal("unsupported record flag was accepted")
	}
	if _, err := Encode([]Record{{Symbol: "bad-line", Line: EncodedLineWrapper}}); err == nil {
		t.Fatal("source line overlapping encoded flags was accepted")
	}
}

func TestEncodeHashHandlesCollisions(t *testing.T) {
	a, b := collisionPair(t)
	table, err := Encode([]Record{
		{Symbol: a, Name: a, File: "a.go"},
		{Symbol: b, Name: b, File: "b.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if idx, ok := table.LookupSymbol(a); !ok || idx != 0 {
		t.Fatalf("lookup collision a = %d, %v; want 0, true", idx, ok)
	}
	if idx, ok := table.LookupSymbol(b); !ok || idx != 1 {
		t.Fatalf("lookup collision b = %d, %v; want 1, true", idx, ok)
	}
}

func TestEncodeOmitsHashWhenRecordIndexesDoNotFitUint16(t *testing.T) {
	records := make([]Record, 1<<16)
	for i := range records {
		records[i] = Record{Symbol: "example.com/p.f", Name: "example.com/p.F"}
	}
	table, err := Encode(records)
	if err != nil {
		t.Fatal(err)
	}
	if table.Hash != nil {
		t.Fatalf("hash buckets = %d, want nil fallback for oversized table", len(table.Hash))
	}
	if len(table.Records) != len(records) {
		t.Fatalf("records = %d, want %d", len(table.Records), len(records))
	}
}

func TestEncodeSplitsPackageAndFilePrefixes(t *testing.T) {
	records := []Record{
		{Symbol: "example.com/long/shared/module/p.alpha", Name: "example.com/long/shared/module/p.Alpha", File: "/home/me/long/shared/module/p/alpha.go", Line: 10},
		{Symbol: "example.com/long/shared/module/p.beta", Name: "example.com/long/shared/module/p.Beta", File: "/home/me/long/shared/module/p/beta.go", Line: 20},
		{Symbol: "example.com/long/shared/module/q.gamma", Name: "example.com/long/shared/module/q.Gamma", File: "/home/me/long/shared/module/q/gamma.go", Line: 30},
	}
	table, err := Encode(records)
	if err != nil {
		t.Fatal(err)
	}
	for i, rec := range table.Records {
		if got := table.Symbol(rec); got != records[i].Symbol {
			t.Fatalf("record %d symbol = %q, want %q", i, got, records[i].Symbol)
		}
		if got := table.Name(rec); got != records[i].Name {
			t.Fatalf("record %d name = %q, want %q", i, got, records[i].Name)
		}
		if got := table.File(rec); got != records[i].File {
			t.Fatalf("record %d file = %q, want %q", i, got, records[i].File)
		}
	}
	if table.Records[0].SymbolPkg != table.Records[1].SymbolPkg {
		t.Fatalf("same package prefix got different ids: %d vs %d", table.Records[0].SymbolPkg, table.Records[1].SymbolPkg)
	}
	if table.Records[0].FileRoot != table.Records[1].FileRoot {
		t.Fatalf("same file root got different ids: %d vs %d", table.Records[0].FileRoot, table.Records[1].FileRoot)
	}
	if got := table.SizeBytes(); got >= legacySizeBytes(records) {
		t.Fatalf("compressed table size = %d, want below legacy %d", got, legacySizeBytes(records))
	}
}

func TestLookupPCUsesPageIndex(t *testing.T) {
	entries := []uint64{0x1000, 0x1010, 0x2800, 0x4000, 0x4010}
	index := BuildPCIndex(entries)
	tests := []struct {
		pc   uint64
		want int
	}{
		{0xfff, -1},
		{0x1000, 0},
		{0x100f, 0},
		{0x1010, 1},
		{0x27ff, 1},
		{0x2800, 2},
		{0x4018, 4},
	}
	for _, tt := range tests {
		if got := LookupPC(entries, index, tt.pc); got != tt.want {
			t.Fatalf("LookupPC(%#x) = %d, want %d", tt.pc, got, tt.want)
		}
	}
}

func BenchmarkLookupPCRandom(b *testing.B) {
	entries := make([]uint64, 8192)
	for i := range entries {
		entries[i] = 0x100000 + uint64(i)*37
	}
	index := BuildPCIndex(entries)
	var sum int
	for i := 0; i < b.N; i++ {
		pc := entries[(i*1103515245+12345)&(len(entries)-1)] + uint64(i&31)
		sum += LookupPC(entries, index, pc)
	}
	if sum == 0 {
		b.Fatal(sum)
	}
}

func collisionPair(t *testing.T) (string, string) {
	t.Helper()
	const mask = uint32(3)
	seen := make(map[uint32]string)
	for i := 0; i < 100; i++ {
		s := string(rune('a' + i))
		slot := HashString(s) & mask
		if prev, ok := seen[slot]; ok {
			return prev, s
		}
		seen[slot] = s
	}
	t.Fatal("failed to find hash collision")
	return "", ""
}

func legacySizeBytes(records []Record) int {
	seen := make(map[string]bool)
	stringsBytes := 1
	for _, rec := range records {
		for _, s := range []string{rec.Symbol, rec.Name, rec.File} {
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			stringsBytes += len(s) + 1
		}
	}
	buckets := 1
	for buckets*3 < len(records)*4 {
		buckets <<= 1
	}
	return len(records)*20 + stringsBytes + buckets*4
}

func TestBuildStringTableSharing(t *testing.T) {
	// The embedded NUL checks encoded layout only, not a cstring round trip.
	values := []string{"", "prefix-suffix", "suffix", "suffix", "prefix", "日本語.go", "語.go", "other-suffix", "embedded\x00value", "value"}
	ids, offsets, data, err := buildSortedStringTable(values)
	if err != nil {
		t.Fatal(err)
	}
	// IDs preserve caller order (collectStrings sorts lexicographically before
	// calling buildSortedStringTable), while pool insertion is longest-first.
	wantOrder := []string{"", "prefix-suffix", "suffix", "prefix", "日本語.go", "語.go", "other-suffix", "embedded\x00value", "value"}
	if len(ids) != len(wantOrder) || len(offsets) != len(wantOrder) {
		t.Fatalf("len(ids)=%d len(offsets)=%d, want %d", len(ids), len(offsets), len(wantOrder))
	}
	for wantID, s := range wantOrder {
		if gotID := ids[s]; gotID != uint32(wantID) {
			t.Fatalf("ids[%q] = %d, want %d", s, gotID, wantID)
		}
	}
	// Suffixes reuse an existing longer entry's tail, including its NUL terminator,
	// while prefixes without a NUL terminator get their own entry.
	for _, s := range []string{"prefix-suffix", "suffix", "prefix", "日本語.go", "語.go", "other-suffix", "value"} {
		if got := cstring(data, offsets[ids[s]]); got != s {
			t.Fatalf("cstring(%q) = %q", s, got)
		}
	}
	if offsets[ids["suffix"]] != offsets[ids["prefix-suffix"]]+uint32(len("prefix-")) &&
		offsets[ids["suffix"]] != offsets[ids["other-suffix"]]+uint32(len("other-")) {
		t.Fatalf("expected suffix to tail-merge into prefix-suffix or other-suffix: data=%q offsets=%v", data, offsets)
	}
	if offsets[ids["語.go"]] != offsets[ids["日本語.go"]]+uint32(len("日本")) {
		t.Fatalf("expected UTF-8 suffix to tail-merge by byte offset: data=%q offsets=%v", data, offsets)
	}
	if offsets[ids["value"]] != offsets[ids["embedded\x00value"]]+uint32(len("embedded\x00")) {
		t.Fatalf("expected value to tail-merge after embedded NUL: data=%q offsets=%v", data, offsets)
	}
	if _, _, _, err := buildStringTableWithPoolOrder(map[string]uint32{"": 0, "a": 1}, []string{"", "a"}, nil); err == nil {
		t.Fatal("expected error for incomplete poolOrder")
	}
}

func TestEncodeFrontCodedStringsRoundTrip(t *testing.T) {
	if data, offs := EncodeFrontCodedStrings(Table{}); data != nil || offs != nil {
		t.Fatalf("empty table encoded non-nil: data=%v offs=%v", data, offs)
	}
	longPrefix := ""
	for i := 0; i < 30; i++ {
		longPrefix += "github.com/example/"
	}
	var records []Record
	for i := 0; i < 40; i++ {
		records = append(records, Record{
			Symbol: fmt.Sprintf("github.com/xgo-dev/llgo/runtime/internal/pkg%02d.(*TypeName).Method%02d", i/4, i),
			Name:   fmt.Sprintf("github.com/xgo-dev/llgo/runtime/internal/pkg%02d.(*TypeName).Method%02d", i/4, i),
			File:   fmt.Sprintf("/workspace/src/github.com/xgo-dev/llgo/runtime/internal/pkg%02d/file_%02d.go", i/4, i%5),
			Line:   uint32(i + 1),
		})
	}
	records = append(records,
		Record{Symbol: longPrefix + "Alpha", Name: longPrefix + "Alpha", File: "/a/b.go", Line: 1},
		Record{Symbol: longPrefix + "Beta", Name: longPrefix + "Beta", File: "/a/b.go", Line: 2},
	)
	table, err := Encode(records)
	if err != nil {
		t.Fatal(err)
	}
	data, blockOffsets := EncodeFrontCodedStrings(table)
	wantBlocks := (len(table.StringOffsets) + FrontCodeBlockSize - 1) / FrontCodeBlockSize
	if len(blockOffsets) != wantBlocks {
		t.Fatalf("blockOffsets = %d, want %d", len(blockOffsets), wantBlocks)
	}
	if len(data) >= len(table.Strings) {
		t.Fatalf("expected front-coded payload to shrink string bytes: fc=%d vs raw=%d", len(data), len(table.Strings))
	}
	for id := uint32(0); id < uint32(len(table.StringOffsets)); id++ {
		got := DecodeFrontCodedString(data, blockOffsets, uint32(len(table.StringOffsets)), id)
		want := table.String(id)
		if got != want {
			t.Fatalf("id %d: got %q, want %q", id, got, want)
		}
	}
	// Error/bounds handling on malformed or out-of-range inputs.
	count := uint32(len(table.StringOffsets))
	for _, tc := range []struct {
		name string
		data []byte
		offs []uint32
		cnt  uint32
		id   uint32
	}{
		{"out of range id", data, blockOffsets, count, count},
		{"empty data", nil, blockOffsets, count, 1},
		{"block out of range", data, blockOffsets[:1], count, FrontCodeBlockSize},
		{"offset past data", data, []uint32{uint32(len(data))}, 1, 0},
		{"truncated varint", []byte{0, 0x80}, []uint32{0}, 1, 0},
		{"overflow varint", []byte{0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80}, []uint32{0}, 1, 0},
		{"truncated suffix", []byte{0, 5, 'a', 'b'}, []uint32{0}, 1, 0},
		{"lcp exceeds prev", []byte{0, 2, 'a', 'b', 5, 1, 'c'}, []uint32{0}, 2, 1},
	} {
		if got := DecodeFrontCodedString(tc.data, tc.offs, tc.cnt, tc.id); got != "" {
			t.Errorf("%s: decoded %q, want empty", tc.name, got)
		}
	}
}

func BenchmarkBuildStringTable(b *testing.B) {
	for _, count := range []int{100, 1000, 5000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			values := make([]string, count)
			for i := range values {
				values[i] = fmt.Sprintf("github.com/example/compiler/package%d.Function%06d", i%100, i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, _, _, err := buildSortedStringTable(values); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
