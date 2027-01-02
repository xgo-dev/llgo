# Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
# Licensed under the Apache License, Version 2.0.

"""Host-side regression checks for GDB v3 runtime inspection without GDB."""

import importlib.util
from pathlib import Path
import struct
import sys
from types import ModuleType, SimpleNamespace
import unittest
from unittest.mock import Mock, patch


gdb = ModuleType("gdb")
gdb.error = RuntimeError
gdb.GdbError = RuntimeError
gdb.Command = type("Command", (), {"__init__": lambda *args, **kwargs: None})
gdb.COMMAND_USER = gdb.COMMAND_STATUS = gdb.COMMAND_DATA = 0
gdb.COMMAND_STACK = gdb.COMPLETE_EXPRESSION = 0
gdb.TYPE_CODE_PTR = 1
gdb.TYPE_CODE_STRUCT = 2
gdb.TYPE_CODE_REF = 3
gdb.TYPE_CODE_RVALUE_REF = 4
gdb.pretty_printers = []
gdb.events = SimpleNamespace(**{
    name: SimpleNamespace(connect=Mock())
    for name in (
        "stop", "cont", "exited", "new_objfile", "clear_objfiles",
        "inferior_deleted", "memory_changed", "register_changed",
        "new_thread", "thread_exited",
    )
})
gdb.execute = Mock()
gdb.selected_inferior = Mock()
gdb.objfiles = Mock(return_value=[])
gdb.lookup_type = Mock()
gdb.Value = Mock()
sys.modules["gdb"] = gdb

spec = importlib.util.spec_from_file_location(
    "llgo_plugin", Path(__file__).with_name("llgo_plugin.py"))
plugin = importlib.util.module_from_spec(spec)
spec.loader.exec_module(plugin)


class FakeMemory:
    def __init__(self):
        self.regions = {}

    def put(self, addr, data):
        self.regions[addr] = bytes(data)

    def read(self, addr, size):
        for base, data in self.regions.items():
            if base <= addr and addr + size <= base + len(data):
                off = addr - base
                return memoryview(data[off:off + size])
        raise RuntimeError(f"unmapped memory at 0x{addr:x}+{size}")


class FakeType:
    def __init__(self, name, code=gdb.TYPE_CODE_STRUCT, sizeof=8,
                 alignof=8, target_type=None, fields=()):
        self._name = name
        self.code = code
        self.sizeof = sizeof
        self.alignof = alignof
        self._target = target_type
        self._fields = [SimpleNamespace(name=f) for f in fields]

    def strip_typedefs(self):
        return self

    def target(self):
        return self._target

    def pointer(self):
        return FakeType(self._name + " *", code=gdb.TYPE_CODE_PTR,
                        sizeof=8, alignof=8, target_type=self)

    def fields(self):
        return self._fields

    def __str__(self):
        return self._name


class FakeValue:
    def __init__(self, vtype, int_val=None, children=None, mem=None):
        self.type = vtype
        self._int = int_val
        self._children = children or {}
        self._mem = mem

    def __int__(self):
        if self._int is None:
            raise TypeError("not an int")
        return self._int

    def __getitem__(self, name):
        if name not in self._children:
            raise KeyError(name)
        return self._children[name]

    def __add__(self, index):
        elem_sz = self.type.target().sizeof
        return FakeValue(self.type, int_val=self._int + index * elem_sz, mem=self._mem)

    def cast(self, new_type):
        return FakeValue(new_type, int_val=self._int, mem=self._mem)

    def dereference(self):
        target = self.type.target()
        raw = self._mem.read(self._int, target.sizeof).tobytes()
        if target.sizeof == 8:
            return FakeValue(target, int_val=int.from_bytes(raw, "little"), mem=self._mem)
        return FakeValue(target, int_val=int.from_bytes(raw, "little"), mem=self._mem)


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
    # 64-bit internal/abi.Type is 48 bytes.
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
        # Placeholder slot; caller patches absolute pointer if needed.
        buf.extend(b"\x00" * 8)
        struct.pack_into("<i", buf, 40, (1 << 29) | slot_off)
        return bytes(buf), name_off, slot_off
    str_off = len(buf)
    buf.extend(name_bytes)
    struct.pack_into("<i", buf, 40, str_off)
    return bytes(buf), str_off, None


