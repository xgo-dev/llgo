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

// Package debugabi defines the debugger-independent LLGo runtime contract.
package debugabi

import (
	"bytes"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

const (
	SchemaVersion        uint8 = 1
	RuntimeLayoutVersion uint8 = 4
	LLGoABIVersion       uint8 = 1
	RecordVersion        uint8 = 1
	RecordSize                 = 16

	NativeRecordSymbol = "__llgo_debugger_abi_v1"
	LegacyMarkerSymbol = "__llgo_debugger_marker_v1"
	WasmSectionName    = "llgo.debugger"

	WasmMemoryAnchorVariable = "$llgo.memory"
	WasmMemoryAnchorOffset   = 1
)

// Go 1.24+ internal/abi.Type kind tags, TFlag bits, and LLGo offset tags.
const (
	KindInvalid       uint8 = 0
	KindBool          uint8 = 1
	KindInt           uint8 = 2
	KindInt8          uint8 = 3
	KindInt16         uint8 = 4
	KindInt32         uint8 = 5
	KindInt64         uint8 = 6
	KindUint          uint8 = 7
	KindUint8         uint8 = 8
	KindUint16        uint8 = 9
	KindUint32        uint8 = 10
	KindUint64        uint8 = 11
	KindUintptr       uint8 = 12
	KindFloat32       uint8 = 13
	KindFloat64       uint8 = 14
	KindComplex64     uint8 = 15
	KindComplex128    uint8 = 16
	KindArray         uint8 = 17
	KindChan          uint8 = 18
	KindFunc          uint8 = 19
	KindInterface     uint8 = 20
	KindMap           uint8 = 21
	KindPointer       uint8 = 22
	KindSlice         uint8 = 23
	KindString        uint8 = 24
	KindStruct        uint8 = 25
	KindUnsafePointer uint8 = 26
	KindVector        uint8 = 27

	KindMask        uint8 = 0x1F
	KindDirectIface uint8 = 1 << 5

	TFlagUncommon      uint8 = 1 << 0
	TFlagExtraStar     uint8 = 1 << 1
	TFlagNamed         uint8 = 1 << 2
	TFlagRegularMemory uint8 = 1 << 3
	TFlagDirectIface   uint8 = 1 << 5

	ReflectOffIndirTag   int32 = 1 << 29
	ReflectOffDynamicTag int32 = 1 << 30
)

// SwissMap, channel, and stackless goroutine runtime layout constants.
const (
	ABITypeSize64         = 48
	ABITypeSize32         = 32
	SwissMapSize64        = 48
	SwissMapSize32        = 32
	SwissMapTableSize64   = 32
	SwissMapTableSize32   = 24
	SwissMapGroupSlots    = 8
	SwissMapCtrlSize      = 8
	SwissMapCtrlEmpty     = 0x80
	SwissMapCtrlDeleted   = 0xFE
	SwissMapMaxKeyBytes   = 128
	SwissMapMaxElemBytes  = 128
	SwissMapIndirectKey   = 1 << 2
	SwissMapIndirectElem  = 1 << 3
	RTChanSize64          = 88
	RTChanSize32          = 52
	GStructSize64         = 232
	GStructSize32         = 164
	CoroFrameHeaderSize64 = 24
	CoroFrameHeaderSize32 = 16

	GStatusIdle     uint8 = 0
	GStatusRunnable uint8 = 1
	GStatusRunning  uint8 = 2
	GStatusWaiting  uint8 = 3
	GStatusDead     uint8 = 4

	GRoleNormal     uint8 = 0
	GRoleMain       uint8 = 1
	GRoleForeignExt uint8 = 2

	GExecDirectThread uint32 = 0
	GExecStackless    uint32 = 1
	GExecStackful     uint32 = 2

	WaitReasonZero       uint8 = 0
	WaitReasonChanSend   uint8 = 1
	WaitReasonChanRecv   uint8 = 2
	WaitReasonSelect     uint8 = 3
	WaitReasonSleep      uint8 = 4
	WaitReasonSema       uint8 = 5
	WaitReasonNotifyList uint8 = 6
	WaitReasonNetpoll    uint8 = 7
	WaitReasonCoroutine  uint8 = 8
	WaitReasonGosched    uint8 = 9
)

const recordMagic = "LLGODBG\x00"

// ByteOrder is the target byte order recorded independently of the fixed
// byte-oriented debugger record encoding.
type ByteOrder uint8

const (
	ByteOrderUnknown ByteOrder = iota
	ByteOrderLittle
	ByteOrderBig
)

// Record identifies the schema and the target ABI needed by debugger
// frontends. Every field is one byte so the record has the same encoding on
// native targets and in a WebAssembly custom section.
type Record struct {
	RecordVersion        uint8
	SchemaVersion        uint8
	RuntimeLayoutVersion uint8
	LLGoABIVersion       uint8
	PointerSize          uint8
	ByteOrder            ByteOrder
}

// NewRecord returns the current debugger ABI record for a target.
func NewRecord(pointerSize uint8, byteOrder ByteOrder) Record {
	return Record{
		RecordVersion:        RecordVersion,
		SchemaVersion:        SchemaVersion,
		RuntimeLayoutVersion: RuntimeLayoutVersion,
		LLGoABIVersion:       LLGoABIVersion,
		PointerSize:          pointerSize,
		ByteOrder:            byteOrder,
	}
}

// MarshalBinary serializes the record using the stable v1 byte layout.
func (r Record) MarshalBinary() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	out := make([]byte, RecordSize)
	copy(out, recordMagic)
	out[8] = r.RecordVersion
	out[9] = r.SchemaVersion
	out[10] = r.RuntimeLayoutVersion
	out[11] = r.LLGoABIVersion
	out[13] = r.PointerSize
	out[14] = byte(r.ByteOrder)
	return out, nil
}

