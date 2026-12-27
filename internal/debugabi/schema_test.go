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

package debugabi

import (
	"bytes"
	"strings"
	"testing"
)

func TestRecordRoundTrip(t *testing.T) {
	want := NewRecord(8, ByteOrderLittle)
	raw, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != RecordSize || !bytes.Equal(raw[:8], []byte(recordMagic)) {
		t.Fatalf("record bytes = %x", raw)
	}
	got, err := ParseRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ParseRecord() = %+v, want %+v", got, want)
	}
}

func TestRecordValidation(t *testing.T) {
	if _, err := (Record{}).MarshalBinary(); err == nil {
		t.Fatal("MarshalBinary accepted an empty record")
	}
	valid, err := NewRecord(4, ByteOrderLittle).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{name: "short", raw: valid[:15], want: "size"},
		{name: "magic", raw: mutateRecord(valid, 0, 0), want: "magic"},
		{name: "record version", raw: mutateRecord(valid, 8, 2), want: "record version"},
		{name: "schema version", raw: mutateRecord(valid, 9, 2), want: "schema version"},
		{name: "runtime layout", raw: mutateRecord(valid, 10, 2), want: "runtime layout"},
		{name: "LLGo ABI", raw: mutateRecord(valid, 11, 2), want: "LLGo ABI"},
		{name: "reserved ABI", raw: mutateRecord(valid, 12, 3), want: "reserved"},
		{name: "pointer size", raw: mutateRecord(valid, 13, 16), want: "pointer size"},
		{name: "byte order", raw: mutateRecord(valid, 14, 3), want: "byte order"},
		{name: "reserved", raw: mutateRecord(valid, 15, 1), want: "reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseRecord(tt.raw); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ParseRecord() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func mutateRecord(raw []byte, offset int, value byte) []byte {
	cp := bytes.Clone(raw)
	cp[offset] = value
	return cp
}

func TestSchemaV1ContractAndSerialization(t *testing.T) {
	schema, err := ParseSchemaV1()
	if err != nil {
		t.Fatal(err)
	}
	if len(schema.Record.LegacySymbols) != 0 {
		t.Fatal("legacy marker alone must not authorize runtime layout inspection")
	}
	if len(schema.Record.Fields) != 8 {
		t.Fatalf("record fields = %d, want 8", len(schema.Record.Fields))
	}

	encoded, err := MarshalSchemaJSON(schema)
	if err != nil {
		t.Fatalf("MarshalSchemaJSON: %v", err)
	}
	reparsed, err := ParseSchemaJSON(encoded)
	if err != nil {
		t.Fatalf("ParseSchemaJSON(roundtrip): %v", err)
	}
	if reparsed.Contract != schema.Contract ||
		reparsed.SchemaVersion != schema.SchemaVersion ||
		reparsed.RuntimeLayoutVersion != schema.RuntimeLayoutVersion ||
		reparsed.LLGoABIVersion != schema.LLGoABIVersion {
		t.Fatalf("roundtrip schema metadata mismatch: got %+v, want %+v", reparsed, schema)
	}

	layout, err := DefaultRuntimeLayout()
	if err != nil {
		t.Fatalf("DefaultRuntimeLayout: %v", err)
	}
	if layout.WasmMemory.AnchorVariable != WasmMemoryAnchorVariable ||
		layout.WasmMemory.AnchorOffset != WasmMemoryAnchorOffset {
		t.Fatalf("Wasm memory anchor disagrees with contract: %+v", layout.WasmMemory)
	}
	if layout.String.TypeName != "string" || layout.String.Data != "data" || layout.String.Length != "len" {
		t.Fatalf("unexpected string layout: %+v", layout.String)
	}
	if layout.Slice.Data != "data" || layout.Slice.Length != "len" || layout.Slice.Capacity != "cap" {
		t.Fatalf("unexpected slice layout: %+v", layout.Slice)
	}
	if layout.Interface.Tab != "tab" || layout.Interface.Data != "data" ||
		layout.Interface.ITabType != "internal/abi.ITab" || layout.Interface.ITabConcreteType != "Type" {
		t.Fatalf("unexpected interface layout: %+v", layout.Interface)
	}
	if layout.Function.Representation != "funcval_ptr" || layout.Function.CodeOffset != 0 {
		t.Fatalf("unexpected function layout: %+v", layout.Function)
	}
	if layout.Map.Implementation != "swissmap" ||
		layout.Map.GroupSlots != SwissMapGroupSlots ||
		layout.Map.CtrlSize != SwissMapCtrlSize ||
		layout.Map.CtrlEmpty != SwissMapCtrlEmpty ||
		layout.Map.CtrlDeleted != SwissMapCtrlDeleted ||
		layout.Map.MaxKeyBytes != SwissMapMaxKeyBytes ||
		layout.Map.MaxElemBytes != SwissMapMaxElemBytes {
		t.Fatalf("unexpected SwissMap layout: %+v", layout.Map)
	}
	if layout.Channel.ChanType != "runtime.rtChan" ||
		layout.Channel.Count != "qcount" ||
		layout.Channel.Capacity != "cap" ||
		layout.Channel.ReceiveIndex != "recvIdx" ||
		layout.Channel.Closed != "closed" {
		t.Fatalf("unexpected channel layout: %+v", layout.Channel)
	}
	if layout.Goroutine.Scheduler != "stackless" ||
		layout.Goroutine.GoroutineType != "runtime.g" ||
		layout.Goroutine.AllGPtrSymbol != "runtime.rtAllGPtr" ||
		layout.Goroutine.AllGLenSymbol != "runtime.rtAllGLen" ||
		layout.Goroutine.SchedSymbol != "runtime.rtSched" ||
		layout.Goroutine.Offsets64["g_size"] != GStructSize64 {
		t.Fatalf("unexpected goroutine layout: %+v", layout.Goroutine)
	}

	rt := layout.RuntimeType
	if rt.TypeName != "internal/abi.Type" ||
		rt.Kind != "Kind_" ||
		rt.TFlag != "TFlag" ||
		rt.Str != "Str" ||
		!rt.ExtraStarStripsPrefix ||
		rt.UncommonFlag != TFlagUncommon ||
		rt.ExtraStarFlag != TFlagExtraStar ||
		rt.NamedFlag != TFlagNamed ||
		rt.RegularMemoryFlag != TFlagRegularMemory ||
		rt.TFlagDirectIfaceFlag != TFlagDirectIface ||
		rt.KindDirectIfaceFlag != KindDirectIface ||
		rt.KindMask != KindMask ||
		rt.ReflectOffIndirTag != ReflectOffIndirTag ||
		rt.ReflectOffDynamicTag != ReflectOffDynamicTag ||
		rt.PointerKind != KindPointer ||
		rt.InterfaceKind != KindInterface ||
		rt.VectorKind != KindVector {
		t.Fatalf("unexpected runtime_type contract: %+v", rt)
	}
	for kind, wantType := range map[string]string{
		"17": "internal/abi.ArrayType",
		"18": "internal/abi.ChanType",
		"19": "internal/abi.FuncType",
		"20": "internal/abi.InterfaceType",
		"21": "internal/abi.MapType",
		"22": "internal/abi.PtrType",
		"23": "internal/abi.SliceType",
		"25": "internal/abi.StructType",
	} {
		if got := rt.KindTypes[kind]; got != wantType {
			t.Errorf("runtime_type.kind_types[%s] = %q, want %q", kind, got, wantType)
		}
	}
	if len(rt.KindNames) != 27 || rt.KindNames["27"] != "vector" {
		t.Fatalf("runtime_type.kind_names incomplete: len=%d vector=%q", len(rt.KindNames), rt.KindNames["27"])
	}

	first := SchemaV1()
	first[0] = 0
	if bytes.Equal(first, SchemaV1()) {
		t.Fatal("SchemaV1 returned shared mutable storage")
	}
}
