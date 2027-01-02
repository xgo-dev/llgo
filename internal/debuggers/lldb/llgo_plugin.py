# Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""LLDB presentation adapter for the versioned LLGo debugger ABI (v3 runtime)."""

import ctypes
from dataclasses import dataclass
import json
from pathlib import Path
import re
import sys
from typing import Any, Dict, List, Optional, Tuple

import lldb


LLGO_DEBUGGER_MARKER_PREFIX = "__llgo_debugger_marker_v"
LLGO_DEBUGGER_SCHEMA_FILENAME = "llgo_debugger_schema_v1.json"
LLGO_TYPE_CATEGORY = "LLGo"
LLGO_MAX_STRING_SUMMARY_BYTES = 256
LLGO_MAX_TYPE_NAME_BYTES = 4096
LLGO_DEFAULT_MAX_CHILDREN = 256
LLGO_MAX_CONTAINER_SCAN_GROUPS = 65536
LLGO_MAX_GOROUTINES = 65536
LLGO_MAX_STACK_FRAMES = 256
_TARGET_INFO_CACHE: Dict[Tuple[Any, ...], "LLGoTargetInfo"] = {}
_CODE_ADDRESS_HOOK_TARGETS = set()


def _load_debugger_schema() -> Tuple[Dict[str, Any], Optional[str]]:
    source = Path(__file__).resolve()
    candidates = [source.with_name(LLGO_DEBUGGER_SCHEMA_FILENAME)]
    if len(source.parents) > 2:
        candidates.append(source.parents[2] / "debugabi" / "schema_v1.json")
    if len(source.parents) > 3:
        candidates.append(
            source.parents[3] / "internal" / "debugabi" / "schema_v1.json")
    errors = []
    for path in candidates:
        try:
            with path.open("r", encoding="utf-8") as schema_file:
                schema = json.load(schema_file)
            if schema.get("contract") != "llgo.debugger":
                raise ValueError("unexpected debugger schema contract")
            return schema, None
        except (OSError, ValueError, TypeError, json.JSONDecodeError) as error:
            errors.append(f"{path}: {error}")
    return {}, "; ".join(errors)


LLGO_DEBUGGER_SCHEMA, LLGO_DEBUGGER_SCHEMA_ERROR = _load_debugger_schema()
_RECORD_SCHEMA = LLGO_DEBUGGER_SCHEMA.get("record", {})
LLGO_DEBUGGER_RECORD_SYMBOL = _RECORD_SCHEMA.get("native_symbol", "")
LLGO_DEBUGGER_RECORD_SIZE = int(_RECORD_SCHEMA.get("size", 0))
try:
    LLGO_DEBUGGER_RECORD_MAGIC = bytes.fromhex(
        _RECORD_SCHEMA.get("magic_hex", ""))
except ValueError:
    LLGO_DEBUGGER_RECORD_MAGIC = b""
LLGO_DEBUGGER_RECORD_FIELDS = {
    field.get("name"): field
    for field in _RECORD_SCHEMA.get("fields", [])
    if isinstance(field, dict) and field.get("name")
}
LLGO_DEBUGGER_SCHEMAS = {
    symbol: (
        int(contract.get("schema_version", 0)),
        int(contract.get("runtime_layout_version", 0)),
        int(contract.get("llgo_abi_version", 0)),
    )
    for symbol, contract in _RECORD_SCHEMA.get("legacy_symbols", {}).items()
    if isinstance(contract, dict)
}
LLGO_BYTE_ORDERS = {
    int(value): name
    for value, name in LLGO_DEBUGGER_SCHEMA.get("byte_orders", {}).items()
}
LLGO_RUNTIME_LAYOUTS: Dict[int, Dict[str, Any]] = {
    int(version): layout
    for version, layout in LLGO_DEBUGGER_SCHEMA.get("runtime_layouts", {}).items()
    if isinstance(layout, dict)
}
LLGO_GOROUTINE_LAYOUTS: Dict[int, Dict[str, Any]] = {
    version: layout["goroutine"]
    for version, layout in LLGO_RUNTIME_LAYOUTS.items()
    if isinstance(layout.get("goroutine"), dict)
}


@dataclass(frozen=True)
class LLGoDebuggerRecord:
    record_version: int
    schema_version: int
    runtime_layout_version: int
    llgo_abi_version: int
    pointer_size: int
    byte_order: int


@dataclass(frozen=True)
class LLGoTargetInfo:
    marker_versions: Tuple[int, ...]
    schema_version: Optional[int]
    runtime_layout_version: Optional[int]
    triple: str
    pointer_size: int
    byte_order: str
    record_version: Optional[int] = None
    llgo_abi_version: Optional[int] = None
    compatibility_error: Optional[str] = None

    @property
    def supported(self) -> bool:
        return (self.schema_version is not None and
                self.runtime_layout_version in LLGO_RUNTIME_LAYOUTS and
                self.compatibility_error is None)


@dataclass(frozen=True)
class LLGoSliceValue:
    address: int
    length: int
    capacity: int
    element_type: Any
    element_size: int


@dataclass(frozen=True)
class LLGoChannelValue:
    length: int
    capacity: int
    buffer: int
    receive_index: int
    closed: bool
    element_type: Any
    element_size: int


@dataclass(frozen=True)
class LLGoCoroFrame:
    address: int
    resume: int
    state: int
    flags: int
    symbol: str


@dataclass(frozen=True)
class LLGoGoroutineValue:
    address: int
    goid: int
    status: int
    status_name: str
    wait_reason: int
    wait_reason_name: str
    is_main: bool
    is_func_val: bool
    is_coro: bool
    fn_pc: int
    fn_name: str
    root_frame: int
    active_frame: int
    m_addr: int
    m_id: Optional[int]
    frames: Tuple[LLGoCoroFrame, ...]


def __lldb_init_module(debugger: lldb.SBDebugger, _: Dict[str, Any]) -> None:
    register_commands(debugger)


def register_commands(debugger: lldb.SBDebugger) -> None:
    debugger.HandleCommand("command container add llgo")
    debugger.HandleCommand(
        "command script add -f llgo_plugin.print_target_status llgo status")
    debugger.HandleCommand(
        "command script add -f llgo_plugin.print_go_expression llgo print")
    debugger.HandleCommand(
        "command script add -f llgo_plugin.print_all_variables llgo vars")
    debugger.HandleCommand(
        "command script add -f llgo_plugin.print_goroutines llgo goroutines")
    debugger.HandleCommand(
        "command script add -f llgo_plugin.print_goroutine llgo goroutine")
    register_type_formatters(debugger)


def _type_options(hide_children: bool = False) -> int:
    options = lldb.eTypeOptionCascade
    options |= getattr(lldb, "eTypeOptionSkipPointers", 0)
    options |= getattr(lldb, "eTypeOptionSkipReferences", 0)
    if hide_children:
        options |= getattr(lldb, "eTypeOptionHideChildren", 0)
    return options


def register_type_formatters(debugger: lldb.SBDebugger) -> None:
    category = debugger.CreateCategory(LLGO_TYPE_CATEGORY)
    for layout in LLGO_RUNTIME_LAYOUTS.values():
        category.AddTypeSummary(
            lldb.SBTypeNameSpecifier(layout["string"]["type_name"], False),
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.string_summary", _type_options(True)),
        )
        slice_specifier = lldb.SBTypeNameSpecifier(
            layout["slice"]["type_pattern"], True)
        category.AddTypeSummary(
            slice_specifier,
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.slice_summary", _type_options()),
        )
        category.AddTypeSynthetic(
            slice_specifier,
            lldb.SBTypeSynthetic.CreateWithClassName(
                "llgo_plugin.SliceSyntheticProvider", _type_options()),
        )
        category.AddTypeSummary(
            lldb.SBTypeNameSpecifier(
                layout["interface"]["type_pattern"], True),
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.interface_summary", _type_options()),
        )
        category.AddTypeSummary(
            lldb.SBTypeNameSpecifier(
                layout["function"]["type_pattern"], True),
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.function_summary", _type_options()),
        )
        map_specifier = lldb.SBTypeNameSpecifier(
            layout["map"]["type_pattern"], True)
        category.AddTypeSummary(
            map_specifier,
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.map_summary", _type_options()),
        )
        category.AddTypeSynthetic(
            map_specifier,
            lldb.SBTypeSynthetic.CreateWithClassName(
                "llgo_plugin.MapSyntheticProvider", _type_options()),
        )
        channel_specifier = lldb.SBTypeNameSpecifier(
            layout["channel"]["type_pattern"], True)
        category.AddTypeSummary(
            channel_specifier,
            lldb.SBTypeSummary.CreateWithFunctionName(
                "llgo_plugin.channel_summary", _type_options()),
        )
        category.AddTypeSynthetic(
            channel_specifier,
            lldb.SBTypeSynthetic.CreateWithClassName(
                "llgo_plugin.ChannelSyntheticProvider", _type_options()),
        )
    category.SetEnabled(False)


def configure_target(debugger: lldb.SBDebugger) -> None:
    target = debugger.GetSelectedTarget()
    supported = inspect_target(target).supported
    debugger.GetCategory(LLGO_TYPE_CATEGORY).SetEnabled(supported)
    if supported and _local_windows_arm64_target(target):
        identity = (target.GetGloballyUniqueID()
                    if hasattr(target, "GetGloballyUniqueID") else None)
        if identity is None or identity not in _CODE_ADDRESS_HOOK_TARGETS:
            result = lldb.SBCommandReturnObject()
            debugger.GetCommandInterpreter().HandleCommand(
                "target stop-hook add -P llgo_plugin.WindowsARM64CodeAddressHook",
                result)
            if result.Succeeded() and identity is not None:
                _CODE_ADDRESS_HOOK_TARGETS.add(identity)
        _configure_windows_arm64_code_addresses(target, target.GetProcess())


