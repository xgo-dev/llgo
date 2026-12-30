#!/usr/bin/env python3
"""Vendor the libstdc++/libgcc slice the esp32s3 espsr link needs.

Mirrors extract-gnu.py for the xtensa toolchain: compute the symbol closure
of the espsr archives for the C++ runtime and compiler-rt helpers, extract
only the defining members from the toolchain's libstdc++.a / libgcc.a into
../_lib-s3/libespsr_gnu.a.
"""
import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
LIB = os.path.join(HERE, "..", "_lib-s3")
TC = os.environ.get(
    "ESP_TC_BIN",
    os.path.expanduser(
        "~/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf/bin"
    ),
)
NM = os.path.join(TC, "xtensa-esp-elf-nm")
AR = os.path.join(TC, "xtensa-esp-elf-ar")

STDCPP = os.path.expanduser(
    "~/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf"
    "/xtensa-esp-elf/lib/esp32s3/libstdc++.a"
)
LIBGCC = os.path.expanduser(
    "~/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf"
    "/lib/gcc/xtensa-esp-elf/15.2.0/esp32s3/libgcc.a"
)
# The llgo xtensa newlib build has no libm archive; the esp-sr C++/C set
# calls a handful of libm functions (sin/cos/exp/log/pow/sqrt/floor/...).
# Pull their defining members from the toolchain's libm.a, which is built
# from the same newlib 4.3.0 sources as llgo's libc.
LIBM = os.path.expanduser(
    "~/.espressif/tools/xtensa-esp-elf/esp-15.2.0_20251204/xtensa-esp-elf"
    "/xtensa-esp-elf/lib/esp32s3/libm.a"
)

SRCS = ["libwakenet.a", "libdl_lib.a", "libc_speech_features.a",
        "libespsr_cpp_llgo.a", "libfbs_model.a", "libhufzip.a"]

WANTED = re.compile(
    r"^(_Z|__cxa_|__gxx|_Unwind_|__gcc_personality|"
    r"__terminate|__unexpected|__cxa_vec|"
    r"__xtensa_libgcc_window_spill|"
    r"__adddf3|__subdf3|__muldf3|__divdf3|__extendsfdf2|__truncdfsf2|"
    r"__fixdfsi|__fixunsdfsi|__floatsidf|__floatunsidf|__floatdidf|__floatdisf|"
    r"__gedf2|__gtdf2|__ltdf2|__ledf2|__eqdf2|__nedf2|__unorddf2|"
    r"__ashldi3|__ashrdi3|__lshrdi3|__divdi3|__udivdi3|__moddi3|__umoddi3|"
    r"__clzdi2|__clzsi2|__ctzdi2|__ctzsi2|__bswapsi2|__bswapdi2)"
)


def nm_syms(lib):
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
    return defined, members


def nm_undef(lib):
    out = subprocess.run([NM, lib], capture_output=True, text=True).stdout
    undef = set()
    for line in out.splitlines():
        m = line.split()
        if m and m[0] == "U":
            undef.add(m[-1])
    return undef


def main():
    os.chdir(LIB)
    undef, defined = set(), set()
    for lib in SRCS:
        d, _ = nm_syms(lib)
        defined |= d
        undef |= nm_undef(lib)
    wanted = {s for s in (undef - defined) if WANTED.match(s)}
    if not wanted:
        print("nothing to vendor")
        return 0

    workdir = "/tmp/espsr-gnu-extract-s3"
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
        for f in os.listdir(workdir):
            if f.endswith(".o"):
                out = subprocess.run([NM, os.path.join(workdir, f)],
                                     capture_output=True, text=True).stdout
                for line in out.splitlines():
                    m = line.split()
                    if m and m[0] == "U":
                        sym = m[-1]
                        if WANTED.match(sym) and sym not in covered:
                            wanted.add(sym)
    missing = {s for s in (wanted - covered)
               if not (s.startswith("_ZN2dl") or s.startswith("_ZN3fbs")
                       or s.startswith("_ZNK2dl") or s.startswith("_ZNK3fbs"))}
    if missing:
        print("unresolved:", sorted(missing), file=sys.stderr)
        return 1

    # libm closure: math symbols the espsr archives reference but no espsr
    # archive defines, resolved from the toolchain's libm.a.
    libm_d, libm_m = nm_syms(LIBM)
    all_def = defined | covered
    # Undefineds of the members already extracted (std/gcc) count too: the
    # C++ runtime pulls in math helpers (e.g. __fpclassifyd) the SRCS
    # archives never mention.
    extra_undef = set()
    for f in os.listdir(workdir):
        if f.endswith(".o"):
            out = subprocess.run([NM, os.path.join(workdir, f)],
                                 capture_output=True, text=True).stdout
            for line in out.splitlines():
                m = line.split()
                if m and m[0] == "U":
                    extra_undef.add(m[-1])
    # llgo's xtensa newlib libc has no libm next to it; these are the libm
    # symbols the libc itself references (strtod -> __fpclassifyd etc.).
    LIBC_MATH = {"__fpclassifyd", "__fpclassifyf", "ldexp", "nan", "nanf"}
    math_wanted = {s for s in ((undef | extra_undef | LIBC_MATH) - all_def)
                   if s in libm_d}
    math_covered = set()
    mrounds = 0
    while math_wanted - math_covered and mrounds < 10:
        mrounds += 1
        for mem, syms in sorted(libm_m.items()):
            if syms & (math_wanted - math_covered):
                subprocess.run([AR, "x", LIBM, mem], cwd=workdir, capture_output=True)
                math_covered |= syms
        for f in os.listdir(workdir):
            if f.endswith(".o"):
                out = subprocess.run([NM, os.path.join(workdir, f)],
                                     capture_output=True, text=True).stdout
                for line in out.splitlines():
                    m = line.split()
                    if m and m[0] == "U":
                        sym = m[-1]
                        if sym in libm_d and sym not in math_covered:
                            math_wanted.add(sym)
    math_missing = math_wanted - math_covered
    if math_missing:
        print("unresolved libm:", sorted(math_missing), file=sys.stderr)
        return 1
    covered |= math_covered
    out = os.path.join(LIB, "libespsr_gnu.a")
    if os.path.exists(out):
        os.remove(out)
    objs = sorted(f for f in os.listdir(workdir) if f.endswith(".o"))
    subprocess.run([AR, "rcs", out] + [os.path.join(workdir, f) for f in objs], check=True)
    print(f"vendored {out}: {len(objs)} members, {len(covered)} symbols")
    return 0


if __name__ == "__main__":
    sys.exit(main())
