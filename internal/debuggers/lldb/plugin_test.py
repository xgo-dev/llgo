# Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
# Licensed under the Apache License, Version 2.0.

"""Host-side regression checks for LLDB v3 runtime inspection without lldb."""

import importlib.util
from pathlib import Path
import struct
import sys
from types import ModuleType, SimpleNamespace
import unittest
from unittest.mock import Mock, patch


lldb = ModuleType("lldb")
lldb.eStateStopped = 5
lldb.eStateRunning = 6
lldb.eByteOrderBig = 1
lldb.eByteOrderPDP = 2
lldb.eByteOrderLittle = 4
lldb.eAddressMaskTypeCode = 1
lldb.LLDB_INVALID_ADDRESS_MASK = (1 << 64) - 1
lldb.LLDB_INVALID_ADDRESS = (1 << 64) - 1
lldb.eTypeOptionCascade = 1
lldb.eTypeClassStruct = 1
lldb.eTypeClassClass = 2


class FakeSBError:
    def __init__(self, ok=True):
        self._ok = ok

    def Success(self):
        return self._ok

    def Fail(self):
        return not self._ok


class FakeSBAddress:
    def __init__(self, addr, target=None):
        self.addr = addr
        self.target = target

    def GetLoadAddress(self, _target):
        return self.addr


lldb.SBError = FakeSBError
lldb.SBAddress = FakeSBAddress
lldb.__getattr__ = lambda name: type(name, (), {})
sys.modules["lldb"] = lldb

spec = importlib.util.spec_from_file_location(
    "llgo_plugin", Path(__file__).with_name("llgo_plugin.py"))
plugin = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = plugin
spec.loader.exec_module(plugin)


class ValueType:
    def __init__(self, name, typedef=False, pointee=None, size=8, fields=(),
                 array_elem=None):
        self.name = name
        self.typedef = typedef
        self.pointee = pointee
        self._size = size
        self._array_elem = array_elem
        self._fields = []
        for f in fields:
            if isinstance(f, tuple):
                fname, ftype = f
                self._fields.append(SimpleNamespace(
                    GetName=lambda n=fname: n,
                    GetType=lambda t=ftype: t,
                ))
            else:
                self._fields.append(SimpleNamespace(GetName=lambda n=f: n))

    def IsValid(self):
        return True

    def GetName(self):
        return self.name

    def GetByteSize(self):
        return self._size

    def IsPointerType(self):
        return self.pointee is not None

    def GetPointeeType(self):
        return self.pointee

    def GetPointerType(self):
        return ValueType(f"{self.name} *", pointee=self, size=8)

    def IsArrayType(self):
        return self._array_elem is not None

    def GetArrayElementType(self):
        return self._array_elem

    def IsTypedefType(self):
        return bool(self.typedef)

    def GetTypedefedType(self):
        return self.typedef if isinstance(self.typedef, ValueType) else self

    def GetNumberOfFields(self):
        return len(self._fields)

    def GetFieldAtIndex(self, index):
        return self._fields[index]


class FakeMemory:
    def __init__(self):
        self.regions = {}

    def put(self, addr, data):
        self.regions[addr] = bytes(data)

    def read(self, addr, size, error):
        for base, data in self.regions.items():
            if base <= addr and addr + size <= base + len(data):
                off = addr - base
                error._ok = True
                return data[off:off + size]
        error._ok = False
        return b""


class FakeSBValue:
    def __init__(self, name, vtype, target, process, int_val=None, children=None):
        self._name = name
        self._type = vtype
        self._target = target
        self._process = process
        self._int = int_val
        self._children = children or {}

    def IsValid(self):
        return True

    def GetName(self):
        return self._name

    def GetType(self):
        return self._type

    def GetTarget(self):
        return self._target

    def GetProcess(self):
        return self._process

    def GetNonSyntheticValue(self):
        return self

    def GetValue(self):
        return str(self._int) if self._int is not None else None

    def GetValueAsUnsigned(self, default=0):
        return self._int if self._int is not None else default

    def GetError(self):
        return FakeSBError(True)

    def GetChildMemberWithName(self, name):
        return self._children.get(name)

    def GetNumChildren(self):
        return len(self._children)


def encode_abi_name(text, flags=0):
    encoded = text.encode("utf-8")
    varint = bytearray()
    n = len(encoded)
    while True:
        b = n & 0x7F
        n >>= 7
        if n:
            varint.append(b | 0x80)
        else:
            varint.append(b)
            break
    return bytes([flags]) + bytes(varint) + encoded