def _local_windows_arm64_target(target: lldb.SBTarget) -> bool:
    if sys.platform != "win32" or not target or not target.IsValid():
        return False
    try:
        triple = (target.GetTriple() or "").lower()
        return (triple.split("-", 1)[0] in ("arm64", "aarch64") and
                "windows" in triple.split("-") and
                target.GetAddressByteSize() == 8 and
                target.GetPlatform().IsHost())
    except (AttributeError, TypeError):
        return False


def _windows_arm64_user_address_bits() -> Optional[int]:
    if sys.platform != "win32" or ctypes.sizeof(ctypes.c_void_p) != 8:
        return None

    class SystemInfo(ctypes.Structure):
        _fields_ = [
            ("processor", ctypes.c_uint32), ("page_size", ctypes.c_uint32),
            ("minimum", ctypes.c_void_p), ("maximum", ctypes.c_void_p),
            ("cpu_mask", ctypes.c_size_t), ("cpu_count", ctypes.c_uint32),
            ("cpu_type", ctypes.c_uint32), ("granularity", ctypes.c_uint32),
            ("cpu_level", ctypes.c_uint16), ("cpu_revision", ctypes.c_uint16),
        ]

    try:
        info = SystemInfo()
        get_info = ctypes.WinDLL("kernel32", use_last_error=True).GetSystemInfo
        get_info.argtypes = [ctypes.POINTER(SystemInfo)]
        get_info.restype = None
        get_info(ctypes.byref(info))
        if ((info.processor & 0xFFFF) != 12 or not info.page_size or
                not info.minimum or not info.maximum or
                info.maximum < info.minimum):
            return None
        bits = info.maximum.bit_length()
        return bits if 32 < bits < 64 else None
    except (AttributeError, OSError, TypeError, ValueError):
        return None


def _configure_windows_arm64_code_addresses(target: lldb.SBTarget,
                                            process: lldb.SBProcess) -> None:
    try:
        if (not _local_windows_arm64_target(target) or not process or
                not process.IsValid() or
                process.GetPluginName() != "windows"):
            return
        code = lldb.eAddressMaskTypeCode
        if process.GetAddressMask(code) != lldb.LLDB_INVALID_ADDRESS_MASK:
            return
        bits = _windows_arm64_user_address_bits()
        if bits is not None:
            process.SetAddressableBits(code, bits)
    except (AttributeError, OSError, TypeError, ValueError):
        return


class WindowsARM64CodeAddressHook:
    def __init__(self, target: lldb.SBTarget, _args: Any,
                 _internal_dict: Any = None) -> None:
        self.target = target

    def handle_stop(self, exe_ctx: lldb.SBExecutionContext,
                    _stream: Any) -> bool:
        if inspect_target(self.target).supported:
            _configure_windows_arm64_code_addresses(
                self.target, exe_ctx.GetProcess())
        return True


def _marker_versions(target: lldb.SBTarget) -> Tuple[int, ...]:
    if not target or not target.IsValid():
        return ()
    versions = set()
    marker_pattern = re.compile(
        rf"^{re.escape(LLGO_DEBUGGER_MARKER_PREFIX)}([0-9]+)$")
    for module_index in range(target.GetNumModules()):
        module = target.GetModuleAtIndex(module_index)
        for symbol_index in range(module.GetNumSymbols()):
            name = module.GetSymbolAtIndex(symbol_index).GetName()
            match = marker_pattern.match(name or "")
            if match:
                versions.add(int(match.group(1)))
    return tuple(sorted(versions))


def _sbdata_bytes(data: lldb.SBData, size: int) -> Optional[bytes]:
    if not data or not data.IsValid() or data.GetByteSize() < size:
        return None
    error = lldb.SBError()
    raw = bytes(data.GetUnsignedInt8(error, offset) for offset in range(size))
    return raw if error.Success() else None


def _read_debugger_record(target: lldb.SBTarget) -> Optional[bytes]:
    if not LLGO_DEBUGGER_RECORD_SYMBOL or LLGO_DEBUGGER_RECORD_SIZE <= 0:
        return None

    values = target.FindGlobalVariables(LLGO_DEBUGGER_RECORD_SYMBOL, 256)
    records = []
    if values and values.IsValid():
        for index in range(values.GetSize()):
            raw = _sbdata_bytes(
                values.GetValueAtIndex(index).GetData(),
                LLGO_DEBUGGER_RECORD_SIZE)
            if raw is not None:
                records.append(raw)

    if not records:
        for module_index in range(target.GetNumModules()):
            module = target.GetModuleAtIndex(module_index)
            for symbol_index in range(module.GetNumSymbols()):
                symbol = module.GetSymbolAtIndex(symbol_index)
                if symbol.GetName() != LLGO_DEBUGGER_RECORD_SYMBOL:
                    continue
                address = symbol.GetStartAddress()
                section = address.GetSection()
                raw = (_sbdata_bytes(section.GetSectionData(
                    address.GetOffset(), LLGO_DEBUGGER_RECORD_SIZE),
                    LLGO_DEBUGGER_RECORD_SIZE)
                    if section.IsValid() else None)
                if raw is None:
                    error = lldb.SBError()
                    raw = target.ReadMemory(
                        address, LLGO_DEBUGGER_RECORD_SIZE, error)
                    if not error.Success():
                        raw = None
                if raw is not None:
                    records.append(bytes(raw))

    if not records:
        return None
    first = records[0]
    return first if all(record == first for record in records) else b""


def _record_field(raw: bytes, name: str) -> Optional[int]:
    field = LLGO_DEBUGGER_RECORD_FIELDS.get(name)
    if not isinstance(field, dict):
        return None
    try:
        offset = int(field["offset"])
        size = int(field["size"])
    except (KeyError, TypeError, ValueError):
        return None
    if offset < 0 or size <= 0 or offset + size > len(raw):
        return None
    return int.from_bytes(raw[offset:offset + size], "little")


def _decode_debugger_record(
        raw: bytes) -> Tuple[Optional[LLGoDebuggerRecord], Optional[str]]:
    if len(raw) != LLGO_DEBUGGER_RECORD_SIZE:
        return None, "conflicting or incorrectly sized native records"
    if not LLGO_DEBUGGER_RECORD_MAGIC or not raw.startswith(
            LLGO_DEBUGGER_RECORD_MAGIC):
        return None, "invalid record magic"
    values = {
        name: _record_field(raw, name)
        for name in (
            "record_version", "schema_version", "runtime_layout_version",
            "llgo_abi_version", "reserved_abi", "pointer_size", "byte_order",
            "reserved",
        )
    }
    if any(value is None for value in values.values()):
        return None, "record fields do not match the loaded schema"
    if values["reserved"] != 0 or values["reserved_abi"] != 0:
        return None, "record reserved byte is non-zero"
    return LLGoDebuggerRecord(
        record_version=values["record_version"],
        schema_version=values["schema_version"],
        runtime_layout_version=values["runtime_layout_version"],
        llgo_abi_version=values["llgo_abi_version"],
        pointer_size=values["pointer_size"],
        byte_order=values["byte_order"],
    ), None


def _byte_order_name(byte_order: int) -> str:
    return {
        getattr(lldb, "eByteOrderBig", 1): "big",
        getattr(lldb, "eByteOrderPDP", 2): "pdp",
        getattr(lldb, "eByteOrderLittle", 4): "little",
    }.get(byte_order, "unknown")


def _target_cache_key(target: lldb.SBTarget) -> Optional[Tuple[Any, ...]]:
    try:
        process = target.GetProcess()
        if (not process or not process.IsValid() or
                process.GetState() != lldb.eStateStopped):
            return None
        debugger_id = target.GetDebugger().GetID()
        process_id = process.GetUniqueID()
        if not process_id:
            return None
        modules = []
        for index in range(target.GetNumModules()):
            module = target.GetModuleAtIndex(index)
            uuid = module.GetUUIDString()
            if not uuid:
                return None
            modules.append((uuid, str(module.GetFileSpec())))
        return (
            debugger_id, process_id, process.GetStopID(True),
            target.GetTriple() or "", target.GetAddressByteSize(),
            target.GetByteOrder(), tuple(modules),
        )
    except (AttributeError, TypeError):
        return None


