#!/usr/bin/env bash
set -euo pipefail

# Go's Node launcher copies process.env into the guest's 8 KiB startup area.
# These fixtures use Node and Go runtime settings. The Go source-tree suite
# also needs toolchain paths and filters its environment in gorootJSRuntimeEnv
# in test/goroot/wasm_profile_test.go.
runtime_env=("PATH=$PATH")
for key in HOME TMPDIR TMP TEMP TZ NODE_OPTIONS NODE_PATH LD_LIBRARY_PATH DYLD_LIBRARY_PATH \
    GOMAXPROCS GODEBUG GOGC GOMEMLIMIT GOTRACEBACK LLGO_WASM_TEST_FAIL; do
    if [[ ${!key+x} ]]; then
        runtime_env+=("$key=${!key}")
    fi
done
exec env -i "${runtime_env[@]}" "$@"
