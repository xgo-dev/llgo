#!/usr/bin/env python3
"""Fix R_XTENSA_32 references to literal-pooled function sections.

xtensa GCC with -mtext-section-literals places a function's literal pool at
the start of its .text.<func> section, so the code starts after the pool.
References to static functions go through the section symbol (STT_SECTION),
and GCC emits them with addend 0, i.e. the section start. GNU ld's Xtensa
relaxation maps those references to the code after the literal pool; lld
does not relax, so the reference would point at the pool data instead of the
code.

The .xt.prop property table marks literal-pool ranges (XTENSA_PROP_LITERAL).
This script reads it, finds the leading literal pool of each executable
section, and adds the pool size to R_XTENSA_32 relocations against that
section's symbol whose addend is 0.

It also folds the relocated word's field content into the RELA addend for
every R_XTENSA_32 relocation: Xtensa keeps the addend in the word (GNU ld
adds it to the RELA addend), while lld only reads the RELA addend. Without
this, offsets such as &eloop.state (+28) collapse to &eloop.

Usage: fix-pool-relocs.py <file.o> [...]
Rewrites the given ELF32 little-endian relocatable files in place.
"""

import struct
import sys

SHT_SYMTAB = 2
SHT_RELA = 4
SHT_NOBITS = 8
STT_SECTION = 3
R_XTENSA_32 = 1
XTENSA_PROP_LITERAL = 0x1


class Elf:
    def __init__(self, path):
        self.path = path
        self.data = bytearray(open(path, "rb").read())
        if self.data[:4] != b"\x7fELF" or self.data[4] != 1 or self.data[5] != 1:
            raise SystemExit(f"{path}: not ELF32 little-endian")
        (self.shnum,) = struct.unpack_from("<H", self.data, 48)
        (self.shstrndx,) = struct.unpack_from("<H", self.data, 50)
        (self.shoff,) = struct.unpack_from("<I", self.data, 32)
        self.shdrs = [
            list(struct.unpack_from("<IIIIIIIIII", self.data,
                                    self.shoff + i * 40))
            for i in range(self.shnum)
        ]
        shstr = self.shdrs[self.shstrndx]
        self.strtab = bytes(self.data[shstr[4]:shstr[4] + shstr[5]])
        self.names = [self._str(sh[0]) for sh in self.shdrs]
        self.syms = []
        for sh in self.shdrs:
            if sh[1] == SHT_SYMTAB:
                entsize = sh[9] or 16
                for i in range(sh[5] // entsize):
                    self.syms.append(struct.unpack_from(
                        "<IIIBBH", self.data, sh[4] + i * entsize))
                break

    def _str(self, off):
        end = self.strtab.index(b"\0", off)
        return self.strtab[off:end].decode()

    def section(self, name):
        for i, n in enumerate(self.names):
            if n == name:
                return i
        return None

    def rela_entries(self, sec_index):
        sh = self.shdrs[sec_index]
        entsize = sh[9] or 12
        for pos in range(sh[4], sh[4] + sh[5], entsize):
            yield pos, struct.unpack_from("<IIi", self.data, pos)


def literal_pool_prefixes(elf):
    """Map executable section index -> size of its leading literal pool.

    A function's pool is described by several adjacent .xt.prop literal
    ranges (the compiler splits the pool at every branch target boundary),
    so the prefix is the end of the contiguous literal coverage starting
    at offset 0, not just the first range.
    """
    prop = elf.section(".xt.prop")
    rela = elf.section(".rela.xt.prop")
    if prop is None or rela is None:
        return {}
    relocs = {r_off: (info >> 8, addend)
              for _, (r_off, info, addend) in elf.rela_entries(rela)}
    ranges = {}
    psh = elf.shdrs[prop]
    for off in range(0, psh[5], 12):
        addr, size, flags = struct.unpack_from("<III", elf.data, psh[4] + off)
        if not (flags & XTENSA_PROP_LITERAL):
            continue
        rel = relocs.get(off)
        if rel is None:
            continue
        symidx, addend = rel
        if symidx >= len(elf.syms):
            continue
        sec_index = elf.syms[symidx][5]
        ranges.setdefault(sec_index, []).append((addend + addr, size))
    prefixes = {}
    for sec_index, rs in ranges.items():
        end = 0
        for start, size in sorted(rs):
            if start > end:
                break
            end = max(end, start + size)
        if end:
            prefixes[sec_index] = end
    return prefixes


def fix_object(path):
    elf = Elf(path)
    prefixes = literal_pool_prefixes(elf)
    patched = 0
    for i, sh in enumerate(elf.shdrs):
        if sh[1] != SHT_RELA:
            continue
        if elf.names[i].startswith(".rela.xt."):
            continue
        target = elf.shdrs[sh[7]]  # sh_info = relocated section
        for pos, (r_off, info, addend) in elf.rela_entries(i):
            if (info & 0xff) != R_XTENSA_32:
                continue
            # Xtensa keeps the addend in the relocated word as well (GNU ld
            # adds the field content to the RELA addend); lld only looks at
            # the RELA addend, so fold the field content into it.
            if target[1] != SHT_NOBITS and r_off + 4 <= target[5]:
                field = struct.unpack_from("<i", elf.data,
                                           target[4] + r_off)[0]
                if field != 0:
                    struct.pack_into("<i", elf.data, pos + 8, addend + field)
                    struct.pack_into("<I", elf.data, target[4] + r_off, 0)
                    addend += field
                    patched += 1
            if addend != 0:
                continue
            symidx = info >> 8
            if symidx >= len(elf.syms):
                continue
            st_name, st_value, st_size, st_info, st_other, st_shndx = \
                elf.syms[symidx]
            if (st_info & 0xf) != STT_SECTION:
                continue
            prefix = prefixes.get(st_shndx, 0)
            if prefix <= 0:
                continue
            struct.pack_into("<i", elf.data, pos + 8, prefix)
            patched += 1
    if patched:
        open(path, "wb").write(elf.data)
    return patched


def main():
    if len(sys.argv) < 2:
        raise SystemExit(__doc__)
    total = 0
    for path in sys.argv[1:]:
        total += fix_object(path)
    if total:
        print(f"adjusted {total} R_XTENSA_32 relocation(s) past literal pools")


if __name__ == "__main__":
    main()