def inspect_target(target: lldb.SBTarget) -> LLGoTargetInfo:
    if not target or not target.IsValid():
        return LLGoTargetInfo((), None, None, "", 0, "unknown")

    cache_key = _target_cache_key(target)
    cached = _TARGET_INFO_CACHE.get(cache_key) if cache_key is not None else None
    if cached is not None:
        return cached
    _TARGET_INFO_CACHE.clear()

    marker_versions = _marker_versions(target)
    schema_version: Optional[int] = None
    runtime_layout_version: Optional[int] = None
    llgo_abi_version: Optional[int] = None
    record_version: Optional[int] = None
    compatibility_error: Optional[str] = None
    pointer_size = target.GetAddressByteSize()
    byte_order = _byte_order_name(target.GetByteOrder())

    raw_record = _read_debugger_record(target)
    if raw_record is not None:
        record, compatibility_error = _decode_debugger_record(raw_record)
        if record is not None:
            record_version = record.record_version
            schema_version = record.schema_version
            runtime_layout_version = record.runtime_layout_version
            llgo_abi_version = record.llgo_abi_version
            record_byte_order = LLGO_BYTE_ORDERS.get(record.byte_order)
            expected = (
                int(_RECORD_SCHEMA.get("version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("schema_version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("runtime_layout_version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("llgo_abi_version", 0)),
            )
            actual = (
                record.record_version,
                record.schema_version,
                record.runtime_layout_version,
                record.llgo_abi_version,
            )
            if actual != expected:
                compatibility_error = (
                    "unsupported record/schema/runtime/ABI versions "
                    f"{actual}, want {expected}")
            elif record.pointer_size != pointer_size:
                compatibility_error = (
                    f"record pointer size {record.pointer_size} does not match "
                    f"target pointer size {pointer_size}")
            elif record_byte_order != byte_order:
                compatibility_error = (
                    f"record byte order {record_byte_order or record.byte_order} "
                    f"does not match target byte order {byte_order}")
            elif marker_versions and marker_versions != (record.schema_version,):
                compatibility_error = (
                    f"record schema v{record.schema_version} conflicts with "
                    f"legacy marker version(s) {marker_versions}")

    if raw_record is None and len(marker_versions) == 1:
        candidate = marker_versions[0]
        for (supported_schema, supported_runtime_layout,
             supported_llgo_abi) in LLGO_DEBUGGER_SCHEMAS.values():
            if candidate == supported_schema:
                schema_version = supported_schema
                runtime_layout_version = supported_runtime_layout
                llgo_abi_version = supported_llgo_abi
                break

    if ((marker_versions or raw_record is not None) and
            not LLGO_DEBUGGER_SCHEMA and compatibility_error is None):
        compatibility_error = (
            "debugger schema could not be loaded: " +
            (LLGO_DEBUGGER_SCHEMA_ERROR or "unknown error"))

    info = LLGoTargetInfo(
        marker_versions=marker_versions,
        schema_version=schema_version,
        runtime_layout_version=runtime_layout_version,
        triple=target.GetTriple() or "",
        pointer_size=pointer_size,
        byte_order=byte_order,
        record_version=record_version,
        llgo_abi_version=llgo_abi_version,
        compatibility_error=compatibility_error,
    )
    if cache_key is not None and raw_record is not None and info.supported:
        _TARGET_INFO_CACHE[cache_key] = info
    return info


def target_status(info: LLGoTargetInfo) -> str:
    if not info.marker_versions and info.record_version is None:
        return "Not an LLGo target; raw LLDB debugging remains available."
    if info.compatibility_error:
        return (
            f"Unsupported LLGo debugger ABI: {info.compatibility_error}; "
            "raw LLDB debugging remains available."
        )
    if not info.supported:
        versions = ", ".join(f"v{version}" for version in info.marker_versions)
        return (
            f"Unsupported LLGo debugger marker version(s): {versions}; "
            "raw LLDB debugging remains available."
        )
    abi = (f"LLGo ABI v{info.llgo_abi_version}; "
           if info.llgo_abi_version is not None else "")
    return (
        f"LLGo debugger schema v{info.schema_version} "
        f"(runtime layout v{info.runtime_layout_version}); "
        f"{abi}target {info.triple}; pointer size {info.pointer_size}; "
        f"byte order {info.byte_order}."
    )


def is_llgo_compiler(target: lldb.SBTarget) -> bool:
    return inspect_target(target).supported


def print_target_status(debugger: lldb.SBDebugger, _command: str,
                        result: lldb.SBCommandReturnObject,
                        _internal_dict: Dict[str, Any]) -> None:
    result.AppendMessage(target_status(
        inspect_target(debugger.GetSelectedTarget())))


def _require_supported_target(debugger: lldb.SBDebugger,
                              result: lldb.SBCommandReturnObject) -> bool:
    info = inspect_target(debugger.GetSelectedTarget())
    if info.supported:
        return True
    result.SetError(target_status(info))
    return False


def _stopped_process(debugger: lldb.SBDebugger,
                     result: lldb.SBCommandReturnObject
                     ) -> Optional[lldb.SBProcess]:
    target = debugger.GetSelectedTarget()
    if not target or not target.IsValid():
        result.SetError("LLGo command requires a valid target.")
        return None
    process = target.GetProcess()
    if (not process or not process.IsValid() or
            process.GetState() != lldb.eStateStopped):
        result.SetError("LLGo command requires a stopped process.")
        return None
    _configure_windows_arm64_code_addresses(target, process)
    return process


def _selected_stopped_frame(debugger: lldb.SBDebugger,
                            result: lldb.SBCommandReturnObject
                            ) -> Optional[lldb.SBFrame]:
    process = _stopped_process(debugger, result)
    if process is None:
        return None
    thread = process.GetSelectedThread()
    if not thread or not thread.IsValid():
        result.SetError("LLGo command requires a selected thread.")
        return None
    frame = thread.GetSelectedFrame()
    if not frame or not frame.IsValid():
        result.SetError("LLGo command requires a selected frame.")
        return None
    return frame


def _offsets_for(section: Dict[str, Any], pointer_size: int) -> Dict[str, int]:
    return section.get("offsets_64" if pointer_size == 8 else "offsets_32", {})


def _align_up(value: int, align: int) -> int:
    if align <= 1:
        return value
    return (value + align - 1) & ~(align - 1)


def _read_process_bytes(process: lldb.SBProcess, address: int,
                        size: int) -> Optional[bytes]:
    if not process or not process.IsValid() or not address or size <= 0:
        return None
    error = lldb.SBError()
    raw = process.ReadMemory(address, size, error)
    if not error.Success() or raw is None:
        return None
    if isinstance(raw, str):
        return raw.encode("latin-1", errors="surrogateescape")
    return bytes(raw)


def _read_uint(process: lldb.SBProcess, address: int, size: int,
               byte_order: str) -> Optional[int]:
    if byte_order not in ("little", "big") or size not in (1, 2, 4, 8):
        return None
    raw = _read_process_bytes(process, address, size)
    return int.from_bytes(raw, byte_order, signed=False) if raw is not None else None


def _read_int(process: lldb.SBProcess, address: int, size: int,
              byte_order: str) -> Optional[int]:
    if byte_order not in ("little", "big") or size not in (1, 2, 4, 8):
        return None
    raw = _read_process_bytes(process, address, size)
    return int.from_bytes(raw, byte_order, signed=True) if raw is not None else None


def _read_pointer(process: lldb.SBProcess, address: int, pointer_size: int,
                  byte_order: str) -> Optional[int]:
    if byte_order not in ("little", "big") or pointer_size not in (4, 8):
        return None
    return _read_uint(process, address, pointer_size, byte_order)


def _symbol_load_address(target: lldb.SBTarget, name: str) -> Optional[int]:
    contexts = target.FindSymbols(name)
    addresses = set()
    invalid = getattr(lldb, "LLDB_INVALID_ADDRESS", (1 << 64) - 1)
    if contexts and contexts.IsValid():
        for index in range(contexts.GetSize()):
            symbol = contexts.GetContextAtIndex(index).GetSymbol()
            if not symbol or not symbol.IsValid() or symbol.GetName() != name:
                continue
            address = symbol.GetStartAddress().GetLoadAddress(target)
            if address != invalid:
                addresses.add(address)
    if len(addresses) != 1:
        return None
    return next(iter(addresses))


def _symbol_name(target: lldb.SBTarget, address: int) -> Optional[str]:
    if not address or not target or not target.IsValid():
        return None
    resolved = target.ResolveLoadAddress(address)
    if not resolved or not resolved.IsValid():
        return None
    function = resolved.GetFunction()
    if function and function.IsValid():
        return function.GetName()
    symbol = resolved.GetSymbol()
    return symbol.GetName() if symbol and symbol.IsValid() else None


def _walk_coro_frames(target: lldb.SBTarget, process: lldb.SBProcess,
                      root_frame: int, info: LLGoTargetInfo,
                      layout: Dict[str, Any]) -> Tuple[LLGoCoroFrame, ...]:
    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    frames: List[LLGoCoroFrame] = []
    visited = set()
    cur = root_frame
    while cur and cur not in visited and len(frames) < LLGO_MAX_STACK_FRAMES:
        visited.add(cur)
        child = _read_pointer(process, cur + offs["coro_child"], ps, bo)
        resume = _read_pointer(process, cur + offs["coro_resume"], ps, bo)
        state = _read_int(process, cur + offs["coro_state"], 4, bo)
        flags = _read_uint(process, cur + offs["coro_flags"], 4, bo)
        if resume is None:
            break
        frames.append(LLGoCoroFrame(
            address=cur,
            resume=resume,
            state=state if state is not None else 0,
            flags=flags if flags is not None else 0,
            symbol=_symbol_name(target, resume) or (
                f"0x{resume:x}" if resume else "<nil>"),
        ))
        cur = child or 0
    return tuple(frames)


def _read_one_g(target: lldb.SBTarget, process: lldb.SBProcess, g_addr: int,
                info: LLGoTargetInfo, layout: Dict[str, Any],
                status_names: Dict[int, str],
                wait_reasons: Dict[int, str]) -> Optional[LLGoGoroutineValue]:
    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    goid = _read_uint(process, g_addr + offs["goid"], 8, bo)
    status = _read_uint(process, g_addr + offs["status"], 1, bo)
    wait_reason = _read_uint(process, g_addr + offs["wait_reason"], 1, bo)
    if "role" not in offs or "exec_kind" not in offs:
        raise ValueError(
            "Unsupported LLGo goroutine layout: missing v4 role/exec_kind offsets."
        )
    role = _read_uint(process, g_addr + offs["role"], 1, bo)
    is_func_val = _read_uint(process, g_addr + offs["is_func_val"], 1, bo)
    is_coro = _read_uint(process, g_addr + offs["is_coro"], 1, bo)
    fn_ptr = _read_pointer(process, g_addr + offs["fn"], ps, bo)
    root_frame = _read_pointer(process, g_addr + offs["root_frame"], ps, bo)
    active_frame = _read_pointer(process, g_addr + offs["active_frame"], ps, bo)
    m_ptr = _read_pointer(process, g_addr + offs["m"], ps, bo)
    if goid is None or status is None:
        return None
    fn_pc = fn_ptr or 0
    if is_func_val and fn_pc:
        code = _read_pointer(process, fn_pc, ps, bo)
        if code:
            fn_pc = code
    m_id = None
    if m_ptr:
        m_id = _read_int(process, m_ptr + offs.get("m_id", 4), 4, bo)
    frames = _walk_coro_frames(target, process, root_frame or 0, info, layout)
    return LLGoGoroutineValue(
        address=g_addr,
        goid=goid,
        status=status,
        status_name=status_names.get(status, f"status-{status}"),
        wait_reason=wait_reason if wait_reason is not None else 0,
        wait_reason_name=wait_reasons.get(wait_reason or 0, ""),
        is_main=(role == 1),
        is_func_val=bool(is_func_val),
        is_coro=bool(is_coro),
        fn_pc=fn_pc,
        fn_name=_symbol_name(target, fn_pc) or "" if fn_pc else "",
        root_frame=root_frame or 0,
        active_frame=active_frame or 0,
        m_addr=m_ptr or 0,
        m_id=m_id,
        frames=frames,
    )


def _goroutine_values(target: lldb.SBTarget, process: lldb.SBProcess,
                      info: LLGoTargetInfo, layout: Dict[str, Any],
                      include_dead: bool = False) -> List[LLGoGoroutineValue]:
    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size

    sched_addr = _symbol_load_address(target, layout["sched_symbol"])
    allg_ptr_sym = _symbol_load_address(target, layout["allg_ptr_symbol"])
    allg_len_sym = _symbol_load_address(target, layout["allg_len_symbol"])
    allg_boot_sym = _symbol_load_address(target, layout["allg_boot_symbol"])
    if sched_addr is None and allg_ptr_sym is None and allg_boot_sym is None:
        raise ValueError(
            "LLGo goroutine table is unavailable for this runtime.")

    g_addrs: List[int] = []
    seen = set()

    def add_g(addr: int) -> None:
        if addr and addr not in seen:
            seen.add(addr)
            g_addrs.append(addr)

    if sched_addr is not None:
        main_inited = _read_uint(
            process, sched_addr + offs["sched_main_inited"], 1, bo)
        if main_inited:
            add_g(sched_addr + offs["sched_main_g"])

    if allg_len_sym is not None:
        allg_len = _read_uint(process, allg_len_sym, 4, bo)
        if allg_len is None:
            raise ValueError("cannot read the LLGo goroutine table")
        if allg_len > LLGO_MAX_GOROUTINES:
            raise ValueError("LLGo goroutine table exceeds the safety limit")
        table_base = None
        if allg_ptr_sym is not None:
            table_base = _read_pointer(process, allg_ptr_sym, ps, bo)
        if not table_base and allg_boot_sym is not None:
            table_base = allg_boot_sym
        if table_base:
            for idx in range(allg_len):
                gp = _read_pointer(process, table_base + idx * ps, ps, bo)
                if gp:
                    add_g(gp)

    status_names = {
        int(k): str(v) for k, v in layout.get("status_names", {}).items()
    }
    wait_reasons = {
        int(k): str(v) for k, v in layout.get("wait_reason_names", {}).items()
    }
    values: List[LLGoGoroutineValue] = []
    for addr in g_addrs:
        entry = _read_one_g(
            target, process, addr, info, layout, status_names, wait_reasons)
        if entry is None:
            continue
        if not include_dead and entry.status in (0, 4):
            continue
        values.append(entry)
    values.sort(key=lambda item: item.goid)
    return values


def print_goroutines(debugger: lldb.SBDebugger, command: str,
                     result: lldb.SBCommandReturnObject,
                     _internal_dict: Dict[str, Any]) -> None:
    if not _require_supported_target(debugger, result):
        return
    arg = command.strip()
    if arg not in ("", "-a", "--all"):
        result.SetError("usage: llgo goroutines [-a]")
        return
    process = _stopped_process(debugger, result)
    if process is None:
        return
    target = debugger.GetSelectedTarget()
    info = inspect_target(target)
    layout = LLGO_GOROUTINE_LAYOUTS.get(info.runtime_layout_version)
    if layout is None:
        result.SetError("LLGo goroutine metadata is unavailable for this runtime.")
        return
    try:
        goroutines = _goroutine_values(
            target, process, info, layout, include_dead=bool(arg))
    except ValueError as error:
        result.SetError(str(error))
        return
    if not goroutines:
        result.AppendMessage("No live LLGo goroutines.")
        return
    lines = []
    for g in goroutines:
        state = g.status_name
        if g.wait_reason_name:
            state = f"{state}, {g.wait_reason_name}"
        m_str = str(g.m_id) if g.m_id is not None else "none"
        fn_str = g.fn_name or ("main" if g.is_main else "<unknown>")
        main_tag = " [main]" if g.is_main else ""
        lines.append(
            f"goroutine {g.goid} [{state}]{main_tag} "
            f"m={m_str} fn={fn_str} frames={len(g.frames)}"
        )
    result.AppendMessage("\n".join(lines))


def print_goroutine(debugger: lldb.SBDebugger, command: str,
                    result: lldb.SBCommandReturnObject,
                    _internal_dict: Dict[str, Any]) -> None:
    if not _require_supported_target(debugger, result):
        return
    match = re.fullmatch(r"\s*([0-9]+)\s+(?:bt|backtrace)\s*", command)
    if match is None:
        result.SetError("usage: llgo goroutine <id> bt")
        return
    process = _stopped_process(debugger, result)
    if process is None:
        return
    target = debugger.GetSelectedTarget()
    info = inspect_target(target)
    layout = LLGO_GOROUTINE_LAYOUTS.get(info.runtime_layout_version)
    if layout is None:
        result.SetError("LLGo goroutine metadata is unavailable for this runtime.")
        return
    try:
        goroutines = _goroutine_values(
            target, process, info, layout, include_dead=True)
    except ValueError as error:
        result.SetError(str(error))
        return
    goid = int(match.group(1))
    goroutine = next((item for item in goroutines if item.goid == goid), None)
    if goroutine is None:
        result.SetError(f"LLGo goroutine {goid} is not found.")
        return
    state = goroutine.status_name
    if goroutine.wait_reason_name:
        state = f"{state}, {goroutine.wait_reason_name}"
    lines = [f"goroutine {goid} [{state}] @0x{goroutine.address:x}:"]
    frames = list(reversed(goroutine.frames))
    for index, frame in enumerate(frames):
        lines.append(
            f"  frame #{index}: {frame.symbol} "
            f"(resume=0x{frame.resume:x} state={frame.state})"
        )
    if goroutine.fn_name or goroutine.fn_pc:
        fn_label = goroutine.fn_name or f"0x{goroutine.fn_pc:x}"
        lines.append(f"  entry: {fn_label}")
    elif not frames:
        lines.append("  <no suspended coroutine frames>")
    result.AppendMessage("\n".join(lines))


def _value_as_int(value: lldb.SBValue) -> Optional[int]:
    if not value or not value.IsValid():
        return None
    raw = value.GetValue()
    if raw is None:
        return None
    try:
        return int(raw, 0)
    except (TypeError, ValueError):
        error = value.GetError()
        if error and error.Fail():
            return None
        return value.GetValueAsUnsigned()


def _raw_value(value: lldb.SBValue) -> lldb.SBValue:
    if not value or not value.IsValid():
        return value
    raw = value.GetNonSyntheticValue()
    return raw if raw and raw.IsValid() else value


def _canonical_type_name(value: lldb.SBValue) -> str:
    value_type = _raw_value(value).GetType()
    while value_type and value_type.IsValid() and value_type.IsTypedefType():
        value_type = value_type.GetTypedefedType()
    return value_type.GetName() if value_type and value_type.IsValid() else ""


def _struct_field_names(value: lldb.SBValue) -> Tuple[str, ...]:
    value_type = _raw_value(value).GetType()
    while value_type and value_type.IsValid() and value_type.IsTypedefType():
        value_type = value_type.GetTypedefedType()
    if not value_type or not value_type.IsValid():
        return ()
    try:
        return tuple(
            value_type.GetFieldAtIndex(i).GetName()
            for i in range(value_type.GetNumberOfFields())
        )
    except (AttributeError, TypeError):
        return ()


def _matching_type_name(value: lldb.SBValue, pattern: str) -> str:
    value_type = _raw_value(value).GetType()
    while value_type and value_type.IsValid():
        name = value_type.GetName() or ""
        if re.fullmatch(pattern, name):
            return name
        if not value_type.IsTypedefType():
            return ""
        value_type = value_type.GetTypedefedType()
    return ""


def _matches_type_pattern(value: lldb.SBValue, pattern: str) -> bool:
    return bool(_matching_type_name(value, pattern))


def _runtime_context(
        value: lldb.SBValue
) -> Tuple[Optional[LLGoTargetInfo], Optional[Dict[str, Any]]]:
    if not value or not value.IsValid():
        return None, None
    info = inspect_target(value.GetTarget())
    if not info.supported or info.runtime_layout_version is None:
        return None, None
    return info, LLGO_RUNTIME_LAYOUTS.get(info.runtime_layout_version)


def _string_fields(value: lldb.SBValue,
                   layout: Dict[str, Any]) -> Optional[Tuple[lldb.SBValue, int]]:
    raw = _raw_value(value)
    spec = layout["string"]
    if _canonical_type_name(raw) != spec["type_name"]:
        return None
    data = raw.GetChildMemberWithName(spec["data"])
    length = _value_as_int(raw.GetChildMemberWithName(spec["length"]))
    if not data or not data.IsValid() or length is None or length < 0:
        return None
    return data, length


def _is_slice_value(raw: lldb.SBValue, layout: Dict[str, Any]) -> bool:
    spec = layout["slice"]
    if re.fullmatch(spec["type_pattern"], _canonical_type_name(raw)):
        return True
    expected = (spec["data"], spec["length"], spec["capacity"])
    if _struct_field_names(raw) == expected:
        data = raw.GetChildMemberWithName(spec["data"])
        return bool(data and data.IsValid() and data.GetType().IsPointerType())
    return False


def _slice_fields(value: lldb.SBValue,
                  layout: Dict[str, Any]) -> Optional[LLGoSliceValue]:
    raw = _raw_value(value)
    if not _is_slice_value(raw, layout):
        return None
    spec = layout["slice"]
    data = raw.GetChildMemberWithName(spec["data"])
    length = _value_as_int(raw.GetChildMemberWithName(spec["length"]))
    capacity = _value_as_int(raw.GetChildMemberWithName(spec["capacity"]))
    if (not data or not data.IsValid() or length is None or
            capacity is None or length < 0 or capacity < length):
        return None
    address = _value_as_int(data)
    element_type = data.GetType().GetPointeeType()
    if address is None or not element_type or not element_type.IsValid():
        return None
    return LLGoSliceValue(
        address=address,
        length=length,
        capacity=capacity,
        element_type=element_type,
        element_size=element_type.GetByteSize(),
    )


def _slice_element(value: lldb.SBValue, index: int,
                   fields: LLGoSliceValue) -> Optional[lldb.SBValue]:
    if index < 0 or index >= fields.length or fields.address == 0:
        return None
    element_address = fields.address + index * fields.element_size
    target = value.GetTarget()
    return target.CreateValueFromAddress(
        f"[{index}]", lldb.SBAddress(element_address, target),
        fields.element_type)


def _quote_go_bytes(value: bytes) -> str:
    escapes = {
        "\a": r"\a", "\b": r"\b", "\f": r"\f", "\n": r"\n",
        "\r": r"\r", "\t": r"\t", "\v": r"\v", '"': r'\"', "\\": r"\\",
    }
    quoted: List[str] = ['"']
    for char in value.decode("utf-8", errors="surrogateescape"):
        escaped = escapes.get(char)
        if escaped is not None:
            quoted.append(escaped)
            continue
        code = ord(char)
        if 0xDC80 <= code <= 0xDCFF:
            quoted.append(f"\\x{code - 0xDC00:02x}")
        elif char.isprintable():
            quoted.append(char)
        elif code <= 0xFF:
            quoted.append(f"\\x{code:02x}")
        elif code <= 0xFFFF:
            quoted.append(f"\\u{code:04x}")
        else:
            quoted.append(f"\\U{code:08x}")
    quoted.append('"')
    return "".join(quoted)


def _utf8_bounded_prefix(value: bytes, limit: int) -> bytes:
    prefix = value[:limit]
    if len(value) <= limit or limit == 0:
        return prefix
    start = limit - 1
    lower_bound = max(0, limit - 4)
    while start >= lower_bound and value[start] & 0xC0 == 0x80:
        start -= 1
    if start < lower_bound:
        return prefix
    lead = value[start]
    if 0xC2 <= lead <= 0xDF:
        seq_len = 2
    elif 0xE0 <= lead <= 0xEF:
        seq_len = 3
    elif 0xF0 <= lead <= 0xF4:
        seq_len = 4
    else:
        return prefix
    seq_end = start + seq_len
    if seq_end <= limit or seq_end > len(value):
        return prefix
    try:
        value[start:seq_end].decode("utf-8")
    except UnicodeDecodeError:
        return prefix
    return value[:start]


def _format_runtime_string(value: lldb.SBValue,
                           layout: Dict[str, Any]) -> Optional[str]:
    fields = _string_fields(value, layout)
    if fields is None:
        return None
    data, length = fields
    if length == 0:
        return '""'
    address = _value_as_int(data)
    process = value.GetProcess()
    if address is None or address == 0:
        return None
    display_length = min(length, LLGO_MAX_STRING_SUMMARY_BYTES)
    read_length = min(length, LLGO_MAX_STRING_SUMMARY_BYTES + 3)
    contents = _read_process_bytes(process, address, read_length)
    if contents is None:
        return None
    contents = _utf8_bounded_prefix(contents, display_length)
    summary = _quote_go_bytes(contents)
    return summary if display_length == length else summary + "..."


def string_summary(value: lldb.SBValue,
                   _internal_dict: Dict[str, Any]) -> Optional[str]:
    _, layout = _runtime_context(value)
    return _format_runtime_string(value, layout) if layout else None


def slice_summary(value: lldb.SBValue,
                  _internal_dict: Dict[str, Any]) -> Optional[str]:
    _, layout = _runtime_context(value)
    fields = _slice_fields(value, layout) if layout else None
    return f"len={fields.length} cap={fields.capacity}" if fields else None


def _resolve_reflect_off(target: lldb.SBTarget, process: lldb.SBProcess,
                         base_addr: int, off: Optional[int],
                         info: LLGoTargetInfo,
                         rt_layout: Dict[str, Any]) -> Optional[int]:
    if off is None or off == 0:
        return None
    dynamic_tag = int(rt_layout.get("reflect_off_dynamic_tag", 1 << 30))
    indir_tag = int(rt_layout.get("reflect_off_indir_tag", 1 << 29))
    if off > 0 and (off & dynamic_tag) != 0:
        idx = off & (dynamic_tag - 1)
        ptrs_addr = _symbol_load_address(
            target, rt_layout.get("reflect_off_ptrs_symbol", "runtime.reflectOffPtrs"))
        next_addr = _symbol_load_address(
            target, rt_layout.get("reflect_off_next_symbol", "runtime.reflectOffNext"))
        if ptrs_addr is None or next_addr is None or idx <= 0:
            return None
        limit = _read_uint(process, next_addr, 4, info.byte_order)
        table = _read_pointer(process, ptrs_addr, info.pointer_size, info.byte_order)
        if limit is None or not table or idx >= limit:
            return None
        return _read_pointer(
            process, table + idx * info.pointer_size,
            info.pointer_size, info.byte_order)
    if not base_addr:
        return None
    if off > 0 and (off & indir_tag) != 0:
        slot_off = off & (indir_tag - 1)
        return _read_pointer(
            process, base_addr + slot_off, info.pointer_size, info.byte_order)
    return base_addr + off


def _read_abi_name(process: lldb.SBProcess, address: int) -> Optional[str]:
    if not address:
        return None
    head = _read_process_bytes(process, address, 6)
    if head is None or len(head) < 2:
        return None
    length = 0
    shift = 0
    pos = 1
    while pos < len(head):
        byte_val = head[pos]
        length |= (byte_val & 0x7F) << shift
        pos += 1
        if (byte_val & 0x80) == 0:
            break
        shift += 7
        if shift > 28:
            return None
    if length < 0 or length > LLGO_MAX_TYPE_NAME_BYTES:
        return None
    if length == 0:
        return ""
    raw = _read_process_bytes(process, address + pos, length)
    return raw.decode("utf-8", errors="replace") if raw is not None else None


def _read_abi_type_header(process: lldb.SBProcess, address: int,
                          info: LLGoTargetInfo,
                          rt_layout: Dict[str, Any]) -> Optional[Dict[str, int]]:
    offs = _offsets_for(rt_layout, info.pointer_size)
    size = offs.get("size", 4 * info.pointer_size + 16)
    raw = _read_process_bytes(process, address, size)
    if raw is None or len(raw) < size:
        return None
    bo = info.byte_order
    ps = info.pointer_size
    tflag = raw[offs["tflag"]]
    kind_raw = raw[offs["kind"]]
    kind = kind_raw & int(rt_layout.get("kind_mask", 0x1F))
    str_off = int.from_bytes(raw[offs["str"]:offs["str"] + 4], bo, signed=True)
    size_val = int.from_bytes(
        raw[offs["size_field"]:offs["size_field"] + ps], bo, signed=False)
    return {
        "size": size_val, "tflag": tflag, "kind_raw": kind_raw,
        "kind": kind, "str_off": str_off,
    }


def _runtime_type_name(target: lldb.SBTarget, process: lldb.SBProcess,
                       address: int, info: LLGoTargetInfo,
                       layout: Dict[str, Any]) -> Optional[str]:
    rt_layout = layout["runtime_type"]
    hdr = _read_abi_type_header(process, address, info, rt_layout)
    if hdr is None:
        return None
    name_addr = _resolve_reflect_off(
        target, process, address, hdr["str_off"], info, rt_layout)
    if name_addr is None:
        return None
    name = _read_abi_name(process, name_addr)
    if name is None:
        return None
    extra_star = int(rt_layout.get("extra_star_flag", 2))
    if hdr["tflag"] & extra_star:
        if rt_layout.get("extra_star_strips_prefix", True):
            if name.startswith("*"):
                name = name[1:]
        else:
            name = "*" + name
    return name


def _is_interface_value(raw: lldb.SBValue, layout: Dict[str, Any]) -> bool:
    spec = layout["interface"]
    if re.fullmatch(spec["type_pattern"], _canonical_type_name(raw)):
        return True
    expected = (spec["tab"], spec["data"])
    if _struct_field_names(raw) == expected:
        tab = raw.GetChildMemberWithName(spec["tab"])
        data = raw.GetChildMemberWithName(spec["data"])
        return bool(tab and tab.IsValid() and data and data.IsValid() and
                    tab.GetType().IsPointerType() and
                    data.GetType().IsPointerType())
    return False


def _looks_like_itab(process: lldb.SBProcess, tab_address: int,
                     info: LLGoTargetInfo,
                     layout: Dict[str, Any]) -> Optional[int]:
    iface_offs = _offsets_for(layout["interface"], info.pointer_size)
    rt_layout = layout["runtime_type"]
    inter_ptr = _read_pointer(
        process, tab_address + iface_offs.get("itab_inter", 0),
        info.pointer_size, info.byte_order)
    type_ptr = _read_pointer(
        process, tab_address + iface_offs.get("itab_type", info.pointer_size),
        info.pointer_size, info.byte_order)
    if not inter_ptr or not type_ptr:
        return None
    inter_hdr = _read_abi_type_header(process, inter_ptr, info, rt_layout)
    if (inter_hdr is None or
            inter_hdr["kind"] != int(rt_layout.get("interface_kind", 20))):
        return None
    type_hdr = _read_abi_type_header(process, type_ptr, info, rt_layout)
    if (type_hdr is None or
            not (1 <= type_hdr["kind"] <= int(rt_layout.get("vector_kind", 27)))):
        return None
    return type_ptr


def interface_summary(value: lldb.SBValue,
                      _internal_dict: Dict[str, Any]) -> Optional[str]:
    info, layout = _runtime_context(value)
    if info is None or layout is None:
        return None
    raw = _raw_value(value)
    if not _is_interface_value(raw, layout):
        return None
    spec = layout["interface"]
    tab_address = _value_as_int(raw.GetChildMemberWithName(spec["tab"]))
    if tab_address is None:
        return None
    if tab_address == 0:
        return "nil"
    process = raw.GetProcess()
    name = _canonical_type_name(raw)
    empty_types = set(spec.get("empty_types", ("any", "interface{}", "interface")))
    type_address = tab_address
    if name not in ("any", "interface{}"):
        concrete = _looks_like_itab(process, tab_address, info, layout)
        if concrete is not None:
            type_address = concrete
        elif name not in empty_types:
            iface_offs = _offsets_for(spec, info.pointer_size)
            concrete = _read_pointer(
                process, tab_address + iface_offs.get("itab_type", info.pointer_size),
                info.pointer_size, info.byte_order)
            if not concrete:
                return None
            type_address = concrete
    type_name = _runtime_type_name(
        raw.GetTarget(), process, type_address, info, layout)
    return f"type={type_name}" if type_name else None


def function_summary(value: lldb.SBValue,
                     _internal_dict: Dict[str, Any]) -> Optional[str]:
    info, layout = _runtime_context(value)
    if info is None or layout is None:
        return None
    raw = _raw_value(value)
    spec = layout["function"]
    if not _matches_type_pattern(raw, spec["type_pattern"]):
        return None
    funcval_addr = _value_as_int(raw)
    if funcval_addr is None:
        return None
    if funcval_addr == 0:
        return "nil"
    code_offset = int(spec.get("code_offset", 0))
    code = _read_pointer(
        raw.GetProcess(), funcval_addr + code_offset,
        info.pointer_size, info.byte_order)
    if not code:
        return None
    name = _symbol_name(raw.GetTarget(), code) or f"0x{code:x}"
    if name.startswith("__llgo_stub."):
        name = name[len("__llgo_stub."):]
    bound_pattern = spec.get("bound_symbol_pattern")
    if (name.endswith(spec["bound_symbol_suffix"]) or
            (bound_pattern and re.search(bound_pattern, name))):
        return f"{name} (bound method)"
    if re.search(spec["closure_symbol_pattern"], name):
        return f"{name} (closure)"
    return name


def _parse_map_type_name(type_name: str) -> Tuple[Optional[str], Optional[str]]:
    if not type_name.startswith("map["):
        return None, None
    depth = 0
    for idx in range(3, len(type_name)):
        ch = type_name[idx]
        if ch == "[":
            depth += 1
        elif ch == "]":
            depth -= 1
            if depth == 0:
                return type_name[4:idx].strip(), type_name[idx + 1:].strip()
    return None, None


def _swissmap_header(process: lldb.SBProcess, map_addr: int,
                     info: LLGoTargetInfo,
                     layout: Dict[str, Any]) -> Optional[Dict[str, int]]:
    spec = layout["map"]
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    used = _read_uint(process, map_addr + offs["used"], 8, bo)
    dir_ptr = _read_pointer(process, map_addr + offs["dir_ptr"], ps, bo)
    dir_len = _read_int(process, map_addr + offs["dir_len"], ps, bo)
    if used is None or dir_ptr is None or dir_len is None or dir_len < 0:
        return None
    return {"used": used, "dir_ptr": dir_ptr, "dir_len": dir_len}


def _swissmap_groups(
        process: lldb.SBProcess, map_addr: int, info: LLGoTargetInfo,
        layout: Dict[str, Any]
) -> Tuple[Optional[Dict[str, int]], List[Tuple[int, int]]]:
    hdr = _swissmap_header(process, map_addr, info, layout)
    if hdr is None:
        return None, []
    if hdr["used"] == 0 or hdr["dir_ptr"] == 0:
        return hdr, []
    spec = layout["map"]
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size

    if hdr["dir_len"] == 0:
        return hdr, [(hdr["dir_ptr"], 1)]

    groups: List[Tuple[int, int]] = []
    seen_tables = set()
    dir_count = min(hdr["dir_len"], LLGO_MAX_CONTAINER_SCAN_GROUPS)
    for idx in range(dir_count):
        table_ptr = _read_pointer(process, hdr["dir_ptr"] + idx * ps, ps, bo)
        if not table_ptr or table_ptr in seen_tables:
            continue
        seen_tables.add(table_ptr)
        data_ptr = _read_pointer(
            process, table_ptr + offs["table_groups_data"], ps, bo)
        length_mask = _read_uint(
            process, table_ptr + offs["table_groups_length_mask"], 8, bo)
        if not data_ptr or length_mask is None:
            continue
        group_count = min(length_mask + 1, LLGO_MAX_CONTAINER_SCAN_GROUPS)
        groups.append((data_ptr, group_count))
    return hdr, groups


def _type_alignment(sb_type: Optional[lldb.SBType], ps: int, depth: int = 0) -> int:
    if not sb_type or not sb_type.IsValid() or depth > 16:
        return 1
    cur = sb_type
    for _ in range(16):
        if not cur or not cur.IsValid():
            return 1
        if cur.IsTypedefType():
            nxt = cur.GetTypedefedType()
            if not nxt or not nxt.IsValid() or nxt.GetName() == cur.GetName():
                break
            cur = nxt
            continue
        break
    if cur.IsPointerType():
        return ps
    if hasattr(cur, "IsArrayType") and cur.IsArrayType():
        elem = cur.GetArrayElementType()
        if elem and elem.IsValid():
            return _type_alignment(elem, ps, depth + 1)
    n_fields = cur.GetNumberOfFields()
    if n_fields > 0:
        best = 1
        for idx in range(n_fields):
            fld = cur.GetFieldAtIndex(idx)
            if fld and hasattr(fld, "GetType"):
                ft = fld.GetType()
                if ft and ft.IsValid():
                    best = max(best, _type_alignment(ft, ps, depth + 1))
        return min(ps, best)
    name = cur.GetName() or ""
    if name == "complex64":
        return min(ps, 4)
    sz = cur.GetByteSize()
    if sz <= 1:
        return 1
    return max(1, min(ps, sz))


def _swissmap_slot_layout(key_type: lldb.SBType, elem_type: lldb.SBType,
                          info: LLGoTargetInfo,
                          spec: Dict[str, Any]) -> Dict[str, Any]:
    ps = info.pointer_size
    max_key = int(spec.get("max_key_bytes", 128))
    max_elem = int(spec.get("max_elem_bytes", 128))
    key_size = key_type.GetByteSize()
    elem_size = elem_type.GetByteSize()
    indirect_key = key_size > max_key
    indirect_elem = elem_size > max_elem
    stored_key_sz = ps if indirect_key else key_size
    stored_elem_sz = ps if indirect_elem else elem_size
    key_align = ps if indirect_key else _type_alignment(key_type, ps)
    elem_align = ps if indirect_elem else _type_alignment(elem_type, ps)
    elem_off = _align_up(stored_key_sz, elem_align)
    slot_align = max(key_align, elem_align)
    raw_end = elem_off + stored_elem_sz
    if stored_elem_sz == 0 and elem_off > 0:
        raw_end += 1
    slot_size = _align_up(raw_end, slot_align)
    ctrl_size = int(spec.get("ctrl_size", 8))
    group_slots = int(spec.get("group_slots", 8))
    keys_off = _align_up(ctrl_size, slot_align)
    group_align = max(ps, slot_align)
    slots_total = group_slots * slot_size
    raw_group_end = keys_off + slots_total + (1 if slots_total == 0 else 0)
    group_size = _align_up(raw_group_end, group_align)
    return {
        "indirect_key": indirect_key,
        "indirect_elem": indirect_elem,
        "keys_off": keys_off,
        "elem_off": elem_off,
        "slot_size": slot_size,
        "group_size": group_size,
        "group_slots": group_slots,
        "ctrl_size": ctrl_size,
    }


def map_summary(value: lldb.SBValue,
                _internal_dict: Dict[str, Any]) -> Optional[str]:
    info, layout = _runtime_context(value)
    if info is None or layout is None:
        return None
    raw = _raw_value(value)
    if not _matches_type_pattern(raw, layout["map"]["type_pattern"]):
        return None
    address = _value_as_int(raw)
    if address is None:
        return None
    if address == 0:
        return "nil"
    hdr = _swissmap_header(raw.GetProcess(), address, info, layout)
    return f"len={hdr['used']}" if hdr is not None else None


def _container_descriptor_field_type(
        sb_type: Optional[lldb.SBType],
        field_name: str) -> Optional[lldb.SBType]:
    cur = sb_type
    for _ in range(16):
        if not cur or not cur.IsValid():
            return None
        if cur.IsTypedefType():
            nxt = cur.GetTypedefedType()
            if not nxt or not nxt.IsValid() or nxt.GetName() == cur.GetName():
                break
            cur = nxt
            continue
        break
    if not cur or not cur.IsValid() or not cur.IsPointerType():
        return None
    pt = cur.GetPointeeType()
    if not pt or not pt.IsValid() or pt.GetNumberOfFields() == 0:
        return None
    for idx in range(pt.GetNumberOfFields()):
        fld = pt.GetFieldAtIndex(idx)
        if not fld or fld.GetName() != field_name or not hasattr(fld, "GetType"):
            continue
        ft = fld.GetType()
        if not ft or not ft.IsValid():
            return None
        if ft.IsPointerType():
            elem = ft.GetPointeeType()
            if elem and elem.IsValid() and elem.GetName() != "void":
                return elem
            return None
        return ft
    return None


def _find_go_type(target: lldb.SBTarget,
                  type_name: Optional[str]) -> Optional[lldb.SBType]:
    if not type_name:
        return None
    found = target.FindFirstType(type_name)
    if found and found.IsValid():
        return found
    if type_name.startswith("*"):
        inner = _find_go_type(target, type_name[1:].strip())
        if inner and inner.IsValid():
            return inner.GetPointerType()
    return None


def _map_entries(value: lldb.SBValue, info: LLGoTargetInfo,
                 layout: Dict[str, Any],
                 max_entries: int) -> Optional[List[lldb.SBValue]]:
    raw = _raw_value(value)
    if not _matches_type_pattern(raw, layout["map"]["type_pattern"]):
        return None
    address = _value_as_int(raw)
    if not address:
        return []
    target = raw.GetTarget()
    key_type = _container_descriptor_field_type(raw.GetType(), "key")
    elem_type = _container_descriptor_field_type(raw.GetType(), "elem")
    if (not key_type or not key_type.IsValid() or
            not elem_type or not elem_type.IsValid()):
        map_type_name = _matching_type_name(raw, layout["map"]["type_pattern"])
        key_name, elem_name = _parse_map_type_name(map_type_name)
        if not key_name or not elem_name:
            return None
        if not key_type or not key_type.IsValid():
            key_type = _find_go_type(target, key_name)
        if not elem_type or not elem_type.IsValid():
            elem_type = _find_go_type(target, elem_name)
    if (not key_type or not key_type.IsValid() or
            not elem_type or not elem_type.IsValid()):
        return None
    process = raw.GetProcess()
    spec = layout["map"]
    hdr, group_runs = _swissmap_groups(process, address, info, layout)
    if hdr is None:
        return None
    if hdr["used"] == 0:
        return []
    slot_layout = _swissmap_slot_layout(key_type, elem_type, info, spec)
    occupied_mask = int(spec.get("ctrl_occupied_mask", 0x80))
    entries: List[lldb.SBValue] = []
    limit = min(hdr["used"], max_entries)
    for base_addr, group_count in group_runs:
        for gidx in range(group_count):
            group_addr = base_addr + gidx * slot_layout["group_size"]
            ctrl = _read_process_bytes(process, group_addr, slot_layout["ctrl_size"])
            if ctrl is None:
                return entries
            for sidx in range(slot_layout["group_slots"]):
                if (ctrl[sidx] & occupied_mask) != 0:
                    continue
                slot_addr = (group_addr + slot_layout["keys_off"] +
                             sidx * slot_layout["slot_size"])
                k_addr = slot_addr
                e_addr = slot_addr + slot_layout["elem_off"]
                if slot_layout["indirect_key"]:
                    k_addr = _read_pointer(
                        process, k_addr, info.pointer_size, info.byte_order)
                    if not k_addr:
                        continue
                if slot_layout["indirect_elem"]:
                    e_addr = _read_pointer(
                        process, e_addr, info.pointer_size, info.byte_order)
                    if not e_addr:
                        continue
                pair_idx = len(entries) // 2
                k_val = target.CreateValueFromAddress(
                    f"key[{pair_idx}]", lldb.SBAddress(k_addr, target), key_type)
                e_val = target.CreateValueFromAddress(
                    f"value[{pair_idx}]", lldb.SBAddress(e_addr, target), elem_type)
                if not k_val or not k_val.IsValid() or not e_val or not e_val.IsValid():
                    return entries
                entries.extend((k_val, e_val))
                if len(entries) >= limit * 2:
                    return entries
    return entries


def _parse_chan_elem_name(type_name: str) -> Optional[str]:
    for prefix in ("chan<- ", "<-chan ", "chan "):
        if type_name.startswith(prefix):
            return type_name[len(prefix):].strip()
    return None


def _channel_fields(value: lldb.SBValue, info: LLGoTargetInfo,
                    layout: Dict[str, Any]) -> Optional[LLGoChannelValue]:
    raw = _raw_value(value)
    spec = layout["channel"]
    if not _matches_type_pattern(raw, spec["type_pattern"]):
        return None
    address = _value_as_int(raw)
    if not address:
        return None
    process = raw.GetProcess()
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    qcount = _read_uint(process, address + offs["qcount"], 4, bo)
    buf = _read_pointer(process, address + offs["buf"], ps, bo)
    elem_size = _read_uint(process, address + offs["elem_size"], ps, bo)
    cap = _read_int(process, address + offs["cap"], ps, bo)
    recv_idx = _read_int(process, address + offs["recv_idx"], ps, bo)
    closed = _read_uint(process, address + offs["closed"], 1, bo)
    closed_flag = _read_uint(process, address + offs["closed_flag"], 4, bo)
    if (qcount is None or buf is None or elem_size is None or cap is None or
            recv_idx is None or closed is None or closed_flag is None):
        return None
    if (cap < 0 or qcount > cap or
            (cap > 0 and (recv_idx < 0 or recv_idx >= cap)) or
            (qcount > 0 and elem_size > 0 and buf == 0)):
        return None
    elem_type = _container_descriptor_field_type(raw.GetType(), "elem")
    if not elem_type or not elem_type.IsValid():
        chan_type_name = _matching_type_name(raw, spec["type_pattern"])
        elem_name = _parse_chan_elem_name(chan_type_name)
        elem_type = _find_go_type(raw.GetTarget(), elem_name) if elem_name else None
    return LLGoChannelValue(
        length=qcount,
        capacity=cap,
        buffer=buf,
        receive_index=recv_idx,
        closed=(closed != 0) or (closed_flag != 0),
        element_type=elem_type,
        element_size=elem_size,
    )


def channel_summary(value: lldb.SBValue,
                    _internal_dict: Dict[str, Any]) -> Optional[str]:
    info, layout = _runtime_context(value)
    if info is None or layout is None:
        return None
    raw = _raw_value(value)
    if not _matches_type_pattern(raw, layout["channel"]["type_pattern"]):
        return None
    address = _value_as_int(raw)
    if address is None:
        return None
    if address == 0:
        return "nil"
    fields = _channel_fields(raw, info, layout)
    if fields is None:
        return None
    suffix = " closed" if fields.closed else ""
    return f"len={fields.length} cap={fields.capacity}{suffix}"


class MapSyntheticProvider:
    def __init__(self, value: lldb.SBValue,
                 _internal_dict: Dict[str, Any]) -> None:
        self.value = value
        self.raw = _raw_value(value)
        self.info, self.layout = _runtime_context(self.raw)
        self.entries: Optional[List[lldb.SBValue]] = None
        self.update()

    def update(self) -> bool:
        self.raw = _raw_value(self.value)
        self.info, self.layout = _runtime_context(self.raw)
        self.entries = (_map_entries(
            self.raw, self.info, self.layout, LLGO_DEFAULT_MAX_CHILDREN // 2)
            if self.info and self.layout else None)
        return False

    def num_children(self, max_children: Optional[int] = None) -> int:
        count = (len(self.entries) if self.entries is not None
                 else self.raw.GetNumChildren())
        if max_children is not None and max_children >= 0:
            count = min(count, max_children)
        return count

    def get_child_at_index(self, index: int) -> Optional[lldb.SBValue]:
        if self.entries is None:
            return self.raw.GetChildAtIndex(index)
        return self.entries[index] if 0 <= index < len(self.entries) else None

    def get_child_index(self, name: str) -> int:
        if self.entries is None:
            return -1
        for index, child in enumerate(self.entries):
            if child.GetName() == name:
                return index
        return -1

    def has_children(self) -> bool:
        return self.num_children() != 0


class ChannelSyntheticProvider:
    def __init__(self, value: lldb.SBValue,
                 _internal_dict: Dict[str, Any]) -> None:
        self.value = value
        self.raw = _raw_value(value)
        self.info, self.layout = _runtime_context(self.raw)
        self.fields: Optional[LLGoChannelValue] = None
        self.update()

    def update(self) -> bool:
        self.raw = _raw_value(self.value)
        self.info, self.layout = _runtime_context(self.raw)
        self.fields = (_channel_fields(self.raw, self.info, self.layout)
                       if self.info and self.layout else None)
        return False

    def num_children(self, max_children: Optional[int] = None) -> int:
        count = (self.fields.length if self.fields is not None
                 else self.raw.GetNumChildren())
        if max_children is not None and max_children >= 0:
            count = min(count, max_children)
        return count

    def get_child_at_index(self, index: int) -> Optional[lldb.SBValue]:
        if self.fields is None:
            return self.raw.GetChildAtIndex(index)
        if (index < 0 or index >= self.fields.length or
                self.fields.capacity == 0 or self.fields.buffer == 0 or
                not self.fields.element_type or
                not self.fields.element_type.IsValid()):
            return None
        slot = (self.fields.receive_index + index) % self.fields.capacity
        address = self.fields.buffer + slot * self.fields.element_size
        target = self.raw.GetTarget()
        return target.CreateValueFromAddress(
            f"[{index}]", lldb.SBAddress(address, target),
            self.fields.element_type)

    def get_child_index(self, name: str) -> int:
        if self.fields is None:
            return -1
        match = re.fullmatch(r"\[([0-9]+)\]", name or "")
        if match is None:
            return -1
        index = int(match.group(1))
        return index if index < self.num_children() else -1

    def has_children(self) -> bool:
        return self.num_children() != 0


class SliceSyntheticProvider:
    def __init__(self, value: lldb.SBValue,
                 _internal_dict: Dict[str, Any]) -> None:
        self.value = value
        self.raw = _raw_value(value)
        _, self.layout = _runtime_context(self.raw)
        self.fields: Optional[LLGoSliceValue] = None
        self.update()

    def update(self) -> bool:
        self.raw = _raw_value(self.value)
        _, self.layout = _runtime_context(self.raw)
        self.fields = (_slice_fields(self.raw, self.layout)
                       if self.layout else None)
        return False

    def num_children(self, max_children: Optional[int] = None) -> int:
        count = (self.fields.length if self.fields is not None
                 else self.raw.GetNumChildren())
        if max_children is not None and max_children >= 0:
            count = min(count, max_children)
        return count

    def get_child_at_index(self, index: int) -> Optional[lldb.SBValue]:
        if self.fields is None:
            return self.raw.GetChildAtIndex(index)
        return _slice_element(self.raw, index, self.fields)

    def get_child_index(self, name: str) -> int:
        if self.fields is None:
            for index in range(self.raw.GetNumChildren()):
                if self.raw.GetChildAtIndex(index).GetName() == name:
                    return index
            return -1
        match = re.fullmatch(r"\[([0-9]+)\]", name or "")
        if match is None:
            return -1
        index = int(match.group(1))
        return index if index < self.num_children() else -1

    def has_children(self) -> bool:
        return self.num_children() != 0


def get_indexed_value(value: lldb.SBValue,
                      index: int) -> Optional[lldb.SBValue]:
    if not value or not value.IsValid():
        return None
    if value.GetType().IsArrayType():
        return value.GetChildAtIndex(index)
    _, layout = _runtime_context(value)
    fields = _slice_fields(value, layout) if layout else None
    return _slice_element(value, index, fields) if fields else None


def find_variable(frame: lldb.SBFrame, name: str) -> lldb.SBValue:
    value = frame.FindVariable(name)
    if value and value.IsValid():
        return value
    target = frame.GetThread().GetProcess().GetTarget()
    return target.FindFirstGlobalVariable(name)


def evaluate_expression(frame: lldb.SBFrame,
                        expression: str) -> Optional[lldb.SBValue]:
    parts = re.findall(r"\*|\w+|\(|\)|\[.*?\]|\.", expression)
    if not parts or "".join(parts) != re.sub(r"\s+", "", expression):
        return None

    def evaluate_part(i: int) -> Tuple[Optional[lldb.SBValue], int]:
        value: Optional[lldb.SBValue] = None
        while i < len(parts):
            part = parts[i]
            if part == "*":
                sub_value, i = evaluate_part(i + 1)
                if sub_value and sub_value.IsValid():
                    value = sub_value.Dereference()
                else:
                    return None, i
            elif part == "(":
                depth = 1
                j = i + 1
                while j < len(parts) and depth > 0:
                    if parts[j] == "(":
                        depth += 1
                    elif parts[j] == ")":
                        depth -= 1
                    j += 1
                if depth != 0:
                    return None, j
                value, i = evaluate_part(i + 1)
                i = j - 1
            elif part == ")":
                return value, i + 1
            elif part == ".":
                if i + 1 >= len(parts) or not re.fullmatch(r"\w+", parts[i + 1]):
                    return None, i + 1
                if value is None:
                    value = find_variable(frame, parts[i + 1])
                else:
                    value = value.GetChildMemberWithName(parts[i + 1])
                i += 2
            elif part.startswith("["):
                try:
                    index = int(part[1:-1])
                except ValueError:
                    return None, i + 1
                value = get_indexed_value(value, index)
                i += 1
            else:
                if value is None:
                    value = find_variable(frame, part)
                else:
                    value = value.GetChildMemberWithName(part)
                i += 1
            if not value or not value.IsValid():
                return None, i
        return value, i

    value, _ = evaluate_part(0)
    return value


def print_go_expression(debugger: lldb.SBDebugger, command: str,
                        result: lldb.SBCommandReturnObject,
                        _internal_dict: Dict[str, Any]) -> None:
    if not _require_supported_target(debugger, result):
        return
    frame = _selected_stopped_frame(debugger, result)
    if frame is None:
        return
    value = evaluate_expression(frame, command)
    if value and value.IsValid():
        try:
            result.AppendMessage(format_value(value, debugger))
        except (IndexError, TypeError, ValueError) as error:
            result.SetError(f"Unable to format expression {command!r}: {error}")
    else:
        result.SetError(f"Error: Unable to evaluate expression '{command}'")


def print_all_variables(debugger: lldb.SBDebugger, _command: str,
                        result: lldb.SBCommandReturnObject,
                        _internal_dict: Dict[str, Any]) -> None:
    if not _require_supported_target(debugger, result):
        return
    frame = _selected_stopped_frame(debugger, result)
    if frame is None:
        return
    variables = frame.GetVariables(True, True, True, True)
    output: List[str] = []
    try:
        for var in variables:
            type_name = go_type_name(var.GetType())
            formatted = format_value(var, debugger, include_type=False, indent=0)
            output.append(f"var {var.GetName()} {type_name} = {formatted}")
    except (IndexError, TypeError, ValueError) as error:
        result.SetError(f"Unable to format LLGo variables: {error}")
        return
    result.AppendMessage("\n".join(output))


def format_value(var: lldb.SBValue, debugger: lldb.SBDebugger,
                 include_type: bool = True, indent: int = 0) -> str:
    if not var.IsValid():
        return "<variable not available>"
    var_type = var.GetType()
    type_class = var_type.GetTypeClass()
    type_name = go_type_name(var_type)
    original_type_name = type_name
    while var_type.IsTypedefType():
        var_type = var_type.GetTypedefedType()
        type_name = go_type_name(var_type)
        type_class = var_type.GetTypeClass()

    if var_type.IsPointerType():
        _, layout = _runtime_context(var)
        if (layout and
                (_matches_type_pattern(var, layout["map"]["type_pattern"]) or
                 _matches_type_pattern(var, layout["channel"]["type_pattern"]) or
                 _matches_type_pattern(var, layout["function"]["type_pattern"]))):
            summary = var.GetSummary()
            if summary is not None:
                return summary
        return format_pointer(var, debugger, indent, original_type_name)

    if type_name.startswith("[]"):
        return format_slice(var, debugger, indent)
    if var_type.IsArrayType():
        return format_array(var, debugger, indent)
    if type_name == "string":
        return format_string(var)
    if type_class in (lldb.eTypeClassStruct, lldb.eTypeClassClass):
        summary = var.GetSummary()
        if summary is not None:
            return summary
        return format_struct(var, debugger, include_type, indent, original_type_name)
    value = var.GetValue()
    summary = var.GetSummary()
    if value is not None:
        return str(value)
    if summary is not None:
        return summary
    return "<variable not available>"


def format_slice(var: lldb.SBValue, debugger: lldb.SBDebugger,
                 indent: int) -> str:
    _, layout = _runtime_context(var)
    fields = _slice_fields(var, layout) if layout else None
    if fields is None:
        return "<variable not available>"
    elements: List[str] = []
    indent_str = "  " * indent
    next_indent_str = "  " * (indent + 1)
    values = lldb.SBDebugger.GetInternalVariableValue(
        "target.max-children-count", debugger.GetInstanceName())
    max_children = LLGO_DEFAULT_MAX_CHILDREN
    if values.GetSize() != 0:
        try:
            max_children = max(0, int(values.GetStringAtIndex(0), 0))
        except (TypeError, ValueError):
            pass
    displayed = min(fields.length, max_children)
    for i in range(displayed):
        element = _slice_element(var, i, fields)
        if element is None or not element.IsValid():
            return "<variable not available>"
        elements.append(format_value(element, debugger, include_type=False, indent=indent + 1))
    if displayed < fields.length:
        elements.append(f"... ({fields.length - displayed} more)")
    type_name = var.GetType().GetName()
    if len(elements) > 5:
        return (f"{type_name}{{\n{next_indent_str}" +
                f",\n{next_indent_str}".join(elements) + f"\n{indent_str}}}")
    return f"{type_name}{{{', '.join(elements)}}}"


def format_array(var: lldb.SBValue, debugger: lldb.SBDebugger,
                 indent: int) -> str:
    elements: List[str] = []
    indent_str = "  " * indent
    next_indent_str = "  " * (indent + 1)
    for i in range(var.GetNumChildren()):
        elements.append(format_value(
            var.GetChildAtIndex(i), debugger, include_type=False, indent=indent + 1))
    array_size = var.GetNumChildren()
    element_type = go_type_name(var.GetType().GetArrayElementType())
    type_name = f"[{array_size}]{element_type}"
    if len(elements) > 5:
        return (f"{type_name}{{\n{next_indent_str}" +
                f",\n{next_indent_str}".join(elements) + f"\n{indent_str}}}")
    return f"{type_name}{{{', '.join(elements)}}}"


def format_string(var: lldb.SBValue) -> str:
    _, layout = _runtime_context(var)
    value = _format_runtime_string(var, layout) if layout else None
    return value if value is not None else "<variable not available>"


def format_struct(var: lldb.SBValue, debugger: lldb.SBDebugger,
                  include_type: bool = True, indent: int = 0,
                  type_name: str = "") -> str:
    children: List[str] = []
    indent_str = "  " * indent
    next_indent_str = "  " * (indent + 1)
    for i in range(var.GetNumChildren()):
        child = var.GetChildAtIndex(i)
        child_value = format_value(
            child, debugger, include_type=False, indent=indent + 1)
        children.append(f"{child.GetName()} = {child_value}")
    if len(children) > 5:
        body = "{\n" + ",\n".join(
            f"{next_indent_str}{child}" for child in children) + f"\n{indent_str}}}"
    else:
        body = f"{{{', '.join(children)}}}"
    return f"{type_name}{body}" if include_type else body


def format_pointer(var: lldb.SBValue, _debugger: lldb.SBDebugger,
                   _indent: int, _type_name: str) -> str:
    if not var.IsValid() or var.GetValueAsUnsigned() == 0:
        return "<variable not available>"
    return var.GetValue()


TYPE_NAME_MAPPING: Dict[str, str] = {
    "long": "int",
    "void": "unsafe.Pointer",
    "char": "byte",
    "short": "int16",
    "int": "int32",
    "long long": "int64",
    "unsigned char": "uint8",
    "unsigned short": "uint16",
    "unsigned int": "uint32",
    "unsigned long": "uint",
    "unsigned long long": "uint64",
    "float": "float32",
    "double": "float64",
}
TYPE_NAMES_BY_LENGTH = sorted(TYPE_NAME_MAPPING, key=len, reverse=True)


def map_type_name(type_name: Optional[str]) -> str:
    if not type_name:
        return ""
    if type_name.endswith("*"):
        base_type = type_name[:-1].strip()
        return f"*{map_type_name(base_type)}"
    for c_type in TYPE_NAMES_BY_LENGTH:
        if type_name.startswith(c_type):
            return type_name.replace(c_type, TYPE_NAME_MAPPING[c_type], 1)
    return type_name


def go_type_name(value_type: lldb.SBType) -> str:
    if value_type.IsPointerType():
        return f"*{go_type_name(value_type.GetPointeeType())}"
    if value_type.IsTypedefType():
        return value_type.GetName()
    return map_type_name(value_type.GetName())
