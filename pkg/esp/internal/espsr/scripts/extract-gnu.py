#!/usr/bin/env python3
"""Vendor the libstdc++/libgcc slice the espsr link needs.

The compiled esp-sr C++ set (dl::Model, module ops, fbs_loader) references
the toolchain's C++ runtime and compiler-rt helpers: operator new/delete,
the std::map red-black-tree algorithms, exception stubs, soft-double
intrinsics. Linking the whole 11 MB libstdc++.a would drag the toolchain's
own libc along (duplicate __retarget_lock_* against llgo's newlib), so this
script computes the symbol closure of the espsr archive set and extracts
only the defining members into _lib/libespsr_gnu.a - a fixed, in-tree
artifact like the other archives (see MANIFEST.sha256).

Run it whenever the compiled set grows: build-espsr.sh first, then
  python3 scripts/extract-gnu.py
"""
import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
LIB = os.path.join(HERE, "..", "_lib")
TC = os.environ.get(
    "ESP_TC_BIN",
    os.path.expanduser(
        "~/.espressif/tools/riscv32-esp-elf/esp-14.4.0_20261030/riscv32-esp-elf/bin"
    ),
)
NM = os.path.join(TC, "riscv32-esp-elf-nm")
AR = os.path.join(TC, "riscv32-esp-elf-ar")

# the toolchain's ilp32f newlib-variant archives
STDCPP = os.path.expanduser(
    "~/.espressif/tools/riscv32-esp-elf/esp-14.4.0_20261030/riscv32-esp-elf"
    "/riscv32-esp-elf/lib/rv32imafc_zicsr/ilp32f/libstdc++.a"
)
LIBGCC = os.path.expanduser(
    "~/.espressif/tools/riscv32-esp-elf/esp-14.4.0_20261030/riscv32-esp-elf"
    "/lib/gcc/riscv32-esp-elf/14.4.0/rv32imafc_zicsr/ilp32f/libgcc.a"
)

SRCS = ["_lib/libwakenet.a", "_lib/libdl_lib.a", "_lib/libc_speech_features.a",
        "_lib/libespsr_cpp_llgo.a", "_lib/libfbs_model.a", "_lib/libhufzip.a"]

# what the branch's newlib / runtime won't carry: c++ runtime + gcc helpers
WANTED = re.compile(
    r"^(_Z|__cxa_|__gxx|_Unwind_|__gcc_personality|"
    r"__terminate|__unexpected|__cxa_vec|"
    r"__adddf3|__subdf3|__muldf3|__divdf3|__extendsfdf2|__truncdfsf2|"
    r"__fixdfsi|__fixunsdfsi|__floatsidf|__floatunsidf|__floatdidf|__floatdisf|"
    r"__gedf2|__gtdf2|__ltdf2|__ledf2|__eqdf2|__nedf2|__unorddf2|"
    r"__ashldi3|__ashrdi3|__lshrdi3|__divdi3|__udivdi3|__moddi3|__umoddi3|"
    r"__clzdi2|__clzsi2|__clz_tab|__ctzdi2|__ctzsi2|__bswapsi2|__bswapdi2)"
)


def nm_syms(lib):
    """(defined set, {member: defined-set}) for an archive."""
    out = subprocess.run([NM, lib], capture_output=True, text=True).stdout
    defined = set()
    members = {}
    cur = None
    for line in out.splitlines():
        if line.endswith(":"):
            cur = line[:-1]
            continue
        m = line.split()
        if len(m) < 2:
            continue
        if len(m) >= 3 and m[1] in "TtWwVvDdRrBbGg":
            defined.add(m[2])
            members.setdefault(cur, set()).add(m[2])
        elif m[0] == "U" or (len(m) == 2 and m[0] == "u"):
            pass  # undefined handled by the caller over the whole archive
    return defined, members


def nm_undef(lib):
    out = subprocess.run([NM, lib], capture_output=True, text=True).stdout
    undef = set()
    for line in out.splitlines():
        m = line.split()
        if m and m[0] == "U":
            undef.add(m[-1])
        elif line.strip().endswith(" U") is False and " U " in line:
            undef.add(line.rsplit(" ", 1)[-1])
    return undef


def main():
    os.chdir(os.path.join(HERE, ".."))
    undef, defined = set(), set()
    for lib in SRCS:
        d, _ = nm_syms(lib)
        defined |= d
        undef |= nm_undef(lib)
    wanted = {s for s in (undef - defined) if WANTED.match(s)}
    if not wanted:
        print("nothing to vendor")
        return 0

    workdir = "/tmp/espsr-gnu-extract"
    subprocess.run(["rm", "-rf", workdir], check=True)
    os.makedirs(workdir)
    std_d, std_m = nm_syms(STDCPP)
    gcc_d, gcc_m = nm_syms(LIBGCC)
    covered = set()
    rounds = 0
    while wanted - covered and rounds < 20:
        rounds += 1
        for mem, syms in sorted(std_m.items()):
            if syms & (wanted - covered):
                subprocess.run([AR, "x", STDCPP, mem], cwd=workdir, capture_output=True)
                covered |= syms
        for mem, syms in sorted(gcc_m.items()):
            if syms & (wanted - covered):
                subprocess.run([AR, "x", LIBGCC, mem], cwd=workdir, capture_output=True)
                covered |= syms
        # newly picked members carry their own undefineds; re-scan them
        for f in os.listdir(workdir):
            if f.endswith(".o"):
                out = subprocess.run([NM, os.path.join(workdir, f)], capture_output=True, text=True).stdout
                for line in out.splitlines():
                    m = line.split()
                    if m and m[0] == "U":
                        sym = m[-1]
                        if WANTED.match(sym) and sym not in covered:
                            wanted.add(sym)
    # non-runtime leftovers (esp-dl/fbs symbols) resolve from the other
    # archives on the real link; only complain about runtime names
    missing = {s for s in (wanted - covered)
               if not (s.startswith("_ZN2dl") or s.startswith("_ZN3fbs")
                       or s.startswith("_ZNK2dl") or s.startswith("_ZNK3fbs"))}
    if missing:
        print("unresolved:", sorted(missing), file=sys.stderr)
        return 1
    out = os.path.join("_lib", "libespsr_gnu.a")
    if os.path.exists(out):
        os.remove(out)
    objs = sorted(f for f in os.listdir(workdir) if f.endswith(".o"))
    subprocess.run([AR, "rcs", out] + [os.path.join(workdir, f) for f in objs], check=True)
    print(f"vendored {out}: {len(objs)} members, {len(covered)} symbols")
    return 0


if __name__ == "__main__":
    sys.exit(main())