def make_abi_type_bytes(size, kind, name_text, tflag=0, use_indir=False):
    buf = bytearray(48)
    struct.pack_into("<QQIBBBBQQii", buf, 0,
                     size, 0, 0x12345678, tflag, 8, 8, kind, 0, 0, 0, 0)
    name_bytes = encode_abi_name(name_text)
    if use_indir:
        name_off = 48
        buf.extend(name_bytes)
        while len(buf) % 8 != 0:
            buf.append(0)
        slot_off = len(buf)
        buf.extend(b"\x00" * 8)
        struct.pack_into("<i", buf, 40, (1 << 29) | slot_off)
        return bytes(buf), name_off, slot_off
    str_off = len(buf)
    buf.extend(name_bytes)
    struct.pack_into("<i", buf, 40, str_off)
    return bytes(buf), str_off, None


class TypeNameTests(unittest.TestCase):
    def test_longest_c_spelling_wins(self):
        for spelling, expected in (
            ("long long", "int64"), ("unsigned long long", "uint64"),
            ("long long *", "*int64"), ("unsigned long long *", "*uint64"),
            ("long", "int"), ("unsigned long", "uint"),
        ):
            with self.subTest(spelling=spelling):
                self.assertEqual(plugin.map_type_name(spelling), expected)

    def test_go_typedef_names_are_preserved(self):
        for name in ("int", "int64", "uint", "uint64", "main.NamedInt"):
            go_type = ValueType(name, typedef=True)
            self.assertEqual(plugin.go_type_name(go_type), name)
            self.assertEqual(
                plugin.go_type_name(ValueType(name + " *", pointee=go_type)),
                "*" + name)
        self.assertEqual(plugin.go_type_name(ValueType("int")), "int32")


class TargetCacheTests(unittest.TestCase):
    def setUp(self):
        plugin._TARGET_INFO_CACHE.clear()
        self.target = Mock()
        self.target.GetDebugger.return_value.GetID.return_value = 10
        self.target.GetTriple.return_value = "x86_64-unknown-linux-gnu"
        self.target.GetAddressByteSize.return_value = 8
        self.target.GetByteOrder.return_value = lldb.eByteOrderLittle
        self.process = self.target.GetProcess.return_value
        self.process.GetState.return_value = lldb.eStateStopped
        self.process.GetUniqueID.return_value = 20
        self.process.GetStopID.return_value = 1
        self.module = Mock()
        self.module.GetUUIDString.return_value = "original-build"
        self.module.GetFileSpec.return_value = "/same/path/program"
        self.target.GetNumModules.return_value = 1
        self.target.GetModuleAtIndex.return_value = self.module
        self.record = b"LLGODBG\0" + bytes([1, 1, 4, 1, 0, 8, 1, 0])
        self.markers = patch.object(plugin, "_marker_versions", return_value=(1,))
        self.reader = patch.object(plugin, "_read_debugger_record", return_value=self.record)
        self.markers.start()
        self.read = self.reader.start()
        self.addCleanup(self.markers.stop)
        self.addCleanup(self.reader.stop)
        self.addCleanup(plugin._TARGET_INFO_CACHE.clear)

    def test_success_is_reused_only_in_same_process_stop_and_module_set(self):
        first = plugin.inspect_target(self.target)
        self.assertTrue(first.supported)
        self.assertEqual(first.runtime_layout_version, 4)
        self.assertIs(plugin.inspect_target(self.target), first)
        self.read.assert_called_once()
        for getter, value in (
            (self.process.GetStopID, 2),
            (self.process.GetUniqueID, 21),
            (self.target.GetDebugger.return_value.GetID, 11),
            (self.module.GetUUIDString, "rebuilt-at-same-path"),
            (self.target.GetNumModules, 2),
        ):
            getter.return_value = value
            updated = plugin.inspect_target(self.target)
            self.assertTrue(updated.supported)
            self.assertIsNot(updated, first)
            first = updated
        self.assertEqual(self.read.call_count, 6)
        self.process.GetStopID.assert_called_with(True)

    def test_offline_and_unidentified_modules_are_rechecked(self):
        for getter, value in (
            (self.process.IsValid, False),
            (self.process.GetState, lldb.eStateRunning),
            (self.module.GetUUIDString, ""),
        ):
            with self.subTest(getter=getter):
                old = getter.return_value
                getter.return_value = value
                self.read.return_value = self.record
                self.assertTrue(plugin.inspect_target(self.target).supported)
                self.read.return_value = b"LLGODBG\0" + bytes([1, 1, 99, 1, 0, 8, 1, 0])
                self.assertFalse(plugin.inspect_target(self.target).supported)
                self.assertFalse(plugin._TARGET_INFO_CACHE)
                getter.return_value = old