// ParseRecord validates and decodes a v1 debugger ABI record.
func ParseRecord(raw []byte) (Record, error) {
	if len(raw) != RecordSize {
		return Record{}, fmt.Errorf("debugger ABI record size is %d, want %d", len(raw), RecordSize)
	}
	if !bytes.Equal(raw[:len(recordMagic)], []byte(recordMagic)) {
		return Record{}, errors.New("invalid debugger ABI record magic")
	}
	if raw[12] != 0 || raw[15] != 0 {
		return Record{}, errors.New("debugger ABI record reserved byte is non-zero")
	}
	r := Record{
		RecordVersion:        raw[8],
		SchemaVersion:        raw[9],
		RuntimeLayoutVersion: raw[10],
		LLGoABIVersion:       raw[11],
		PointerSize:          raw[13],
		ByteOrder:            ByteOrder(raw[14]),
	}
	if err := r.Validate(); err != nil {
		return Record{}, err
	}
	return r, nil
}

// Validate rejects records that this schema cannot describe.
func (r Record) Validate() error {
	if r.RecordVersion != RecordVersion {
		return fmt.Errorf("unsupported debugger ABI record version %d", r.RecordVersion)
	}
	if r.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported debugger schema version %d", r.SchemaVersion)
	}
	if r.RuntimeLayoutVersion != RuntimeLayoutVersion {
		return fmt.Errorf("unsupported runtime layout version %d", r.RuntimeLayoutVersion)
	}
	if r.LLGoABIVersion != LLGoABIVersion {
		return fmt.Errorf("unsupported LLGo ABI version %d", r.LLGoABIVersion)
	}
	if r.PointerSize != 4 && r.PointerSize != 8 {
		return fmt.Errorf("invalid pointer size %d", r.PointerSize)
	}
	if r.ByteOrder != ByteOrderLittle && r.ByteOrder != ByteOrderBig {
		return fmt.Errorf("invalid byte order %d", r.ByteOrder)
	}
	return nil
}

// Schema is the stable, language-neutral description consumed by LLDB, GDB,
// and portable debugger adapters.
type Schema struct {
	Contract             string                     `json:"contract"`
	SchemaVersion        uint8                      `json:"schema_version"`
	RuntimeLayoutVersion uint8                      `json:"runtime_layout_version"`
	LLGoABIVersion       uint8                      `json:"llgo_abi_version"`
	Record               SchemaRecord               `json:"record"`
	ByteOrders           map[string]string          `json:"byte_orders"`
	RuntimeLayouts       map[string]json.RawMessage `json:"runtime_layouts"`
}

// SchemaRecord describes how frontends locate and decode Record.
type SchemaRecord struct {
	Version           uint8                     `json:"version"`
	Size              int                       `json:"size"`
	MagicHex          string                    `json:"magic_hex"`
	NativeSymbol      string                    `json:"native_symbol"`
	LegacySymbols     map[string]LegacyContract `json:"legacy_symbols"`
	WasmCustomSection string                    `json:"wasm_custom_section"`
	Fields            []SchemaField             `json:"fields"`
}