class PluginTests(unittest.TestCase):
    def setUp(self):
        plugin._invalidate_caches()
        self.mem = FakeMemory()
        self.record = b"LLGODBG\0" + bytes([1, 1, 4, 1, 0, 8, 1, 0])
        self.mem.put(0x1000, self.record)
        self.inferior = SimpleNamespace(
            num=1, pid=2,
            architecture=lambda: SimpleNamespace(name=lambda: "aarch64"),
            read_memory=self.mem.read,
            threads=Mock(return_value=[]),
        )
        gdb.selected_inferior.return_value = self.inferior
        gdb.lookup_type.reset_mock()
        gdb.lookup_type.side_effect = None
        gdb.lookup_type.return_value = FakeType("void", sizeof=8)
        gdb.execute.reset_mock()
        gdb.execute.side_effect = None
        self.symbols = {"__llgo_debugger_abi_v1": 0x1000}
        self.addr_to_sym = {}

        def fake_execute(cmd, **_kwargs):
            if cmd == "show endian":
                return "The target is little endian."
            if cmd.startswith("info address "):
                sym = cmd[len("info address "):]
                if sym in self.symbols:
                    return f'Symbol "{sym}" is at 0x{self.symbols[sym]:x}.'
                raise gdb.error("No symbol")
            if cmd.startswith("info variables "):
                return ""
            if cmd.startswith("info symbol "):
                addr = int(cmd[len("info symbol "):], 16)
                if addr in self.addr_to_sym:
                    return f"{self.addr_to_sym[addr]} in section .text"
                return "No symbol matches"
            return ""

        gdb.execute.side_effect = fake_execute
        self.info = plugin.TargetInfo(
            schema_version=1, runtime_layout_version=4, llgo_abi_version=1,
            architecture="aarch64", pointer_size=8, byte_order="little",
            record_version=1,
        )
        self.layout = plugin.LLGO_RUNTIME_LAYOUTS[4]

    def test_record_discovery_and_validation(self):
        info = plugin.inspect_target()
        self.assertTrue(info.supported)
        self.assertEqual(info.runtime_layout_version, 4)
        self.assertIn("runtime layout v4", plugin.target_status(info))

        # Reject outdated v2 layout record.
        plugin._invalidate_caches()
        self.mem.put(0x1000, b"LLGODBG\0" + bytes([1, 1, 2, 1, 0, 8, 1, 0]))
        bad = plugin.inspect_target()
        self.assertFalse(bad.supported)
        self.assertIn("Unsupported LLGo debugger ABI", plugin.target_status(bad))

    def test_pointer_read_rejects_unknown_byte_order(self):
        self.mem.put(0x2000, bytes([1, 2, 3, 4]))
        self.assertIsNone(plugin._read_pointer(0x2000, 8, "unknown"))
        self.assertEqual(plugin._read_pointer(0x2000, 4, "little"), 0x04030201)
        self.assertEqual(plugin._read_pointer(0x2000, 4, "big"), 0x01020304)

    def test_string_and_slice_printers(self):
        self.mem.put(0x3000, b"hello llgo")
        u8_ptr = FakeType("uint8", sizeof=1).pointer()
        int_t = FakeType("int", sizeof=8)
        s_val = FakeValue(
            FakeType("string", fields=("data", "len")),
            children={
                "data": FakeValue(u8_ptr, int_val=0x3000, mem=self.mem),
                "len": FakeValue(int_t, int_val=10),
            },
        )
        printer = plugin.StringPrinter(s_val, self.layout)
        self.assertEqual(printer.to_string(), "hello llgo")

        # Unnamed slice struct {data, len, cap} emitted by dev debug_types.go.
        self.mem.put(0x3100, struct.pack("<qqq", 11, 22, 33))
        i64_t = FakeType("int64", sizeof=8)
        sl_val = FakeValue(
            FakeType("", fields=("data", "len", "cap")),
            children={
                "data": FakeValue(i64_t.pointer(), int_val=0x3100, mem=self.mem),
                "len": FakeValue(int_t, int_val=3),
                "cap": FakeValue(int_t, int_val=4),
            },
        )
        sl_printer = plugin.SlicePrinter(sl_val, self.layout)
        self.assertEqual(sl_printer.to_string(), "len=3 cap=4")
        kids = [(k, int(v)) for k, v in sl_printer.children()]
        self.assertEqual(kids, [("[0]", 11), ("[1]", 22), ("[2]", 33)])

    def test_interface_eface_and_iface_abi_name_decoding(self):
        # eface with TFlagExtraStar (2) stripping leading '*'
        raw_t, _, _ = make_abi_type_bytes(16, 24, "*main.Prefix", tflag=2)
        self.mem.put(0x4000, raw_t)
        vptr = FakeType("void").pointer()
        eface = FakeValue(
            FakeType("any", fields=("tab", "data")),
            children={
                "tab": FakeValue(vptr, int_val=0x4000),
                "data": FakeValue(vptr, int_val=0x4900),
            },
        )
        self.assertEqual(
            plugin.InterfacePrinter(eface, self.layout, self.info).to_string(),
            "type=main.Prefix",
        )

        # iface through abi.ITab {Inter, Type, Hash, Fun} with indirect Str slot
        inter_t, _, _ = make_abi_type_bytes(16, 20, "main.Greeter")
        self.mem.put(0x4200, inter_t)
        conc_t, name_off, slot_off = make_abi_type_bytes(8, 22, "*main.Counter", use_indir=True)
        conc_buf = bytearray(conc_t)
        struct.pack_into("<Q", conc_buf, slot_off, 0x4300 + name_off)
        self.mem.put(0x4300, conc_buf)
        itab = struct.pack("<QQI4xQ", 0x4200, 0x4300, 0xABCD, 0x5000)
        self.mem.put(0x4400, itab)
        iface = FakeValue(
            FakeType("interface", fields=("tab", "data")),
            children={
                "tab": FakeValue(vptr, int_val=0x4400),
                "data": FakeValue(vptr, int_val=0x4900),
            },
        )
        self.assertEqual(
            plugin.InterfacePrinter(iface, self.layout, self.info).to_string(),
            "type=*main.Counter",
        )

        # nil interface
        nil_iface = FakeValue(
            FakeType("any", fields=("tab", "data")),
            children={"tab": FakeValue(vptr, int_val=0), "data": FakeValue(vptr, int_val=0)},
        )
        self.assertEqual(
            plugin.InterfacePrinter(nil_iface, self.layout, self.info).to_string(),
            "nil",
        )

    def test_function_printer_funcval(self):
        self.mem.put(0x5000, struct.pack("<Q", 0x6000))
        self.mem.put(0x5010, struct.pack("<Q", 0x6010))
        self.mem.put(0x5020, struct.pack("<Q", 0x6020))
        self.mem.put(0x5030, struct.pack("<Q", 0x6030))
        self.addr_to_sym[0x6000] = "main.addOne"
        self.addr_to_sym[0x6010] = "main.debuggerFixtures$func1"
        self.addr_to_sym[0x6020] = "(*main.Counter).Add$bound"
        self.addr_to_sym[0x6030] = "main.debuggerFixtures$mval1"
        fn_t = FakeType("func(int) int", code=gdb.TYPE_CODE_PTR, sizeof=8)
        self.assertEqual(
            plugin.FunctionPrinter(FakeValue(fn_t, int_val=0), self.layout, self.info).to_string(),
            "nil")
        self.assertEqual(
            plugin.FunctionPrinter(FakeValue(fn_t, int_val=0x5000), self.layout, self.info).to_string(),
            "main.addOne")
        self.assertEqual(
            plugin.FunctionPrinter(FakeValue(fn_t, int_val=0x5010), self.layout, self.info).to_string(),
            "main.debuggerFixtures$func1 (closure)")
        self.assertEqual(
            plugin.FunctionPrinter(FakeValue(fn_t, int_val=0x5020), self.layout, self.info).to_string(),
            "(*main.Counter).Add$bound (bound method)")
        self.assertEqual(
            plugin.FunctionPrinter(FakeValue(fn_t, int_val=0x5030), self.layout, self.info).to_string(),
            "main.debuggerFixtures$mval1 (bound method)")

    def test_swissmap_small_and_directory(self):
        i64_t = FakeType("int64", sizeof=8, alignof=8)
        gdb.lookup_type.side_effect = lambda name: i64_t if name == "int64" else FakeType("void")
        gdb.Value.side_effect = lambda addr: FakeValue(i64_t.pointer(), int_val=addr, mem=self.mem)

        # 1. Small map (dirLen == 0, dirPtr -> single 8-slot group)
        # Group: 8B ctrl + 8 * (int64 key, int64 val) = 136B
        grp = bytearray(136)
        grp[0:8] = bytes([0x12, 0x80, 0xFE, 0x34, 0x80, 0x80, 0x80, 0x80])
        struct.pack_into("<qq", grp, 8 + 0 * 16, 101, 1001)
        struct.pack_into("<qq", grp, 8 + 3 * 16, 202, 2002)
        self.mem.put(0x7100, grp)
        small_map = struct.pack("<QQQqBBBB4xQ", 2, 0x99, 0x7100, 0, 0, 64, 0, 0, 0)
        self.mem.put(0x7000, small_map)
        map_val = FakeValue(FakeType("map[int64]int64", code=gdb.TYPE_CODE_PTR), int_val=0x7000)
        mp = plugin.MapPrinter(map_val, self.layout, self.info)
        self.assertEqual(mp.to_string(), "len=2")
        kids = [(k, int(v)) for k, v in mp.children()]
        self.assertEqual(kids, [("key[0]", 101), ("value[0]", 1001), ("key[1]", 202), ("value[1]", 2002)])

        # 2. Multi-table directory with duplicate table pointer deduplication
        grp2 = bytearray(136)
        grp2[0:8] = bytes([0x80, 0x05, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80])
        struct.pack_into("<qq", grp2, 8 + 1 * 16, 303, 3003)
        self.mem.put(0x7400, grp2)
        # table (32B): used=1, cap=8, growthLeft=6, localDepth=1, pad, index=0, data=0x7400, lengthMask=0
        tbl = struct.pack("<HHHBx q QQ".replace(" ", ""), 1, 8, 6, 1, 0, 0x7400, 0)
        self.mem.put(0x7300, tbl)
        # directory of 2 pointers both pointing to tbl 0x7300
        self.mem.put(0x7200, struct.pack("<QQ", 0x7300, 0x7300))
        dir_map = struct.pack("<QQQqBBBB4xQ", 1, 0x99, 0x7200, 2, 1, 63, 0, 0, 0)
        self.mem.put(0x7050, dir_map)
        mp2 = plugin.MapPrinter(
            FakeValue(FakeType("map[int64]int64", code=gdb.TYPE_CODE_PTR), int_val=0x7050),
            self.layout, self.info)
        self.assertEqual(mp2.to_string(), "len=1")
        kids2 = [(k, int(v)) for k, v in mp2.children()]
        self.assertEqual(kids2, [("key[0]", 303), ("value[0]", 3003)])

    def test_rtchan_ring_buffer_and_closed(self):
        i64_t = FakeType("int64", sizeof=8, alignof=8)
        gdb.lookup_type.side_effect = lambda name: i64_t if name == "int64" else FakeType("void")
        gdb.Value.side_effect = lambda addr: FakeValue(i64_t.pointer(), int_val=addr, mem=self.mem)

        # Ring buffer of cap=3, qcount=2, recvIdx=2 -> slots [2], [0]
        self.mem.put(0x8100, struct.pack("<qqq", 99, 0, 88))
        ch_buf = bytearray(88)
        struct.pack_into("<IIQQqqqBB2xI", ch_buf, 0,
                         0, 2, 0x8100, 8, 3, 1, 2, 1, 0, 1)
        self.mem.put(0x8000, ch_buf)
        ch_val = FakeValue(FakeType("chan int64", code=gdb.TYPE_CODE_PTR), int_val=0x8000)
        cp = plugin.ChannelPrinter(ch_val, self.layout, self.info)
        self.assertEqual(cp.to_string(), "len=2 cap=3 closed")
        kids = [(k, int(v)) for k, v in cp.children()]
        self.assertEqual(kids, [("[0]", 88), ("[1]", 99)])

    def test_stackless_goroutines_rtallg_coro_chain_and_cache(self):
        # Build rtSched (mainG @0 + mainInited @232), rtAllGPtr, rtAllGLen, and 2 worker Gs (1 waiting, 1 dead).
        self.symbols["runtime.rtSched"] = 0x9000
        self.symbols["runtime.rtAllGPtr"] = 0x9500
        self.symbols["runtime.rtAllGLen"] = 0x9508
        self.addr_to_sym[0xA000] = "main.main"
        self.addr_to_sym[0xA100] = "main.worker"
        self.addr_to_sym[0xA200] = "main.worker$resume"
        self.addr_to_sym[0xA300] = "runtime.chanrecvGo$resume"

        # mState at 0x9800 (cState=0, id=3)
        self.mem.put(0x9800, struct.pack("<ii", 0, 3))

        # Coroutine frame chain: root @0x9900 -> child @0x9940 -> nil
        self.mem.put(0x9900, struct.pack("<QQiI", 0x9940, 0xA200, 1, 0))
        self.mem.put(0x9940, struct.pack("<QQiI", 0, 0xA300, 1, 0))

        # mainG at 0x9000 (goid=1, status=2 running, role=1 main, execKind=1 stackless, m=0x9800, fn=0xA000) + mainInited=1 at +232
        sched = bytearray(240)
        struct.pack_into("<Q", sched, 24, 0x9800)  # m
        struct.pack_into("<Q", sched, 32, 1)       # goid
        struct.pack_into("<Q", sched, 40, 0xA000)  # fn
        struct.pack_into("<I", sched, 64, 1)       # execKind = gExecStackless
        sched[90] = 2                              # gRunning
        sched[92] = 1                              # role = gRoleMain
        sched[232] = 1                             # mainInited
        self.mem.put(0x9000, sched)

        # g2 at 0x9200 (goid=2, status=3 waiting, waitReason=2 chan receive, rootFrame=0x9900, funcval @0x9A00)
        self.mem.put(0x9A00, struct.pack("<Q", 0xA100))
        g2 = bytearray(232)
        struct.pack_into("<Q", g2, 8, 0x9900)   # rootFrame
        struct.pack_into("<Q", g2, 16, 0x9940)  # activeFrame
        struct.pack_into("<Q", g2, 32, 2)       # goid
        struct.pack_into("<Q", g2, 40, 0x9A00)  # fn (funcval)
        struct.pack_into("<I", g2, 64, 1)       # execKind = gExecStackless
        g2[90] = 3                              # gWaiting
        g2[91] = 2                              # waitReasonChanRecv
        g2[92] = 0                              # role = gRoleNormal
        g2[93] = 1                              # isFuncVal
        self.mem.put(0x9200, g2)

        # g3 at 0x9300 (goid=3, status=4 dead -> filtered out by default)
        g3 = bytearray(232)
        struct.pack_into("<Q", g3, 32, 3)
        g3[90] = 4
        self.mem.put(0x9300, g3)

        # rtAllG array at 0x9600: [0x9200, 0x9300]
        self.mem.put(0x9600, struct.pack("<QQ", 0x9200, 0x9300))
        self.mem.put(0x9500, struct.pack("<Q", 0x9600))
        self.mem.put(0x9508, struct.pack("<I", 2))

        live = plugin._goroutines()
        self.assertEqual([g["goid"] for g in live], [1, 2])
        self.assertEqual(live[0]["status_name"], "running")
        self.assertEqual(live[0]["m_id"], 3)
        self.assertTrue(live[0]["is_main"])
        self.assertEqual(live[0]["role"], 1)
        self.assertEqual(live[0]["exec_kind"], 1)
        self.assertFalse(live[1]["is_main"])
        self.assertEqual(live[1]["role"], 0)
        self.assertEqual(live[1]["exec_kind"], 1)
        self.assertEqual(live[1]["status_name"], "waiting")
        self.assertEqual(live[1]["wait_reason_name"], "chan receive")
        self.assertEqual(live[1]["fn_name"], "main.worker")
        self.assertEqual(
            [f["symbol"] for f in live[1]["frames"]],
            ["main.worker$resume", "runtime.chanrecvGo$resume"],
        )

        # Snapshot is cached until invalidated by GDB events.
        self.assertIs(plugin._goroutines(), live)
        for event_name in ("cont", "stop", "memory_changed", "thread_exited"):
            event = getattr(gdb.events, event_name)
            event.connect.call_args.args[0](None)
            self.assertIsNot(plugin._goroutines(), live)

        all_g = plugin._goroutines(include_dead=True)
        self.assertEqual([g["goid"] for g in all_g], [1, 2, 3])

        # Reject legacy v3 offset tables instead of fabricating v4 role/exec_kind.
        v3_offs = dict(self.layout["goroutine"]["offsets_64"])
        v3_offs.pop("role")
        v3_offs.pop("exec_kind")
        v3_offs["is_main"] = 92
        v3_offs["is_main_coro"] = 64
        v3_layout = dict(self.layout["goroutine"])
        v3_layout["offsets_64"] = v3_offs
        with self.assertRaises(gdb.GdbError):
            plugin._read_one_g(0x9000, self.info, v3_layout, {2: "running"}, {})


if __name__ == "__main__":
    unittest.main()