class WindowsCodeAddressTests(unittest.TestCase):
    def setUp(self):
        self.target = Mock()
        self.target.GetTriple.return_value = "aarch64-pc-windows-msvc"
        self.target.GetAddressByteSize.return_value = 8
        self.target.GetPlatform.return_value.IsHost.return_value = True
        self.process = Mock()
        self.process.GetPluginName.return_value = "windows"
        self.process.GetAddressMask.return_value = lldb.LLDB_INVALID_ADDRESS_MASK

    def test_native_host_sets_only_an_unset_code_mask(self):
        with patch.object(plugin.sys, "platform", "win32"), \
                patch.object(plugin, "_windows_arm64_user_address_bits", return_value=47) as query:
            plugin._configure_windows_arm64_code_addresses(self.target, self.process)
            self.process.SetAddressableBits.assert_called_once_with(lldb.eAddressMaskTypeCode, 47)
            self.process.SetAddressableBits.reset_mock()
            for mask in (0, 0xFFFF000000000000):
                self.process.GetAddressMask.return_value = mask
                query.reset_mock()
                plugin._configure_windows_arm64_code_addresses(self.target, self.process)
                self.process.SetAddressableBits.assert_not_called()
                query.assert_not_called()

    def test_stop_hook_is_installed_once_before_launch_and_never_continues(self):
        debugger = Mock()
        debugger.GetSelectedTarget.return_value = self.target
        self.target.GetGloballyUniqueID.return_value = 7
        result = Mock()
        result.Succeeded.return_value = True
        with patch.object(plugin.sys, "platform", "win32"), \
                patch.object(plugin, "inspect_target", return_value=SimpleNamespace(supported=True)), \
                patch.object(plugin, "_CODE_ADDRESS_HOOK_TARGETS", set()), \
                patch.object(plugin, "_configure_windows_arm64_code_addresses") as configure, \
                patch.object(lldb, "SBCommandReturnObject", return_value=result):
            plugin.configure_target(debugger)
            plugin.configure_target(debugger)
            debugger.GetCommandInterpreter.return_value.HandleCommand.assert_called_once_with(
                "target stop-hook add -P llgo_plugin.WindowsARM64CodeAddressHook", result)
            hook = plugin.WindowsARM64CodeAddressHook(self.target, None)
            context = SimpleNamespace(GetProcess=lambda: self.process)
            self.assertTrue(hook.handle_stop(context, None))
            configure.assert_called_with(self.target, self.process)