// LegacyContract maps a legacy symbol marker to explicit versions.
type LegacyContract struct {
	SchemaVersion        uint8 `json:"schema_version"`
	RuntimeLayoutVersion uint8 `json:"runtime_layout_version"`
	LLGoABIVersion       uint8 `json:"llgo_abi_version"`
}

// SchemaField describes one byte range in Record.
type SchemaField struct {
	Name   string `json:"name"`
	Offset int    `json:"offset"`
	Size   int    `json:"size"`
}

// RuntimeLayout captures the typed layout description for runtime layout v4.
type RuntimeLayout struct {
	String      StringLayout      `json:"string"`
	Slice       SliceLayout       `json:"slice"`
	Interface   InterfaceLayout   `json:"interface"`
	RuntimeType RuntimeTypeLayout `json:"runtime_type"`
	Function    FunctionLayout    `json:"function"`
	Map         SwissMapLayout    `json:"map"`
	Channel     ChannelLayout     `json:"channel"`
	Goroutine   GoroutineLayout   `json:"goroutine"`
	WasmMemory  WasmMemoryLayout  `json:"wasm_memory"`
}

// StringLayout describes Go string headers.
type StringLayout struct {
	TypeName  string         `json:"type_name"`
	Data      string         `json:"data"`
	Length    string         `json:"length"`
	Offsets64 map[string]int `json:"offsets_64"`
	Offsets32 map[string]int `json:"offsets_32"`
}

// SliceLayout describes Go slice headers.
type SliceLayout struct {
	TypePattern string         `json:"type_pattern"`
	Data        string         `json:"data"`
	Length      string         `json:"length"`
	Capacity    string         `json:"capacity"`
	Offsets64   map[string]int `json:"offsets_64"`
	Offsets32   map[string]int `json:"offsets_32"`
}

// InterfaceLayout describes eface/iface headers and internal/abi.ITab.
type InterfaceLayout struct {
	TypePattern      string         `json:"type_pattern"`
	Tab              string         `json:"tab"`
	Data             string         `json:"data"`
	EmptyTypes       []string       `json:"empty_types"`
	ITabType         string         `json:"itab_type"`
	ITabAltTypes     []string       `json:"itab_alt_types"`
	ITabInter        string         `json:"itab_inter"`
	ITabConcreteType string         `json:"itab_concrete_type"`
	ITabHash         string         `json:"itab_hash"`
	ITabFun          string         `json:"itab_fun"`
	Offsets64        map[string]int `json:"offsets_64"`
	Offsets32        map[string]int `json:"offsets_32"`
}

// RuntimeTypeLayout describes Go 1.24+ internal/abi.Type descriptors.
type RuntimeTypeLayout struct {
	TypeName              string            `json:"type_name"`
	AltTypeNames          []string          `json:"alt_type_names"`
	Size                  string            `json:"size"`
	PtrBytes              string            `json:"ptr_bytes"`
	Hash                  string            `json:"hash"`
	TFlag                 string            `json:"tflag"`
	Align                 string            `json:"align"`
	FieldAlign            string            `json:"field_align"`
	Kind                  string            `json:"kind"`
	Equal                 string            `json:"equal"`
	GCData                string            `json:"gc_data"`
	Str                   string            `json:"str"`
	PtrToThis             string            `json:"ptr_to_this"`
	UncommonFlag          uint8             `json:"uncommon_flag"`
	ExtraStarFlag         uint8             `json:"extra_star_flag"`
	ExtraStarStripsPrefix bool              `json:"extra_star_strips_prefix"`
	NamedFlag             uint8             `json:"named_flag"`
	RegularMemoryFlag     uint8             `json:"regular_memory_flag"`
	TFlagDirectIfaceFlag  uint8             `json:"tflag_direct_iface_flag"`
	KindDirectIfaceFlag   uint8             `json:"kind_direct_iface_flag"`
	KindMask              uint8             `json:"kind_mask"`
	ReflectOffIndirTag    int32             `json:"reflect_off_indir_tag"`
	ReflectOffDynamicTag  int32             `json:"reflect_off_dynamic_tag"`
	ReflectOffPtrsSymbol  string            `json:"reflect_off_ptrs_symbol"`
	ReflectOffNextSymbol  string            `json:"reflect_off_next_symbol"`
	PointerKind           uint8             `json:"pointer_kind"`
	InterfaceKind         uint8             `json:"interface_kind"`
	MapKind               uint8             `json:"map_kind"`
	ChanKind              uint8             `json:"chan_kind"`
	VectorKind            uint8             `json:"vector_kind"`
	PointerElement        string            `json:"pointer_element"`
	UncommonType          string            `json:"uncommon_type"`
	PackagePath           string            `json:"package_path"`
	KindNames             map[string]string `json:"kind_names"`
	KindTypes             map[string]string `json:"kind_types"`
	Offsets64             map[string]int    `json:"offsets_64"`
	Offsets32             map[string]int    `json:"offsets_32"`
}

