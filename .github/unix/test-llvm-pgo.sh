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
grep -Eq 'Block counts: \[[^]]*[1-9][0-9]*' counts.txt
llgo build -O2 -lto=thin -llvmpgo=train.profdata -o app .
LLVM_PROFILE_FILE="$work/release.profraw" ./app
test ! -e release.profraw
