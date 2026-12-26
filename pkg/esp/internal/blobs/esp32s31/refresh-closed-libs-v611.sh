#!/usr/bin/env bash
# Re-vendor the closed-source BT archives for the v6.1.1 source-blob era:
# extract from the IDF tree at full member count, then resolve the two
# overlaps the full set has with what this repo builds itself:
#
#   1. float ABI: the extract step pins every member to ilp32f (the
#      esp32s31-f* target world; ld.lld refuses mixed flavors).
#   2. duplicate definitions: a few closed members define the same api_*
#      globals the open build (libbluedroid_btdm.a) and the llgo-compiled
#      shims define. Pure duplicates are dropped; a member that also
#      carries brk_sym_* anchors the btdm_broker needs stays, and its
#      colliding globals are localized (made non-exporting) instead.
#
# Run AFTER build-bluedroid-v611.sh (it reads the open archive's symbol
# set). Idempotent.
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"

IDF_PATH="$IDF_PATH" bash "$DIR/extract-idf-v611.sh"
python3 - "$DIR/_lib" <<'PY'
import subprocess, os, sys, tempfile, shutil, glob

AR = "/opt/homebrew/opt/llvm/bin/llvm-ar"
NM = "/opt/homebrew/opt/llvm/bin/llvm-nm"
OC = "/opt/homebrew/opt/llvm/bin/llvm-objcopy"
LIB = sys.argv[1]
CACHE = os.path.expanduser(
    "~/Library/Caches/llgo/build/riscv32-esp-elf-ilp32f/github.com/xgo-dev/llgo")

def defined_global(a):
    syms = set()
    out = subprocess.run([NM, "--defined-only", "-g", a], capture_output=True, text=True)
    for line in out.stdout.splitlines():
        parts = line.split()
        if len(parts) >= 3 and parts[1] in "TDRB":
            syms.add(parts[2])
    return syms

# The open build's own definitions: libbluedroid_btdm.a plus every
# llgo-compiled wrapper archive (shims + glue) currently in the cache.
ours = defined_global(f"{LIB}/libbluedroid_btdm.a")
for a in (glob.glob(f"{CACHE}/pkg/esp/internal/bluedroid/*.a")
          + glob.glob(f"{CACHE}/pkg/esp/bt/*.a")
          + glob.glob(f"{CACHE}/pkg/esp/bt/a2dpsrc/*.a")):
    ours |= defined_global(a)

# The broker's brk_sym_* anchors, referenced from the open build.
refs = subprocess.run([NM, "-u", "-g", f"{LIB}/libbluedroid_btdm.a"],
                      capture_output=True, text=True).stdout
brk_needed = {l.split()[1] for l in refs.splitlines()
              if len(l.split()) >= 2 and l.split()[1].startswith("brk_sym_")}

work = tempfile.mkdtemp()
for arch in ["libble_app.a", "libbredr_app.a", "libbtdm_common.a",
             "libbtbb.a", "libphy.a", "libcoexist.a"]:
    path = f"{LIB}/{arch}"
    ms = subprocess.run([AR, "t", path], capture_output=True, text=True).stdout.split()
    mdir = os.path.join(work, arch); os.makedirs(mdir)
    keep, local = [], 0
    for m in ms:
        src = os.path.join(mdir, m)
        subprocess.run([AR, "p", path, m], stdout=open(src, "wb"))
        syms = defined_global(src)
        colliding = syms & ours
        if not colliding:
            keep.append(src)
            continue
        # Colliding globals are localized, never dropped members: a member
        # that defines a duplicate api_* hook usually also exports other
        # hooks the open build references exclusively, and dropping it
        # turns those into undefined symbols.
        args = [OC]
        for s in colliding:
            args += ["--localize-symbol", s]
        args += [src, src]
        subprocess.run(args, check=True)
        keep.append(src)
        local += 1
    tmpa = path + ".new"
    if os.path.exists(tmpa): os.remove(tmpa)
    subprocess.run([AR, "rc", tmpa] + keep, check=True)
    os.replace(tmpa, path)
    print(f"{arch}: {len(keep)} members kept, {local} members localized")
shutil.rmtree(work)
PY
echo "closed libs refreshed for the v6.1.1 blob era"