// FunctionLayout describes Go 1-word *funcval function/closure values.
type FunctionLayout struct {
	Representation       string `json:"representation"`
	TypePattern          string `json:"type_pattern"`
	FuncValType          string `json:"funcval_type"`
	Code                 string `json:"code"`
	CodeOffset           int    `json:"code_offset"`
	ClosureSymbolPattern string `json:"closure_symbol_pattern"`
	BoundSymbolSuffix    string `json:"bound_symbol_suffix"`
	BoundSymbolPattern   string `json:"bound_symbol_pattern,omitempty"`
}

// SwissMapLayout describes Go 1.24+ internal/runtime/maps.Map / table / group.
type SwissMapLayout struct {
	Implementation    string         `json:"implementation"`
	TypePattern       string         `json:"type_pattern"`
	MapType           string         `json:"map_type"`
	TableType         string         `json:"table_type"`
	Used              string         `json:"used"`
	Seed              string         `json:"seed"`
	DirPtr            string         `json:"dir_ptr"`
	DirLen            string         `json:"dir_len"`
	GlobalDepth       string         `json:"global_depth"`
	GlobalShift       string         `json:"global_shift"`
	Writing           string         `json:"writing"`
	TombstonePossible string         `json:"tombstone_possible"`
	ClearSeq          string         `json:"clear_seq"`
	TableUsed         string         `json:"table_used"`
	TableCapacity     string         `json:"table_capacity"`
	TableGrowthLeft   string         `json:"table_growth_left"`
	TableLocalDepth   string         `json:"table_local_depth"`
	TableIndex        string         `json:"table_index"`
	TableGroups       string         `json:"table_groups"`
	GroupsData        string         `json:"groups_data"`
	GroupsLengthMask  string         `json:"groups_length_mask"`
	GroupSlots        int            `json:"group_slots"`
	CtrlSize          int            `json:"ctrl_size"`
	CtrlEmpty         int            `json:"ctrl_empty"`
	CtrlDeleted       int            `json:"ctrl_deleted"`
	CtrlOccupiedMask  int            `json:"ctrl_occupied_mask"`
	MaxKeyBytes       int            `json:"max_key_bytes"`
	MaxElemBytes      int            `json:"max_elem_bytes"`
	IndirectKeyFlag   int            `json:"indirect_key_flag"`
	IndirectElemFlag  int            `json:"indirect_elem_flag"`
	Offsets64         map[string]int `json:"offsets_64"`
	Offsets32         map[string]int `json:"offsets_32"`
}

// ChannelLayout describes runtime.rtChan and waitq/sudog links.
type ChannelLayout struct {
	TypePattern   string         `json:"type_pattern"`
	ChanType      string         `json:"chan_type"`
	Count         string         `json:"count"`
	Buffer        string         `json:"buffer"`
	ElemSize      string         `json:"elem_size"`
	Capacity      string         `json:"capacity"`
	SendIndex     string         `json:"send_index"`
	ReceiveIndex  string         `json:"receive_index"`
	Closed        string         `json:"closed"`
	ElemHasPtr    string         `json:"elem_has_ptr"`
	ClosedFlag    string         `json:"closed_flag"`
	ReceiveQueue  string         `json:"receive_queue"`
	SendQueue     string         `json:"send_queue"`
	QueueHead     string         `json:"queue_head"`
	QueueLast     string         `json:"queue_last"`
	WaiterElement string         `json:"waiter_element"`
	Offsets64     map[string]int `json:"offsets_64"`
	Offsets32     map[string]int `json:"offsets_32"`
}

