#!/usr/bin/env bash
# Exercise the installed LLGo, its Clang resource directory and llvm-profdata.
set -euo pipefail

llvm_bin=${1:?LLVM binary directory required}
export LLVM_CONFIG="$llvm_bin/llvm-config"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
printf 'module example.org/pgo-smoke\n\ngo 1.20\n' > go.mod
cat > main.go <<'GO'
package main

//go:noinline
func releasePGOBranch(x int) int {
	if x < 3 {
		return x + 1
	}
	return x
}

func main() {
	n := 0
	for i := 0; i < 4; i++ {
		n += releasePGOBranch(i)
	}
	if n != 9 {
		panic(n)
	}
}
GO
llgo build -O2 -lto=thin -llvmpgo=generate -o train .
LLVM_PROFILE_FILE="$work/train.profraw" ./train
"$llvm_bin/llvm-profdata" merge -o train.profdata train.profraw
"$llvm_bin/llvm-profdata" show --counts --function=main.releasePGOBranch train.profdata > counts.txt
grep -F 'Block counts: [4]' counts.txt

# Keep the ThinLTO inputs in this test's temporary directory. Inspect the
# package IR before link-time optimization can inline or discard functions.
mkdir tmp
TMPDIR="$work/tmp" LLGO_BUILD_CACHE=0 llgo build -O2 -lto=thin \
    -llvmpgo=train.profdata -ldflags=-extldflags=-Wl,-save-temps -o app .
"$llvm_bin/llvm-dis" tmp/*.0.preopt.bc
# Metadata IDs are local to a module. Follow the function's own !prof node.
awk '
    FNR == 1 { prof = "" }
    /^define .*@main\.releasePGOBranch\(/ {
        for (i = 1; i < NF; i++) {
            if ($i == "!prof") prof = $(i + 1)
        }
    }
    prof && $1 == prof && / = !\{!"function_entry_count", i64 4\}/ { found = 1 }
    END {
        if (!found) {
            print "Expected a profile entry count of 4 for main.releasePGOBranch"
            exit 1
        }
    }
' tmp/*.0.preopt.ll
LLVM_PROFILE_FILE="$work/release.profraw" ./app
test ! -e release.profraw
