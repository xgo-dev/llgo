//go:build !nogc && !baremetal && !wasm && (!hybridgc || !(darwin || linux) || !(amd64 || arm64))

package runtime

import "github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"

func setCollectorGCPercent(percent int32) int32 { return bdwgc.SetGCPercent(percent) }