// GoroutineLayout describes stackless runtime.g, rtAllG, rtSched, and coroFrameHeader.
type GoroutineLayout struct {
	Scheduler       string            `json:"scheduler"`
	GoroutineType   string            `json:"goroutine_type"`
	AllGPtrSymbol   string            `json:"allg_ptr_symbol"`
	AllGLenSymbol   string            `json:"allg_len_symbol"`
	AllGBootSymbol  string            `json:"allg_boot_symbol"`
	SchedSymbol     string            `json:"sched_symbol"`
	MainGField      string            `json:"main_g_field"`
	MainInitedField string            `json:"main_inited_field"`
	GCFrame         string            `json:"gc_frame"`
	RootFrame       string            `json:"root_frame"`
	ActiveFrame     string            `json:"active_frame"`
	M               string            `json:"m"`
	ID              string            `json:"id"`
	Fn              string            `json:"fn"`
	SchedNext       string            `json:"sched_next"`
	Flags           string            `json:"flags"`
	AllGIdx         string            `json:"allg_idx"`
	ExecKind        string            `json:"exec_kind"`
	Status          string            `json:"status"`
	WaitReason      string            `json:"wait_reason"`
	Role            string            `json:"role"`
	IsMain          string            `json:"is_main,omitempty"`
	IsFuncVal       string            `json:"is_func_val"`
	IsCoro          string            `json:"is_coro"`
	MType           string            `json:"m_type"`
	MID             string            `json:"m_id"`
	MCState         string            `json:"m_cstate"`
	CoroFrameType   string            `json:"coro_frame_type"`
	CoroChild       string            `json:"coro_child"`
	CoroResume      string            `json:"coro_resume"`
	CoroState       string            `json:"coro_state"`
	CoroFlags       string            `json:"coro_flags"`
	Offsets64       map[string]int    `json:"offsets_64"`
	Offsets32       map[string]int    `json:"offsets_32"`
	StatusNames     map[string]string `json:"status_names"`
	WaitReasonNames map[string]string `json:"wait_reason_names"`
	RoleNames       map[string]string `json:"role_names"`
	ExecKindNames   map[string]string `json:"exec_kind_names"`
}

// WasmMemoryLayout records the Wasm linear-memory anchor symbol contract.
type WasmMemoryLayout struct {
	AnchorVariable string `json:"anchor_variable"`
	AnchorOffset   int    `json:"anchor_offset"`
}

//go:embed schema_v1.json
var schemaV1 []byte

// SchemaV1 returns an independent copy of the canonical schema JSON document.
func SchemaV1() []byte {
	return bytes.Clone(schemaV1)
}

// ParseSchemaV1 validates the canonical schema metadata and returns it.
func ParseSchemaV1() (Schema, error) {
	return ParseSchemaJSON(schemaV1)
}

// ParseSchemaJSON validates and decodes a schema JSON document.
func ParseSchemaJSON(raw []byte) (Schema, error) {
	var schema Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return Schema{}, err
	}
	magic, err := hex.DecodeString(schema.Record.MagicHex)
	if err != nil {
		return Schema{}, fmt.Errorf("decode debugger ABI magic: %w", err)
	}
	if schema.Contract != "llgo.debugger" ||
		schema.SchemaVersion != SchemaVersion ||
		schema.RuntimeLayoutVersion != RuntimeLayoutVersion ||
		schema.LLGoABIVersion != LLGoABIVersion ||
		schema.Record.Version != RecordVersion ||
		schema.Record.Size != RecordSize ||
		!bytes.Equal(magic, []byte(recordMagic)) ||
		schema.Record.NativeSymbol != NativeRecordSymbol ||
		schema.Record.WasmCustomSection != WasmSectionName {
		return Schema{}, errors.New("canonical debugger schema metadata does not match the v1 contract")
	}
	return schema, nil
}

// MarshalSchemaJSON encodes a Schema into deterministic indented JSON.
func MarshalSchemaJSON(schema Schema) ([]byte, error) {
	data, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// DefaultRuntimeLayout parses and returns the current runtime layout (v4)
// from the embedded canonical schema.
func DefaultRuntimeLayout() (RuntimeLayout, error) {
	schema, err := ParseSchemaV1()
	if err != nil {
		return RuntimeLayout{}, err
	}
	key := strconv.Itoa(int(RuntimeLayoutVersion))
	raw, ok := schema.RuntimeLayouts[key]
	if !ok {
		return RuntimeLayout{}, fmt.Errorf("runtime layout v%d is missing from schema", RuntimeLayoutVersion)
	}
	var layout RuntimeLayout
	if err := json.Unmarshal(raw, &layout); err != nil {
		return RuntimeLayout{}, fmt.Errorf("decode runtime layout v%d: %w", RuntimeLayoutVersion, err)
	}
	return layout, nil
}
