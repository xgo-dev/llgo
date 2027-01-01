#!/usr/bin/env python3
"""Fold REL-style R_XTENSA_32 addends into the RELA addend field.

Two xtensa toolchain conventions the lld Xtensa backend does not follow:

1. The xtensa-esp-elf assembler emits R_XTENSA_32 relocations in RELA
   sections with r_addend = 0 while storing the addend in the section
   contents (REL convention), e.g. for switch jump tables. GNU ld adds the
   contents; lld uses r_addend only, so every jump-table entry collapses onto
   the section symbol and computed jumps land on the function entry. Fold the
   contents into r_addend.

2. Objects built with -mlongcalls (the toolchain's libstdc++/libgcc/libm and
   Espressif's prebuilt esp-sr archives) carry R_XTENSA_ASM_EXPAND relocation
   entries marking the expanded call macros. lld crashes in relocateAlloc on
   them. The entries are relaxation hints only - the paired SLOT0_OP and
   literal R_XTENSA_32 relocations already resolve the call - so drop them
   from the relocation table.

3. A few hand-written esp-sr assembly objects (the tie728 pointwise kernels
   and esp32s3_dsp.S.obj) declare their .iram1 section without the ALLOC
   flag. GNU ld still places it in the output section, but lld treats it as
   non-alloc and crashes in relocateNonAlloc on its SLOT0_OP relocations.
   Set SHF_ALLOC|SHF_EXECINSTR on flagless .iram* PROGBITS sections.

Works on object files and on archives (each member is rewritten in place).
"""
import os
import struct
import subprocess
import sys
import tempfile
import pathlib

SHT_RELA = 4
SHT_PROGBITS = 1
SHF_ALLOC = 2
SHF_EXECINSTR = 4
R_XTENSA_32 = 1
R_XTENSA_ASM_EXPAND = 11
AR = os.environ.get("AR", "llvm-ar")


def fix_elf(data: bytearray) -> int:
    if data[:4] != b"\x7fELF" or data[4] != 1 or data[5] != 1:
        return 0
    e_shoff, = struct.unpack_from("<I", data, 0x20)
    e_shentsize, e_shnum = struct.unpack_from("<HH", data, 0x2E)
    if e_shoff == 0:
        return 0
    sections = [struct.unpack_from("<IIIIIIIIII", data, e_shoff + i * e_shentsize)
                for i in range(e_shnum)]
    e_shstrndx = struct.unpack_from("<H", data, 0x32)[0]
    shstr_off = sections[e_shstrndx][4] if e_shstrndx < len(sections) else 0
    fixed = 0
    # flagless .iram* PROGBITS sections -> SHF_ALLOC|SHF_EXECINSTR
    for idx, sh in enumerate(sections):
        sh_name, sh_type, sh_flags = sh[0], sh[1], sh[2]
        if sh_type != SHT_PROGBITS or sh_flags != 0 or shstr_off == 0:
            continue
        end = data.index(b"\0", shstr_off + sh_name)
        name = data[shstr_off + sh_name:end].decode(errors="replace")
        if name.startswith(".iram"):
            struct.pack_into("<I", data, e_shoff + idx * e_shentsize + 8,
                             SHF_ALLOC | SHF_EXECINSTR)
            fixed += 1
    for idx, sh in enumerate(sections):
        _, sh_type, _, _, sh_offset, sh_size, _, sh_info, _, sh_entsize = sh
        if sh_type != SHT_RELA or sh_entsize != 12 or sh_info >= len(sections):
            continue
        target = sections[sh_info]
        if not (target[2] & SHF_ALLOC):
            continue
        t_off, t_size = target[4], target[5]
        keep = []
        dropped = 0
        folded = 0
        for j in range(sh_size // 12):
            ent = sh_offset + j * 12
            r_offset, r_info, r_addend = struct.unpack_from("<IIi", data, ent)
            r_type = r_info & 0xFF
            if r_type == R_XTENSA_ASM_EXPAND:
                dropped += 1
                continue
            if r_type == R_XTENSA_32 and r_offset + 4 <= t_size:
                val, = struct.unpack_from("<I", data, t_off + r_offset)
                if val != 0:
                    r_addend = (r_addend + val) & 0xFFFFFFFF
                    struct.pack_into("<I", data, t_off + r_offset, 0)
                    folded += 1
            keep.append((r_offset, r_info, r_addend))
        if dropped or folded:
            for j, (r_offset, r_info, r_addend) in enumerate(keep):
                struct.pack_into("<IIi", data, sh_offset + j * 12,
                                 r_offset, r_info, r_addend)
            if dropped:
                struct.pack_into("<I", data, e_shoff + idx * e_shentsize + 20,
                                 len(keep) * 12)
            fixed += dropped + folded
    return fixed


def fix_object(path: pathlib.Path) -> int:
    data = bytearray(path.read_bytes())
    n = fix_elf(data)
    if n:
        path.write_bytes(data)
    return n


def fix_archive(path: pathlib.Path) -> int:
    with tempfile.TemporaryDirectory() as td:
        subprocess.run([AR, "x", str(path)], cwd=td, check=True)
        total = 0
        names = []
        for f in sorted(os.listdir(td)):
            p = pathlib.Path(td) / f
            if f.endswith((".o", ".obj")):
                total += fix_object(p)
                names.append(f)
        if total == 0:
            return 0
        tmp_out = pathlib.Path(td) / "fixed.a"
        subprocess.run([AR, "rcs", str(tmp_out)] + [os.path.join(td, n) for n in names],
                       check=True)
        path.write_bytes(tmp_out.read_bytes())
        return total


def main():
    total = 0
    for arg in sys.argv[1:]:
        p = pathlib.Path(arg)
        if p.suffix == ".a":
            n = fix_archive(p)
        else:
            n = fix_object(p)
        if n:
            print(f"{p.name}: folded {n} R_XTENSA_32 addends")
        total += n
    print(f"total folded: {total}")


if __name__ == "__main__":
    main()
