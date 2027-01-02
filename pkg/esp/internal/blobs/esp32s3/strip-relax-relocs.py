#!/usr/bin/env python3
"""Strip R_XTENSA_ASM_EXPAND relocations from ELF32 Xtensa objects.

R_XTENSA_ASM_EXPAND is a GNU-ld linker relaxation hint (lld ignores it:
its getRelExpr returns R_NONE for it). The Espressif LLVM 23.1 lld build
still calls getRelocTargetVA() for R_NONE relocations during relocateAlloc,
which hits llvm_unreachable("invalid expression") and crashes. Removing the
hint relocations from the prebuilt blobs keeps the link working and does not
change code semantics (lld does no Xtensa relaxation).

Usage: strip-relax-relocs.py <file.o> [...]
Rewrites the given ELF32 little-endian relocatable files in place.
"""

import struct
import sys

SHT_NULL = 0
SHT_RELA = 4
SHT_NOBITS = 8
R_XTENSA_ASM_EXPAND = 11


def strip_object(path):
    data = bytearray(open(path, "rb").read())
    if data[:4] != b"\x7fELF" or data[4] != 1 or data[5] != 1:
        raise SystemExit(f"{path}: not ELF32 little-endian")
    (e_type, _e_machine, _e_version, _e_entry, _e_phoff, e_shoff, _e_flags,
     _e_ehsize, _e_phentsize, _e_phnum, e_shentsize, e_shnum,
     e_shstrndx) = struct.unpack_from("<HHIIIIIHHHHHH", data, 16)

    shdrs = []
    for i in range(e_shnum):
        off = e_shoff + i * e_shentsize
        (sh_name, sh_type, sh_flags, sh_addr, sh_offset, sh_size,
         sh_link, sh_info, sh_addralign, sh_entsize) = struct.unpack_from(
             "<IIIIIIIIII", data, off)
        shdrs.append([sh_name, sh_type, sh_flags, sh_addr, sh_offset,
                      sh_size, sh_link, sh_info, sh_addralign, sh_entsize])

    changed = False
    contents = []
    for sh in shdrs:
        sh_type, sh_offset, sh_size = sh[1], sh[4], sh[5]
        if sh_type in (SHT_NULL, SHT_NOBITS):
            contents.append(None)
            continue
        blob = bytearray(data[sh_offset:sh_offset + sh_size])
        if sh_type == SHT_RELA:
            entsize = sh[9] or 12
            keep = bytearray()
            for pos in range(0, len(blob), entsize):
                r_info = struct.unpack_from("<I", blob, pos + 4)[0]
                if (r_info & 0xff) == R_XTENSA_ASM_EXPAND:
                    changed = True
                    continue
                keep += blob[pos:pos + entsize]
            blob = keep
            sh[5] = len(blob)
        contents.append(blob)

    if not changed:
        return False

    # Rebuild the file: ehdr, then sections in original file-offset order,
    # then the section header table. Section indices are unchanged.
    out = bytearray(data[:52])
    order = sorted(
        (i for i in range(1, e_shnum) if contents[i] is not None),
        key=lambda i: shdrs[i][4])
    for i in order:
        sh = shdrs[i]
        align = max(sh[8], 1)
        while len(out) % align:
            out += b"\0"
        sh[4] = len(out)
        out += contents[i]
    # NOBITS sections: point them at the current end of file.
    for i in range(1, e_shnum):
        if contents[i] is None:
            shdrs[i][4] = len(out)

    while len(out) % 4:
        out += b"\0"
    new_shoff = len(out)
    for sh in shdrs:
        out += struct.pack("<IIIIIIIIII", *sh)
    struct.pack_into("<I", out, 32, new_shoff)
    open(path, "wb").write(out)
    return True


def main():
    if len(sys.argv) < 2:
        raise SystemExit(__doc__)
    stripped = sum(1 for path in sys.argv[1:] if strip_object(path))
    if stripped:
        print(f"stripped R_XTENSA_ASM_EXPAND from {stripped} object(s)")


if __name__ == "__main__":
    main()
