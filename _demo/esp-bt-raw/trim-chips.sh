#!/usr/bin/env bash
# Trim btparts/chips to the headers the build can actually reach.
#
# Run AFTER a successful build (it inspects the same sources build.sh
# compiles). The keep set is the #include closure: a header survives if a
# compiled C source names it (path-suffix match against the include list in
# btparts/cflags.rsp) or if a surviving header includes it. Everything else
# is deleted; chips/MANIFEST.sha256 records what remains (sha256 per file,
# regenerable via extract-chips.sh). A stale trim can only be repaired by
# re-running extract-chips.sh + a build + this script.
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
[ -d "$DIR/btparts/chips" ] || { echo "no btparts/chips; run extract-chips.sh first" >&2; exit 1; }
cd "$DIR"
CHIPS=btparts/chips

# Compiled C sources: the shims, the OSAL wrappers, the vendored stack.
SRCS=$(find btparts/svc osal vendor -name '*.c' 2>/dev/null)

# Seed: chips headers named by any source, matched as a path suffix so both
# bare and directory-qualified includes hit.
keep=$(mktemp)
for f in $(find "$CHIPS" -name '*.h'); do
    base=${f#"$CHIPS"/}
    if grep -l "#include[ \t]*[\"<][^\">]*${base}[\">]" $SRCS >/dev/null 2>&1; then
        echo "$base" >> "$keep"
    fi
done

# Fixpoint: headers included by kept headers (same suffix match, now scoped
# to the chips tree itself).
changed=1
while [ "$changed" = 1 ]; do
    changed=0
    for f in $(find "$CHIPS" -name '*.h'); do
        base=${f#"$CHIPS"/}
        grep -qx "$base" "$keep" && continue
        if grep -h "#include[ \t]*[\"<][^\">]*${base}[\">]" \
               $(for k in $(cat "$keep"); do echo "$CHIPS/$k"; done) 2>/dev/null \
           | grep -q .; then
            echo "$base" >> "$keep"
            changed=1
        fi
    done
done

n0=$(find "$CHIPS" -name '*.h' | wc -l | tr -d ' ')
for f in $(find "$CHIPS" -name '*.h'); do
    base=${f#"$CHIPS"/}
    grep -qx "$base" "$keep" || rm "$f"
done
# prune directories left empty
find "$CHIPS" -type d -empty -delete

(cd "$CHIPS" && find . -name '*.h' | sort | xargs shasum -a 256) > "$CHIPS/MANIFEST.sha256"
n1=$(find "$CHIPS" -name '*.h' | wc -l | tr -d ' ')
echo "trimmed: $n0 -> $n1 headers (manifest rewritten)"
rm -f "$keep"
