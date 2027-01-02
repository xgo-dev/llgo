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

"""GDB presentation adapter for the versioned LLGo debugger ABI (v3 runtime)."""

import json
from pathlib import Path
import re
import sys

import gdb


LLGO_DEBUGGER_MARKER_PREFIX = "__llgo_debugger_marker_v"
LLGO_DEBUGGER_SCHEMA_FILENAME = "llgo_debugger_schema_v1.json"
LLGO_MAX_STRING_SUMMARY_BYTES = 256
LLGO_MAX_TYPE_NAME_BYTES = 4096
LLGO_MAX_CONTAINER_SCAN_GROUPS = 65536
LLGO_MAX_GOROUTINES = 65536
LLGO_MAX_STACK_FRAMES = 256


def _load_schema():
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


LLGO_DEBUGGER_SCHEMA, LLGO_DEBUGGER_SCHEMA_ERROR = _load_schema()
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
LLGO_RUNTIME_LAYOUTS = {
    int(version): layout
    for version, layout in LLGO_DEBUGGER_SCHEMA.get(
        "runtime_layouts", {}).items()
    if isinstance(layout, dict)
}
_TARGET_INFO_CACHE = {}
_GOROUTINES_CACHE = {}


class TargetInfo:
    def __init__(self, marker_versions=(), schema_version=None,
                 runtime_layout_version=None, architecture="",
                 pointer_size=0, byte_order="unknown", record_version=None,
                 llgo_abi_version=None, compatibility_error=None):
        self.marker_versions = marker_versions
        self.schema_version = schema_version
        self.runtime_layout_version = runtime_layout_version
        self.architecture = architecture
        self.pointer_size = pointer_size
        self.byte_order = byte_order
        self.record_version = record_version
        self.llgo_abi_version = llgo_abi_version
        self.compatibility_error = compatibility_error

    @property
    def supported(self):
        return (
            self.schema_version is not None and
            self.runtime_layout_version in LLGO_RUNTIME_LAYOUTS and
            self.compatibility_error is None
        )


def _symbol_address(name):
    try:
        output = gdb.execute(f"info address {name}", to_string=True)
    except gdb.error:
        return None
    match = re.search(r"\bat (?:address )?(0x[0-9a-fA-F]+)\b", output)
    return int(match.group(1), 16) if match else None


def _marker_versions(probe_known=True):
    versions = set()
    try:
        output = gdb.execute(
            f"info variables {LLGO_DEBUGGER_MARKER_PREFIX}", to_string=True)
    except gdb.error:
        output = ""
    pattern = re.compile(
        rf"\b{re.escape(LLGO_DEBUGGER_MARKER_PREFIX)}([0-9]+)\b")
    versions.update(int(match.group(1)) for match in pattern.finditer(output))
    if probe_known:
        known_versions = {1}
        known_versions.update(schema[0] for schema in LLGO_DEBUGGER_SCHEMAS.values())
        for version in sorted(known_versions - versions):
            if _symbol_address(
                    f"{LLGO_DEBUGGER_MARKER_PREFIX}{version}") is not None:
                versions.add(version)
    return tuple(sorted(versions))


def _record_field(raw, name):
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


def _read_debugger_record():
    if not LLGO_DEBUGGER_RECORD_SYMBOL or LLGO_DEBUGGER_RECORD_SIZE <= 0:
        return None
    address = _symbol_address(LLGO_DEBUGGER_RECORD_SYMBOL)
    if address is None:
        return None
    try:
        memory = gdb.selected_inferior().read_memory(
            address, LLGO_DEBUGGER_RECORD_SIZE)
        return memory.tobytes()
    except (gdb.error, ValueError):
        return None


def _decode_debugger_record(raw):
    if len(raw) != LLGO_DEBUGGER_RECORD_SIZE:
        return None, "incorrectly sized native record"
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
    return values, None


def _target_byte_order():
    try:
        output = gdb.execute("show endian", to_string=True).lower()
    except gdb.error:
        return "unknown"
    if "little endian" in output:
        return "little"
    if "big endian" in output:
        return "big"
    return "unknown"


def _target_cache_key():
    try:
        objfiles = tuple(objfile.filename or "" for objfile in gdb.objfiles())
        inferior = gdb.selected_inferior()
        architecture = inferior.architecture().name()
        pid = inferior.pid
    except (gdb.error, AttributeError):
        return ()
    return objfiles, architecture, inferior.num, pid