class DevRuntimeLayoutV3Tests(unittest.TestCase):
    def setUp(self):
        self.mem = FakeMemory()
        self.symbols = {}
        self.addr_to_sym = {}
        self.types = {
            "int64": ValueType("int64", size=8),
            "uint8": ValueType("uint8", size=1),
            "int": ValueType("int", size=8),
        }
        self.process = Mock()
        self.process.IsValid.return_value = True
        self.process.GetState.return_value = lldb.eStateStopped
        self.process.ReadMemory.side_effect = self.mem.read

        self.target = Mock()
        self.target.IsValid.return_value = True
        self.target.GetProcess.return_value = self.process
        self.target.FindFirstType.side_effect = lambda name: self.types.get(name)

        def fake_create_value(name, sb_addr, vtype):
            err = FakeSBError(True)
            raw = self.mem.read(sb_addr.addr, vtype.GetByteSize(), err)
            val = int.from_bytes(raw, "little") if err.Success() else None
            return FakeSBValue(name, vtype, self.target, self.process, int_val=val)

        self.target.CreateValueFromAddress.side_effect = fake_create_value

        def fake_find_symbols(name):
            if name not in self.symbols:
                return SimpleNamespace(IsValid=lambda: True, GetSize=lambda: 0)
            addr = self.symbols[name]
            sym = SimpleNamespace(
                IsValid=lambda: True,
                GetName=lambda: name,
                GetStartAddress=lambda: FakeSBAddress(addr, self.target),
            )
            ctx = SimpleNamespace(GetSymbol=lambda: sym)
            return SimpleNamespace(
                IsValid=lambda: True, GetSize=lambda: 1,
                GetContextAtIndex=lambda _i: ctx,
            )

        self.target.FindSymbols.side_effect = fake_find_symbols

        def fake_resolve(addr):
            if addr not in self.addr_to_sym:
                return SimpleNamespace(IsValid=lambda: False)
            name = self.addr_to_sym[addr]
            fn = SimpleNamespace(IsValid=lambda: True, GetName=lambda: name)
            return SimpleNamespace(
                IsValid=lambda: True,
                GetFunction=lambda: fn,
                GetSymbol=lambda: fn,
            )

        self.target.ResolveLoadAddress.side_effect = fake_resolve
        self.info = plugin.LLGoTargetInfo(
            marker_versions=(), schema_version=1, runtime_layout_version=4,
            triple="arm64-apple-darwin", pointer_size=8, byte_order="little",
            record_version=1, llgo_abi_version=1,
        )
        self.inspect_patch = patch.object(plugin, "inspect_target", return_value=self.info)
        self.inspect_patch.start()
        self.addCleanup(self.inspect_patch.stop)

    def test_string_and_slice_providers(self):
        self.mem.put(0x2000, b"hello\nworld")
        u8_ptr = ValueType("uint8 *", pointee=self.types["uint8"])
        s_val = FakeSBValue(
            "s", ValueType("string", fields=("data", "len")),
            self.target, self.process,
            children={
                "data": FakeSBValue("data", u8_ptr, self.target, self.process, int_val=0x2000),
                "len": FakeSBValue("len", self.types["int"], self.target, self.process, int_val=11),
            },
        )
        self.assertEqual(plugin.string_summary(s_val, {}), r'"hello\nworld"')

        # Unnamed slice struct {data, len, cap}
        self.mem.put(0x2100, struct.pack("<qqq", 7, 8, 9))
        sl_val = FakeSBValue(
            "sl", ValueType("", fields=("data", "len", "cap")),
            self.target, self.process,
            children={
                "data": FakeSBValue("data", ValueType("int64 *", pointee=self.types["int64"]),
                                    self.target, self.process, int_val=0x2100),
                "len": FakeSBValue("len", self.types["int"], self.target, self.process, int_val=3),
                "cap": FakeSBValue("cap", self.types["int"], self.target, self.process, int_val=5),
            },
        )
        self.assertEqual(plugin.slice_summary(sl_val, {}), "len=3 cap=5")
        prov = plugin.SliceSyntheticProvider(sl_val, {})
        self.assertEqual(prov.num_children(), 3)
        self.assertEqual([prov.get_child_at_index(i).GetValueAsUnsigned() for i in range(3)], [7, 8, 9])

    def test_interface_eface_and_iface(self):
        raw_t, _, _ = make_abi_type_bytes(16, 24, "*main.Prefix", tflag=2)
        self.mem.put(0x3000, raw_t)
        vptr = ValueType("void *", pointee=ValueType("void"))
        eface = FakeSBValue(
            "e", ValueType("any", fields=("tab", "data")),
            self.target, self.process,
            children={
                "tab": FakeSBValue("tab", vptr, self.target, self.process, int_val=0x3000),
                "data": FakeSBValue("data", vptr, self.target, self.process, int_val=0x3900),
            },
        )
        self.assertEqual(plugin.interface_summary(eface, {}), "type=main.Prefix")

        inter_t, _, _ = make_abi_type_bytes(16, 20, "main.Greeter")
        self.mem.put(0x3200, inter_t)
        conc_t, name_off, slot_off = make_abi_type_bytes(8, 22, "*main.Counter", use_indir=True)
        conc_buf = bytearray(conc_t)
        struct.pack_into("<Q", conc_buf, slot_off, 0x3300 + name_off)
        self.mem.put(0x3300, conc_buf)
        self.mem.put(0x3400, struct.pack("<QQI4xQ", 0x3200, 0x3300, 0x1234, 0x5000))
        iface = FakeSBValue(
            "g", ValueType("interface", fields=("tab", "data")),
            self.target, self.process,
            children={
                "tab": FakeSBValue("tab", vptr, self.target, self.process, int_val=0x3400),
                "data": FakeSBValue("data", vptr, self.target, self.process, int_val=0x3900),
            },
        )
        self.assertEqual(plugin.interface_summary(iface, {}), "type=*main.Counter")

    def test_function_swissmap_and_rtchan_providers(self):
        # Function (*rtFuncVal)
        self.mem.put(0x4000, struct.pack("<Q", 0x4100))
        self.addr_to_sym[0x4100] = "main.work$func1"
        fn_val = FakeSBValue("f", ValueType("func(int) int", pointee=ValueType("void")),
                             self.target, self.process, int_val=0x4000)
        self.assertEqual(plugin.function_summary(fn_val, {}), "main.work$func1 (closure)")

        self.mem.put(0x4010, struct.pack("<Q", 0x4110))
        self.addr_to_sym[0x4110] = "main.work$mval1"
        mval_fn = FakeSBValue("b", ValueType("func(int) int", pointee=ValueType("void")),
                              self.target, self.process, int_val=0x4010)
        self.assertEqual(plugin.function_summary(mval_fn, {}), "main.work$mval1 (bound method)")

        # SwissMap multi-table directory with shared table deduplication
        grp = bytearray(136)
        grp[0:8] = bytes([0x80, 0x11, 0xFE, 0x22, 0x80, 0x80, 0x80, 0x80])
        struct.pack_into("<qq", grp, 8 + 1 * 16, 10, 100)
        struct.pack_into("<qq", grp, 8 + 3 * 16, 20, 200)
        self.mem.put(0x5400, grp)
        tbl = struct.pack("<HHHBxqQQ", 2, 8, 5, 1, 0, 0x5400, 0)
        self.mem.put(0x5300, tbl)
        self.mem.put(0x5200, struct.pack("<QQ", 0x5300, 0x5300))
        self.mem.put(0x5000, struct.pack("<QQQqBBBB4xQ", 2, 1, 0x5200, 2, 1, 63, 0, 0, 0))
        m_val = FakeSBValue("m", ValueType("map[int64]int64", pointee=ValueType("void")),
                            self.target, self.process, int_val=0x5000)
        self.assertEqual(plugin.map_summary(m_val, {}), "len=2")
        m_prov = plugin.MapSyntheticProvider(m_val, {})
        self.assertEqual(m_prov.num_children(), 4)
        self.assertEqual(
            [(m_prov.get_child_at_index(i).GetName(), m_prov.get_child_at_index(i).GetValueAsUnsigned())
             for i in range(4)],
            [("key[0]", 10), ("value[0]", 100), ("key[1]", 20), ("value[1]", 200)],
        )

        # Channel (runtime.rtChan) wrap-around
        self.mem.put(0x6100, struct.pack("<qqq", 55, 0, 44))
        ch = bytearray(88)
        struct.pack_into("<IIQQqqqBB2xI", ch, 0, 0, 2, 0x6100, 8, 3, 1, 2, 0, 0, 0)
        self.mem.put(0x6000, ch)
        c_val = FakeSBValue("ch", ValueType("chan int64", pointee=ValueType("void")),
                            self.target, self.process, int_val=0x6000)
        self.assertEqual(plugin.channel_summary(c_val, {}), "len=2 cap=3")
        c_prov = plugin.ChannelSyntheticProvider(c_val, {})
        self.assertEqual(c_prov.num_children(), 2)
        self.assertEqual([c_prov.get_child_at_index(i).GetValueAsUnsigned() for i in range(2)], [44, 55])

        # Typedef-wrapped map/chan/func over void* (matching DWARF output under Clang/LLDB)
        void_ptr = ValueType("void *", pointee=ValueType("void"))
        td_map = ValueType("main.NamedMap", typedef=ValueType("map[int64]int64", typedef=void_ptr))
        m_td = FakeSBValue("nm", td_map, self.target, self.process, int_val=0x5000)
        self.assertEqual(plugin.map_summary(m_td, {}), "len=2")
        self.assertEqual(plugin.MapSyntheticProvider(m_td, {}).num_children(), 4)

        td_chan = ValueType("main.NamedChan", typedef=ValueType("chan int64", typedef=void_ptr))
        c_td = FakeSBValue("nc", td_chan, self.target, self.process, int_val=0x6000)
        self.assertEqual(plugin.channel_summary(c_td, {}), "len=2 cap=3")
        self.assertEqual(plugin.ChannelSyntheticProvider(c_td, {}).num_children(), 2)

        td_fn = ValueType("main.IntFunc", typedef=ValueType("func(int) int", typedef=void_ptr))
        f_td = FakeSBValue("nf", td_fn, self.target, self.process, int_val=0x4000)
        self.assertEqual(plugin.function_summary(f_td, {}), "main.work$func1 (closure)")

        # Pointer element fallback when FindFirstType("*T") is absent but "T" exists.
        ptr_t = plugin._find_go_type(self.target, "*int64")
        self.assertIsNotNone(ptr_t)
        self.assertTrue(ptr_t.IsPointerType())
        self.assertEqual(plugin.map_type_name(None), "")

    def test_container_descriptor_cross_package_and_anonymous_types(self):
        # Force FindFirstType to fail for model.Entry and anonymous aggregates so
        # resolution must come unambiguously from descriptor struct fields.
        self.target.FindFirstType.side_effect = lambda _name: None

        entry_a = ValueType("model.Entry", size=8, fields=(("A", self.types["int64"]),))
        entry_b = ValueType("model.Entry", size=16, fields=(
            ("B1", self.types["int64"]), ("B2", self.types["int64"]),
        ))

        def make_map_type(disp, key_t, elem_t):
            desc = ValueType("", size=16, fields=(
                ("key", key_t.GetPointerType()),
                ("elem", elem_t.GetPointerType()),
            ))
            return ValueType(disp, typedef=desc.GetPointerType())

        # SwissMap A: map[int64]model.Entry (pkg a, 8B value -> slot 16B)
        grp_a = bytearray(8 + 8 * 16)
        grp_a[0:8] = bytes([0x11, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80])
        struct.pack_into("<qq", grp_a, 8, 1, 111)
        self.mem.put(0x9000, grp_a)
        self.mem.put(0x9100, struct.pack("<QQQqBBBB4xQ", 1, 1, 0x9000, 0, 0, 64, 0, 0, 0))
        m_a = FakeSBValue("mA", make_map_type("map[int64]model.Entry", self.types["int64"], entry_a),
                          self.target, self.process, int_val=0x9100)
        prov_a = plugin.MapSyntheticProvider(m_a, {})
        self.assertEqual(prov_a.num_children(), 2)
        self.assertIs(prov_a.get_child_at_index(1).GetType(), entry_a)
        self.assertEqual(prov_a.get_child_at_index(1).GetValueAsUnsigned(), 111)

        # SwissMap B: map[int64]model.Entry (pkg b, 16B value -> slot 24B)
        grp_b = bytearray(8 + 8 * 24)
        grp_b[0:8] = bytes([0x22, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80])
        struct.pack_into("<qQQ", grp_b, 8, 2, 222, 333)
        self.mem.put(0x9200, grp_b)
        self.mem.put(0x9300, struct.pack("<QQQqBBBB4xQ", 1, 1, 0x9200, 0, 0, 64, 0, 0, 0))
        m_b = FakeSBValue("mB", make_map_type("map[int64]model.Entry", self.types["int64"], entry_b),
                          self.target, self.process, int_val=0x9300)
        prov_b = plugin.MapSyntheticProvider(m_b, {})
        self.assertEqual(prov_b.num_children(), 2)
        self.assertIs(prov_b.get_child_at_index(1).GetType(), entry_b)
        self.assertEqual(prov_b.get_child_at_index(1).GetValueAsUnsigned(), 222 | (333 << 64))

        # Anonymous [5]uint8 array key (align=1, size=5) + anonymous struct{ B uint8 } (align=1, size=1)
        arr5_t = ValueType("unsigned char[5]", size=5, array_elem=self.types["uint8"])
        anon_st_t = ValueType("", size=1, fields=(("B", self.types["uint8"]),))
        # slot_align=1, keys_off=8, slot_size=6 (5B key + 1B elem)
        grp_c = bytearray(8 + 8 * 6)
        grp_c[0:8] = bytes([0x33, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80])
        grp_c[8:13] = bytes([1, 2, 3, 4, 5])
        grp_c[13] = 99
        self.mem.put(0x9400, grp_c)
        self.mem.put(0x9500, struct.pack("<QQQqBBBB4xQ", 1, 1, 0x9400, 0, 0, 64, 0, 0, 0))
        m_c = FakeSBValue("mC", make_map_type("map[[5]uint8]struct{ B uint8 }", arr5_t, anon_st_t),
                          self.target, self.process, int_val=0x9500)
        prov_c = plugin.MapSyntheticProvider(m_c, {})
        self.assertEqual(prov_c.num_children(), 2)
        self.assertIs(prov_c.get_child_at_index(0).GetType(), arr5_t)
        self.assertIs(prov_c.get_child_at_index(1).GetType(), anon_st_t)
        self.assertEqual(prov_c.get_child_at_index(1).GetValueAsUnsigned(), 99)

        # Anonymous [5]uint8 channel via descriptor struct
        ch_desc = ValueType("", size=8, fields=(("elem", arr5_t.GetPointerType()),))
        ch_type = ValueType("chan [5]uint8", typedef=ch_desc.GetPointerType())
        self.mem.put(0x9600, bytes([10, 20, 30, 40, 50]))
        ch_hdr = bytearray(88)
        struct.pack_into("<IIQQqqqBB2xI", ch_hdr, 0, 0, 1, 0x9600, 5, 1, 0, 0, 0, 0, 0)
        self.mem.put(0x9700, ch_hdr)
        c_anon = FakeSBValue("cAnon", ch_type, self.target, self.process, int_val=0x9700)
        c_prov = plugin.ChannelSyntheticProvider(c_anon, {})
        self.assertEqual(c_prov.num_children(), 1)
        self.assertIs(c_prov.get_child_at_index(0).GetType(), arr5_t)
        self.assertEqual(
            c_prov.get_child_at_index(0).GetValueAsUnsigned(),
            int.from_bytes(bytes([10, 20, 30, 40, 50]), "little"),
        )

    def test_stackless_goroutines_and_coro_backtrace(self):
        self.symbols["runtime.rtSched"] = 0x7000
        self.symbols["runtime.rtAllGPtr"] = 0x7500
        self.symbols["runtime.rtAllGLen"] = 0x7508
        self.addr_to_sym[0x8000] = "main.main"
        self.addr_to_sym[0x8100] = "main.bg"
        self.addr_to_sym[0x8200] = "main.bg$resume"
        self.addr_to_sym[0x8300] = "runtime.timeSleep$resume"

        self.mem.put(0x7800, struct.pack("<ii", 0, 0))
        self.mem.put(0x7900, struct.pack("<QQiI", 0x7940, 0x8200, 1, 0))
        self.mem.put(0x7940, struct.pack("<QQiI", 0, 0x8300, 2, 0))

        sched = bytearray(240)
        struct.pack_into("<Q", sched, 24, 0x7800)
        struct.pack_into("<Q", sched, 32, 1)
        struct.pack_into("<Q", sched, 40, 0x8000)
        sched[90] = 2
        sched[92] = 1
        sched[232] = 1
        self.mem.put(0x7000, sched)

        self.mem.put(0x7A00, struct.pack("<Q", 0x8100))
        g2 = bytearray(232)
        struct.pack_into("<Q", g2, 8, 0x7900)
        struct.pack_into("<Q", g2, 32, 2)
        struct.pack_into("<Q", g2, 40, 0x7A00)
        g2[90] = 3
        g2[91] = 4  # sleep
        g2[93] = 1  # isFuncVal
        self.mem.put(0x7200, g2)

        self.mem.put(0x7600, struct.pack("<Q", 0x7200))
        self.mem.put(0x7500, struct.pack("<Q", 0x7600))
        self.mem.put(0x7508, struct.pack("<I", 1))

        debugger = Mock()
        debugger.GetSelectedTarget.return_value = self.target
        out = []
        result = SimpleNamespace(
            AppendMessage=lambda msg: out.append(msg),
            SetError=lambda msg: self.fail(f"unexpected error: {msg}"),
        )
        plugin.print_goroutines(debugger, "", result, {})
        self.assertIn("goroutine 1 [running] [main] m=0 fn=main.main frames=0", out[0])
        self.assertIn("goroutine 2 [waiting, sleep] m=none fn=main.bg frames=2", out[0])

        out.clear()
        plugin.print_goroutine(debugger, "2 bt", result, {})
        self.assertIn("goroutine 2 [waiting, sleep]", out[0])
        self.assertIn("frame #0: runtime.timeSleep$resume", out[0])
        self.assertIn("frame #1: main.bg$resume", out[0])
        self.assertIn("entry: main.bg", out[0])


if __name__ == "__main__":
    unittest.main()