def inspect_target():
    key = _target_cache_key()
    cached = _TARGET_INFO_CACHE.get(key)
    if cached is not None:
        return cached

    raw_record = _read_debugger_record()
    marker_versions = _marker_versions(probe_known=raw_record is None)
    schema_version = None
    runtime_layout_version = None
    llgo_abi_version = None
    record_version = None
    compatibility_error = None
    try:
        pointer_size = gdb.lookup_type("void").pointer().sizeof
        architecture = gdb.selected_inferior().architecture().name()
    except (gdb.error, AttributeError):
        pointer_size = 0
        architecture = ""
    byte_order = _target_byte_order()

    if raw_record is not None:
        record, compatibility_error = _decode_debugger_record(raw_record)
        if record is not None:
            record_version = record["record_version"]
            schema_version = record["schema_version"]
            runtime_layout_version = record["runtime_layout_version"]
            llgo_abi_version = record["llgo_abi_version"]
            record_byte_order = LLGO_BYTE_ORDERS.get(record["byte_order"])
            expected = (
                int(_RECORD_SCHEMA.get("version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("schema_version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("runtime_layout_version", 0)),
                int(LLGO_DEBUGGER_SCHEMA.get("llgo_abi_version", 0)),
            )
            actual = (
                record_version, schema_version, runtime_layout_version,
                llgo_abi_version,
            )
            if actual != expected:
                compatibility_error = (
                    "unsupported record/schema/runtime/ABI versions "
                    f"{actual}, want {expected}")
            elif record["pointer_size"] != pointer_size:
                compatibility_error = (
                    f"record pointer size {record['pointer_size']} does not "
                    f"match target pointer size {pointer_size}")
            elif record_byte_order != byte_order:
                compatibility_error = (
                    f"record byte order "
                    f"{record_byte_order or record['byte_order']} does not "
                    f"match target byte order {byte_order}")
            elif marker_versions and marker_versions != (schema_version,):
                compatibility_error = (
                    f"record schema v{schema_version} conflicts with legacy "
                    f"marker version(s) {marker_versions}")

    if raw_record is None and len(marker_versions) == 1:
        candidate = marker_versions[0]
        for supported in LLGO_DEBUGGER_SCHEMAS.values():
            if candidate == supported[0]:
                schema_version = supported[0]
                runtime_layout_version = supported[1]
                llgo_abi_version = supported[2]
                break

    if ((marker_versions or raw_record is not None) and
            not LLGO_DEBUGGER_SCHEMA and compatibility_error is None):
        compatibility_error = (
            "debugger schema could not be loaded: " +
            (LLGO_DEBUGGER_SCHEMA_ERROR or "unknown error"))

    info = TargetInfo(
        marker_versions=marker_versions,
        schema_version=schema_version,
        runtime_layout_version=runtime_layout_version,
        architecture=architecture,
        pointer_size=pointer_size,
        byte_order=byte_order,
        record_version=record_version,
        llgo_abi_version=llgo_abi_version,
        compatibility_error=compatibility_error,
    )
    _TARGET_INFO_CACHE[key] = info
    return info


def target_status(info):
    if not info.marker_versions and info.record_version is None:
        return "Not an LLGo target; raw GDB debugging remains available."
    if info.compatibility_error:
        return (
            f"Unsupported LLGo debugger ABI: {info.compatibility_error}; "
            "raw GDB debugging remains available."
        )
    if not info.supported:
        versions = ", ".join(f"v{version}" for version in info.marker_versions)
        return (
            f"Unsupported LLGo debugger marker version(s): {versions}; "
            "raw GDB debugging remains available."
        )
    abi = (f"LLGo ABI v{info.llgo_abi_version}; "
           if info.llgo_abi_version is not None else "")
    return (
        f"LLGo debugger schema v{info.schema_version} "
        f"(runtime layout v{info.runtime_layout_version}); "
        f"{abi}target {info.architecture}; "
        f"pointer size {info.pointer_size}; byte order {info.byte_order}."
    )


def _require_supported_target():
    info = inspect_target()
    if not info.supported:
        raise gdb.GdbError(target_status(info))
    return info


def _layout_for_value(_value=None):
    info = inspect_target()
    return (LLGO_RUNTIME_LAYOUTS.get(info.runtime_layout_version)
            if info.supported else None)


def _offsets_for(section, pointer_size):
    key = "offsets_64" if pointer_size == 8 else "offsets_32"
    return section.get(key, {})


def _read_bytes(address, size):
    if not address or size <= 0:
        return None
    try:
        return gdb.selected_inferior().read_memory(address, size).tobytes()
    except (gdb.error, ValueError):
        return None


def _read_uint(address, size, byte_order):
    if byte_order not in ("little", "big") or size not in (1, 2, 4, 8):
        return None
    raw = _read_bytes(address, size)
    return int.from_bytes(raw, byte_order, signed=False) if raw is not None else None


def _read_int(address, size, byte_order):
    if byte_order not in ("little", "big") or size not in (1, 2, 4, 8):
        return None
    raw = _read_bytes(address, size)
    return int.from_bytes(raw, byte_order, signed=True) if raw is not None else None


def _read_pointer(address, pointer_size, byte_order):
    if byte_order not in ("little", "big") or pointer_size not in (4, 8):
        return None
    return _read_uint(address, pointer_size, byte_order)


def _raw_value(value):
    try:
        ref_codes = (
            getattr(gdb, "TYPE_CODE_REF", -1),
            getattr(gdb, "TYPE_CODE_RVALUE_REF", -2),
        )
        while value.type.code in ref_codes:
            value = value.referenced_value()
    except (gdb.error, AttributeError):
        pass
    return value


def _canonical_type_name(value):
    try:
        value_type = value.type.strip_typedefs()
    except (gdb.error, AttributeError):
        value_type = value.type
    name = str(value_type)
    return name[len("struct "):] if name.startswith("struct ") else name


def _pointer_target_name(value):
    try:
        value_type = value.type.strip_typedefs()
        if value_type.code != getattr(gdb, "TYPE_CODE_PTR", -1):
            return ""
        name = str(value_type.target().strip_typedefs())
    except (gdb.error, AttributeError):
        return ""
    return name[len("struct "):] if name.startswith("struct ") else name


def _struct_field_names(value):
    try:
        value_type = value.type.strip_typedefs()
        if value_type.code != getattr(gdb, "TYPE_CODE_STRUCT", -1):
            return ()
        return tuple(field.name for field in value_type.fields())
    except (gdb.error, AttributeError):
        return ()


def _field(value, name):
    try:
        return value[name]
    except (gdb.error, KeyError, TypeError):
        return None


def _value_as_int(value):
    if value is None:
        return None
    try:
        return int(value)
    except (gdb.error, ValueError, TypeError):
        return None


def _lookup_type(name):
    for candidate in (name, "struct " + name):
        try:
            return gdb.lookup_type(candidate)
        except gdb.error:
            pass
    return None


def _align_up(value, align):
    if align <= 1:
        return value
    return (value + align - 1) & ~(align - 1)


def _string_fields(value, layout):
    raw = _raw_value(value)
    spec = layout["string"]
    if _canonical_type_name(raw) != spec["type_name"]:
        return None
    data = _field(raw, spec["data"])
    length = _value_as_int(_field(raw, spec["length"]))
    address = _value_as_int(data)
    if (data is None or length is None or length < 0 or
            length > LLGO_MAX_TYPE_NAME_BYTES or
            (length != 0 and (address is None or address == 0))):
        return None
    return data, length


def _read_string(value, layout, limit=LLGO_MAX_STRING_SUMMARY_BYTES):
    fields = _string_fields(value, layout)
    if fields is None:
        return None
    data, length = fields
    truncated = length > limit
    length = min(length, limit)
    if length == 0:
        return ""
    try:
        text = data.string(encoding="utf-8", errors="replace", length=length)
    except (gdb.error, UnicodeError, AttributeError):
        address = _value_as_int(data)
        raw = _read_bytes(address, length) if address else None
        if raw is None:
            return None
        text = raw.decode("utf-8", errors="replace")
    return text + ("..." if truncated else "")


class StringPrinter:
    def __init__(self, value, layout):
        self.value = value
        self.layout = layout

    def display_hint(self):
        return "string"

    def to_string(self):
        return _read_string(self.value, self.layout)


def _is_slice_value(raw, layout):
    spec = layout["slice"]
    name = _canonical_type_name(raw)
    if re.fullmatch(spec["type_pattern"], name) is not None:
        return True
    expected = (spec["data"], spec["length"], spec["capacity"])
    if _struct_field_names(raw) == expected:
        data = _field(raw, spec["data"])
        try:
            return (data is not None and
                    data.type.strip_typedefs().code == getattr(
                        gdb, "TYPE_CODE_PTR", -1))
        except (gdb.error, AttributeError):
            return False
    return False


class SlicePrinter:
    def __init__(self, value, layout):
        self.value = _raw_value(value)
        self.layout = layout

    def _fields(self):
        spec = self.layout["slice"]
        if not _is_slice_value(self.value, self.layout):
            return None
        data = _field(self.value, spec["data"])
        length = _value_as_int(_field(self.value, spec["length"]))
        capacity = _value_as_int(_field(self.value, spec["capacity"]))
        address = _value_as_int(data)
        if (data is None or length is None or capacity is None or
                length < 0 or capacity < length or
                (length and (address is None or address == 0))):
            return None
        try:
            element_type = data.type.strip_typedefs().target()
        except (gdb.error, AttributeError):
            return None
        return data.cast(element_type.pointer()), length, capacity

    def display_hint(self):
        return "array"

    def to_string(self):
        fields = self._fields()
        if fields is None:
            return None
        return f"len={fields[1]} cap={fields[2]}"

    def children(self):
        fields = self._fields()
        if fields is None:
            return
        data, length, _ = fields
        for index in range(length):
            try:
                yield f"[{index}]", (data + index).dereference()
            except gdb.error:
                return


def _resolve_reflect_off(base_addr, off, info, rt_layout):
    if off is None or off == 0:
        return None
    dynamic_tag = int(rt_layout.get("reflect_off_dynamic_tag", 1 << 30))
    indir_tag = int(rt_layout.get("reflect_off_indir_tag", 1 << 29))
    if off > 0 and (off & dynamic_tag) != 0:
        idx = off & (dynamic_tag - 1)
        ptrs_sym = rt_layout.get("reflect_off_ptrs_symbol", "runtime.reflectOffPtrs")
        next_sym = rt_layout.get("reflect_off_next_symbol", "runtime.reflectOffNext")
        ptrs_addr = _symbol_address(ptrs_sym)
        next_addr = _symbol_address(next_sym)
        if ptrs_addr is None or next_addr is None or idx <= 0:
            return None
        limit = _read_uint(next_addr, 4, info.byte_order)
        table = _read_pointer(ptrs_addr, info.pointer_size, info.byte_order)
        if limit is None or table is None or table == 0 or idx >= limit:
            return None
        return _read_pointer(
            table + idx * info.pointer_size, info.pointer_size, info.byte_order)
    if not base_addr:
        return None
    if off > 0 and (off & indir_tag) != 0:
        slot_off = off & (indir_tag - 1)
        return _read_pointer(
            base_addr + slot_off, info.pointer_size, info.byte_order)
    return base_addr + off


def _read_abi_name(address):
    if not address:
        return None
    head = _read_bytes(address, 6)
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
    raw = _read_bytes(address + pos, length)
    if raw is None:
        return None
    return raw.decode("utf-8", errors="replace")


def _read_abi_type_header(address, info, rt_layout):
    offs = _offsets_for(rt_layout, info.pointer_size)
    size = offs.get("size", 4 * info.pointer_size + 16)
    raw = _read_bytes(address, size)
    if raw is None or len(raw) < size:
        return None
    bo = info.byte_order
    ps = info.pointer_size
    tflag = raw[offs["tflag"]]
    kind_raw = raw[offs["kind"]]
    kind = kind_raw & int(rt_layout.get("kind_mask", 0x1F))
    str_off = int.from_bytes(raw[offs["str"]:offs["str"] + 4], bo, signed=True)
    size_val = int.from_bytes(raw[offs["size_field"]:offs["size_field"] + ps], bo, signed=False)
    return {
        "size": size_val,
        "tflag": tflag,
        "kind_raw": kind_raw,
        "kind": kind,
        "str_off": str_off,
    }


def _runtime_type_name(address, info, layout):
    rt_layout = layout["runtime_type"]
    hdr = _read_abi_type_header(address, info, rt_layout)
    if hdr is None:
        return None
    name_addr = _resolve_reflect_off(address, hdr["str_off"], info, rt_layout)
    if name_addr is None:
        return None
    name = _read_abi_name(name_addr)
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


def _is_interface_value(raw, layout):
    spec = layout["interface"]
    name = _canonical_type_name(raw)
    if re.fullmatch(spec["type_pattern"], name) is not None:
        return True
    expected = (spec["tab"], spec["data"])
    if _struct_field_names(raw) == expected:
        tab = _field(raw, spec["tab"])
        data = _field(raw, spec["data"])
        try:
            ptr_code = getattr(gdb, "TYPE_CODE_PTR", -1)
            return (tab is not None and data is not None and
                    tab.type.strip_typedefs().code == ptr_code and
                    data.type.strip_typedefs().code == ptr_code)
        except (gdb.error, AttributeError):
            return False
    return False


def _looks_like_itab(tab_address, info, layout):
    iface_offs = _offsets_for(layout["interface"], info.pointer_size)
    rt_layout = layout["runtime_type"]
    inter_ptr = _read_pointer(
        tab_address + iface_offs.get("itab_inter", 0),
        info.pointer_size, info.byte_order)
    type_ptr = _read_pointer(
        tab_address + iface_offs.get("itab_type", info.pointer_size),
        info.pointer_size, info.byte_order)
    if not inter_ptr or not type_ptr:
        return None
    inter_hdr = _read_abi_type_header(inter_ptr, info, rt_layout)
    if inter_hdr is None or inter_hdr["kind"] != int(rt_layout.get("interface_kind", 20)):
        return None
    type_hdr = _read_abi_type_header(type_ptr, info, rt_layout)
    if type_hdr is None or not (1 <= type_hdr["kind"] <= int(rt_layout.get("vector_kind", 27))):
        return None
    return type_ptr


class InterfacePrinter:
    def __init__(self, value, layout, info=None):
        self.value = _raw_value(value)
        self.layout = layout
        self.info = info or inspect_target()

    def to_string(self):
        spec = self.layout["interface"]
        if not _is_interface_value(self.value, self.layout):
            return None
        tab_address = _value_as_int(_field(self.value, spec["tab"]))
        if tab_address is None:
            return None
        if tab_address == 0:
            return "nil"
        name = _canonical_type_name(self.value)
        empty_types = set(spec.get("empty_types", ("any", "interface{}", "interface")))
        type_address = tab_address
        if name not in ("any", "interface{}"):
            concrete = _looks_like_itab(tab_address, self.info, self.layout)
            if concrete is not None:
                type_address = concrete
            elif name not in empty_types:
                iface_offs = _offsets_for(spec, self.info.pointer_size)
                concrete = _read_pointer(
                    tab_address + iface_offs.get("itab_type", self.info.pointer_size),
                    self.info.pointer_size, self.info.byte_order)
                if not concrete:
                    return None
                type_address = concrete
        type_name = _runtime_type_name(type_address, self.info, self.layout)
        return f"type={type_name}" if type_name else None


def _symbol_name(address):
    if not address:
        return None
    try:
        block = gdb.block_for_pc(address)
        if block is not None and block.function is not None:
            return block.function.print_name
    except (gdb.error, RuntimeError, AttributeError):
        pass
    try:
        output = gdb.execute(f"info symbol 0x{address:x}", to_string=True)
    except gdb.error:
        return None
    if not output or output.startswith("No symbol"):
        return None
    return output.split(" in section ", 1)[0].split(" + ", 1)[0].strip()


class FunctionPrinter:
    def __init__(self, value, layout, info=None):
        self.value = _raw_value(value)
        self.layout = layout
        self.info = info or inspect_target()

    def to_string(self):
        spec = self.layout["function"]
        name = _canonical_type_name(self.value)
        ptr_target = _pointer_target_name(self.value)
        if (re.fullmatch(spec["type_pattern"], name) is None and
                ptr_target != spec.get("funcval_type", "runtime.rtFuncVal")):
            return None
        funcval_addr = _value_as_int(self.value)
        if funcval_addr is None:
            return None
        if funcval_addr == 0:
            return "nil"
        code_offset = int(spec.get("code_offset", 0))
        code = _read_pointer(
            funcval_addr + code_offset,
            self.info.pointer_size, self.info.byte_order)
        if code is None or code == 0:
            return None
        sym = _symbol_name(code) or f"0x{code:x}"
        if sym.startswith("__llgo_stub."):
            sym = sym[len("__llgo_stub."):]
        bound_pattern = spec.get("bound_symbol_pattern")
        if (sym.endswith(spec["bound_symbol_suffix"]) or
                (bound_pattern and re.search(bound_pattern, sym))):
            return f"{sym} (bound method)"
        if re.search(spec["closure_symbol_pattern"], sym):
            return f"{sym} (closure)"
        return sym


def _parse_map_type_name(type_name):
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


def _swissmap_header(map_addr, info, layout):
    spec = layout["map"]
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    used = _read_uint(map_addr + offs["used"], 8, bo)
    dir_ptr = _read_pointer(map_addr + offs["dir_ptr"], ps, bo)
    dir_len = _read_int(map_addr + offs["dir_len"], ps, bo)
    if used is None or dir_ptr is None or dir_len is None or dir_len < 0:
        return None
    return {"used": used, "dir_ptr": dir_ptr, "dir_len": dir_len}


def _swissmap_groups(map_addr, info, layout):
    hdr = _swissmap_header(map_addr, info, layout)
    if hdr is None:
        return None, []
    if hdr["used"] == 0 or hdr["dir_ptr"] == 0:
        return hdr, []
    spec = layout["map"]
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size

    # Small map optimization: dirLen == 0 means dirPtr points to one 8-slot group.
    if hdr["dir_len"] == 0:
        return hdr, [(hdr["dir_ptr"], 1)]

    groups = []
    seen_tables = set()
    dir_count = min(hdr["dir_len"], LLGO_MAX_CONTAINER_SCAN_GROUPS)
    for idx in range(dir_count):
        table_ptr = _read_pointer(hdr["dir_ptr"] + idx * ps, ps, bo)
        if not table_ptr or table_ptr in seen_tables:
            continue
        seen_tables.add(table_ptr)
        data_ptr = _read_pointer(table_ptr + offs["table_groups_data"], ps, bo)
        length_mask = _read_uint(table_ptr + offs["table_groups_length_mask"], 8, bo)
        if not data_ptr or length_mask is None:
            continue
        group_count = min(length_mask + 1, LLGO_MAX_CONTAINER_SCAN_GROUPS)
        groups.append((data_ptr, group_count))
    return hdr, groups


def _swissmap_slot_layout(key_type, elem_type, info, spec):
    ps = info.pointer_size
    max_key = int(spec.get("max_key_bytes", 128))
    max_elem = int(spec.get("max_elem_bytes", 128))
    key_size = key_type.sizeof
    elem_size = elem_type.sizeof
    indirect_key = key_size > max_key
    indirect_elem = elem_size > max_elem
    stored_key_sz = ps if indirect_key else key_size
    stored_elem_sz = ps if indirect_elem else elem_size
    key_align = max(1, min(ps, getattr(key_type, "alignof", stored_key_sz) or ps))
    elem_align = max(1, min(ps, getattr(elem_type, "alignof", stored_elem_sz) or ps))
    if indirect_key:
        key_align = ps
    if indirect_elem:
        elem_align = ps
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


class MapPrinter:
    def __init__(self, value, layout, info=None):
        self.value = _raw_value(value)
        self.layout = layout
        self.info = info or inspect_target()

    def _map_address(self):
        spec = self.layout["map"]
        name = _canonical_type_name(self.value)
        ptr_target = _pointer_target_name(self.value)
        if (re.fullmatch(spec["type_pattern"], name) is None and
                ptr_target != spec.get("map_type", "internal/runtime/maps.Map")):
            return None
        return _value_as_int(self.value)

    def display_hint(self):
        return "map"

    def to_string(self):
        address = self._map_address()
        if address is None:
            return None
        if address == 0:
            return "nil"
        hdr = _swissmap_header(address, self.info, self.layout)
        if hdr is None:
            return None
        return f"len={hdr['used']}"

    def children(self):
        address = self._map_address()
        if not address:
            return
        key_name, elem_name = _parse_map_type_name(_canonical_type_name(self.value))
        if not key_name or not elem_name:
            return
        key_type = _lookup_type(key_name)
        elem_type = _lookup_type(elem_name)
        if key_type is None or elem_type is None:
            return
        spec = self.layout["map"]
        hdr, group_runs = _swissmap_groups(address, self.info, self.layout)
        if hdr is None or hdr["used"] == 0:
            return
        slot_layout = _swissmap_slot_layout(key_type, elem_type, self.info, spec)
        occupied_mask = int(spec.get("ctrl_occupied_mask", 0x80))
        emitted = 0
        for base_addr, group_count in group_runs:
            for gidx in range(group_count):
                group_addr = base_addr + gidx * slot_layout["group_size"]
                ctrl = _read_bytes(group_addr, slot_layout["ctrl_size"])
                if ctrl is None:
                    return
                for sidx in range(slot_layout["group_slots"]):
                    if (ctrl[sidx] & occupied_mask) != 0:
                        continue
                    slot_addr = (group_addr + slot_layout["keys_off"] +
                                 sidx * slot_layout["slot_size"])
                    k_addr = slot_addr
                    e_addr = slot_addr + slot_layout["elem_off"]
                    if slot_layout["indirect_key"]:
                        k_addr = _read_pointer(
                            k_addr, self.info.pointer_size, self.info.byte_order)
                        if not k_addr:
                            continue
                    if slot_layout["indirect_elem"]:
                        e_addr = _read_pointer(
                            e_addr, self.info.pointer_size, self.info.byte_order)
                        if not e_addr:
                            continue
                    try:
                        key_val = gdb.Value(k_addr).cast(key_type.pointer()).dereference()
                        elem_val = gdb.Value(e_addr).cast(elem_type.pointer()).dereference()
                    except gdb.error:
                        return
                    yield f"key[{emitted}]", key_val
                    yield f"value[{emitted}]", elem_val
                    emitted += 1
                    if emitted >= hdr["used"]:
                        return


def _parse_chan_elem_name(type_name):
    for prefix in ("chan<- ", "<-chan ", "chan "):
        if type_name.startswith(prefix):
            return type_name[len(prefix):].strip()
    return None


def _read_rtchan(chan_addr, info, layout):
    spec = layout["channel"]
    offs = _offsets_for(spec, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    qcount = _read_uint(chan_addr + offs["qcount"], 4, bo)
    buf = _read_pointer(chan_addr + offs["buf"], ps, bo)
    elem_size = _read_uint(chan_addr + offs["elem_size"], ps, bo)
    cap = _read_int(chan_addr + offs["cap"], ps, bo)
    recv_idx = _read_int(chan_addr + offs["recv_idx"], ps, bo)
    closed = _read_uint(chan_addr + offs["closed"], 1, bo)
    closed_flag = _read_uint(chan_addr + offs["closed_flag"], 4, bo)
    if (qcount is None or buf is None or elem_size is None or cap is None or
            recv_idx is None or closed is None or closed_flag is None):
        return None
    if cap < 0 or qcount > cap or (cap > 0 and (recv_idx < 0 or recv_idx >= cap)):
        return None
    if qcount > 0 and elem_size > 0 and buf == 0:
        return None
    return {
        "qcount": qcount,
        "buf": buf,
        "elem_size": elem_size,
        "cap": cap,
        "recv_idx": recv_idx,
        "closed": (closed != 0) or (closed_flag != 0),
    }


class ChannelPrinter:
    def __init__(self, value, layout, info=None):
        self.value = _raw_value(value)
        self.layout = layout
        self.info = info or inspect_target()

    def _chan_address(self):
        spec = self.layout["channel"]
        name = _canonical_type_name(self.value)
        ptr_target = _pointer_target_name(self.value)
        if (re.fullmatch(spec["type_pattern"], name) is None and
                ptr_target != spec.get("chan_type", "runtime.rtChan")):
            return None
        return _value_as_int(self.value)

    def display_hint(self):
        return "array"

    def to_string(self):
        address = self._chan_address()
        if address is None:
            return None
        if address == 0:
            return "nil"
        ch = _read_rtchan(address, self.info, self.layout)
        if ch is None:
            return None
        suffix = " closed" if ch["closed"] else ""
        return f"len={ch['qcount']} cap={ch['cap']}{suffix}"

    def children(self):
        address = self._chan_address()
        if not address:
            return
        ch = _read_rtchan(address, self.info, self.layout)
        if ch is None or ch["cap"] == 0 or ch["buf"] == 0 or ch["qcount"] == 0:
            return
        elem_name = _parse_chan_elem_name(_canonical_type_name(self.value))
        elem_type = _lookup_type(elem_name) if elem_name else None
        if elem_type is None:
            return
        for index in range(ch["qcount"]):
            slot = (ch["recv_idx"] + index) % ch["cap"]
            slot_addr = ch["buf"] + slot * ch["elem_size"]
            try:
                yield f"[{index}]", gdb.Value(slot_addr).cast(
                    elem_type.pointer()).dereference()
            except gdb.error:
                return


def lookup_pretty_printer(value):
    info = inspect_target()
    if not info.supported:
        return None
    layout = LLGO_RUNTIME_LAYOUTS.get(info.runtime_layout_version)
    if layout is None:
        return None
    raw = _raw_value(value)
    name = _canonical_type_name(raw)
    ptr_target = _pointer_target_name(raw)
    try:
        if name == layout["string"]["type_name"]:
            return StringPrinter(raw, layout)
        if _is_slice_value(raw, layout):
            return SlicePrinter(raw, layout)
        if _is_interface_value(raw, layout):
            return InterfacePrinter(raw, layout, info)
        if (re.fullmatch(layout["function"]["type_pattern"], name) or
                ptr_target == layout["function"].get("funcval_type", "runtime.rtFuncVal")):
            return FunctionPrinter(raw, layout, info)
        if (re.fullmatch(layout["map"]["type_pattern"], name) or
                ptr_target == layout["map"].get("map_type", "internal/runtime/maps.Map")):
            return MapPrinter(raw, layout, info)
        if (re.fullmatch(layout["channel"]["type_pattern"], name) or
                ptr_target == layout["channel"].get("chan_type", "runtime.rtChan")):
            return ChannelPrinter(raw, layout, info)
    except (gdb.error, KeyError, TypeError, ValueError):
        return None
    return None


lookup_pretty_printer.name = "llgo"


def _goroutine_layout(info):
    layout = LLGO_RUNTIME_LAYOUTS.get(info.runtime_layout_version)
    return layout.get("goroutine") if layout else None


def _invalidate_caches(_event=None):
    _TARGET_INFO_CACHE.clear()
    _GOROUTINES_CACHE.clear()


def _walk_coro_frames(root_frame, info, layout):
    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    frames = []
    visited = set()
    cur = root_frame
    while cur and cur not in visited and len(frames) < LLGO_MAX_STACK_FRAMES:
        visited.add(cur)
        child = _read_pointer(cur + offs["coro_child"], ps, bo)
        resume = _read_pointer(cur + offs["coro_resume"], ps, bo)
        state = _read_int(cur + offs["coro_state"], 4, bo)
        flags = _read_uint(cur + offs["coro_flags"], 4, bo)
        if resume is None:
            break
        frames.append({
            "address": cur,
            "resume": resume,
            "state": state if state is not None else 0,
            "flags": flags if flags is not None else 0,
            "symbol": _symbol_name(resume) or (f"0x{resume:x}" if resume else "<nil>"),
        })
        cur = child or 0
    return frames


def _read_one_g(g_addr, info, layout, status_names, wait_reasons):
    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    goid = _read_uint(g_addr + offs["goid"], 8, bo)
    status = _read_uint(g_addr + offs["status"], 1, bo)
    wait_reason = _read_uint(g_addr + offs["wait_reason"], 1, bo)
    if "role" not in offs or "exec_kind" not in offs:
        raise gdb.GdbError(
            "Unsupported LLGo goroutine layout: missing v4 role/exec_kind offsets."
        )
    role = _read_uint(g_addr + offs["role"], 1, bo)
    exec_kind = _read_uint(g_addr + offs["exec_kind"], 4, bo)
    is_func_val = _read_uint(g_addr + offs["is_func_val"], 1, bo)
    is_coro = _read_uint(g_addr + offs["is_coro"], 1, bo)
    fn_ptr = _read_pointer(g_addr + offs["fn"], ps, bo)
    root_frame = _read_pointer(g_addr + offs["root_frame"], ps, bo)
    active_frame = _read_pointer(g_addr + offs["active_frame"], ps, bo)
    m_ptr = _read_pointer(g_addr + offs["m"], ps, bo)
    if goid is None or status is None:
        return None
    fn_pc = fn_ptr or 0
    if is_func_val and fn_pc:
        code = _read_pointer(fn_pc, ps, bo)
        if code:
            fn_pc = code
    m_id = None
    if m_ptr:
        m_id = _read_int(m_ptr + offs.get("m_id", 4), 4, bo)
    frames = _walk_coro_frames(root_frame or 0, info, layout)
    return {
        "address": g_addr,
        "goid": goid,
        "status": status,
        "status_name": status_names.get(status, f"unknown({status})"),
        "wait_reason": wait_reason if wait_reason is not None else 0,
        "wait_reason_name": wait_reasons.get(wait_reason or 0, ""),
        "is_main": role == 1,
        "role": role if role is not None else 0,
        "exec_kind": exec_kind if exec_kind is not None else 0,
        "is_func_val": bool(is_func_val),
        "is_coro": bool(is_coro),
        "fn_pc": fn_pc,
        "fn_name": _symbol_name(fn_pc) if fn_pc else "",
        "root_frame": root_frame or 0,
        "active_frame": active_frame or 0,
        "m_addr": m_ptr or 0,
        "m_id": m_id,
        "frames": frames,
    }


def _goroutines(include_dead=False):
    info = _require_supported_target()
    key = (_target_cache_key(), bool(include_dead))
    cached = _GOROUTINES_CACHE.get(key)
    if cached is not None:
        return cached
    layout = _goroutine_layout(info)
    if not layout:
        raise gdb.GdbError("LLGo debugger schema has no goroutine layout.")

    offs = _offsets_for(layout, info.pointer_size)
    bo = info.byte_order
    ps = info.pointer_size
    sched_addr = _symbol_address(layout["sched_symbol"])
    allg_ptr_sym = _symbol_address(layout["allg_ptr_symbol"])
    allg_len_sym = _symbol_address(layout["allg_len_symbol"])
    allg_boot_sym = _symbol_address(layout["allg_boot_symbol"])
    if sched_addr is None and allg_ptr_sym is None and allg_boot_sym is None:
        raise gdb.GdbError(
            "LLGo goroutine table is unavailable in this target.")

    g_addrs = []
    seen = set()

    def add_g(addr):
        if addr and addr not in seen:
            seen.add(addr)
            g_addrs.append(addr)

    if sched_addr is not None:
        main_inited = _read_uint(
            sched_addr + offs["sched_main_inited"], 1, bo)
        if main_inited:
            add_g(sched_addr + offs["sched_main_g"])

    if allg_len_sym is not None:
        allg_len = _read_uint(allg_len_sym, 4, bo)
        if allg_len is None:
            raise gdb.GdbError(
                "LLGo goroutine table requires a stopped process.")
        table_base = None
        if allg_ptr_sym is not None:
            table_base = _read_pointer(allg_ptr_sym, ps, bo)
        if not table_base and allg_boot_sym is not None:
            table_base = allg_boot_sym
        if table_base:
            if allg_len > LLGO_MAX_GOROUTINES:
                raise gdb.GdbError(
                    f"LLGo goroutine table exceeds {LLGO_MAX_GOROUTINES} entries.")
            for idx in range(allg_len):
                gp = _read_pointer(table_base + idx * ps, ps, bo)
                if gp:
                    add_g(gp)

    status_names = {
        int(k): v for k, v in layout.get("status_names", {}).items()
    }
    wait_reasons = {
        int(k): v for k, v in layout.get("wait_reason_names", {}).items()
    }
    result = []
    for addr in g_addrs:
        entry = _read_one_g(addr, info, layout, status_names, wait_reasons)
        if entry is None:
            continue
        if not include_dead and entry["status"] in (0, 4):
            continue
        result.append(entry)

    result.sort(key=lambda item: item["goid"])
    _GOROUTINES_CACHE[key] = result
    return result


class LLGoPrefix(gdb.Command):
    """LLGo debugger commands."""

    def __init__(self):
        super().__init__("llgo", gdb.COMMAND_USER, prefix=True)


class LLGoStatus(gdb.Command):
    """Show LLGo debugger ABI and target compatibility."""

    def __init__(self):
        super().__init__("llgo status", gdb.COMMAND_STATUS)

    def invoke(self, _argument, _from_tty):
        print(target_status(inspect_target()))


class LLGoPrint(gdb.Command):
    """Print an expression with LLGo runtime presentation."""

    def __init__(self):
        super().__init__("llgo print", gdb.COMMAND_DATA,
                         gdb.COMPLETE_EXPRESSION)

    def invoke(self, argument, _from_tty):
        _require_supported_target()
        expression = argument.strip()
        if not expression:
            raise gdb.GdbError("usage: llgo print <expression>")
        gdb.execute("print " + expression)


class LLGoVars(gdb.Command):
    """Print arguments and locals with LLGo runtime presentation."""

    def __init__(self):
        super().__init__("llgo vars", gdb.COMMAND_DATA)

    def invoke(self, _argument, _from_tty):
        _require_supported_target()
        if gdb.selected_thread() is None:
            raise gdb.GdbError("LLGo command requires a stopped process.")
        gdb.execute("info args")
        gdb.execute("info locals")


class LLGoGoroutines(gdb.Command):
    """List LLGo stackless goroutines from runtime.rtSched and rtAllG."""

    def __init__(self):
        super().__init__("llgo goroutines", gdb.COMMAND_STACK)

    def invoke(self, argument, _from_tty):
        include_dead = argument.strip() in ("-a", "--all")
        goroutines = _goroutines(include_dead=include_dead)
        if not goroutines:
            print("No live LLGo goroutines.")
            return
        for g in goroutines:
            state = g["status_name"]
            if g["wait_reason_name"]:
                state = f"{state}, {g['wait_reason_name']}"
            m_str = str(g["m_id"]) if g["m_id"] is not None else "none"
            fn_str = g["fn_name"] or ("main" if g["is_main"] else "<unknown>")
            main_tag = " [main]" if g["is_main"] else ""
            print(
                f"goroutine {g['goid']} [{state}]{main_tag} "
                f"m={m_str} fn={fn_str} frames={len(g['frames'])}"
            )


class LLGoGoroutine(gdb.Command):
    """Inspect a stackless LLGo goroutine (e.g. llgo goroutine <id> bt)."""

    def __init__(self):
        super().__init__("llgo goroutine", gdb.COMMAND_STACK)

    def invoke(self, argument, _from_tty):
        args = gdb.string_to_argv(argument)
        if len(args) < 2:
            raise gdb.GdbError("usage: llgo goroutine <id> bt")
        try:
            goid = int(args[0], 10)
        except ValueError as error:
            raise gdb.GdbError(f"invalid goroutine id {args[0]!r}") from error
        goroutine = next(
            (item for item in _goroutines(include_dead=True) if item["goid"] == goid),
            None,
        )
        if goroutine is None:
            raise gdb.GdbError(f"LLGo goroutine {goid} was not found.")
        subcmd = args[1]
        if subcmd in ("bt", "backtrace"):
            state = goroutine["status_name"]
            if goroutine["wait_reason_name"]:
                state = f"{state}, {goroutine['wait_reason_name']}"
            print(f"goroutine {goid} [{state}] @0x{goroutine['address']:x}:")
            frames = list(reversed(goroutine["frames"]))
            for idx, frame in enumerate(frames):
                print(
                    f"  frame #{idx}: {frame['symbol']} "
                    f"(resume=0x{frame['resume']:x} state={frame['state']})"
                )
            if goroutine["fn_name"] or goroutine["fn_pc"]:
                fn_label = goroutine["fn_name"] or f"0x{goroutine['fn_pc']:x}"
                print(f"  entry: {fn_label}")
            elif not frames:
                print("  <no suspended coroutine frames>")
            return
        raise gdb.GdbError(
            f"unsupported subcommand {subcmd!r}; use 'llgo goroutine <id> bt'")


def register():
    for name in (
        "stop", "cont", "exited", "new_objfile", "clear_objfiles",
        "inferior_deleted", "memory_changed", "register_changed",
        "new_thread", "thread_exited",
    ):
        event = getattr(gdb.events, name, None)
        if event is not None:
            event.connect(_invalidate_caches)
    gdb.pretty_printers[:] = [
        printer for printer in gdb.pretty_printers
        if getattr(printer, "name", None) != "llgo"
    ]
    gdb.pretty_printers.append(lookup_pretty_printer)
    LLGoPrefix()
    LLGoStatus()
    LLGoPrint()
    LLGoVars()
    LLGoGoroutines()
    LLGoGoroutine()


register()
