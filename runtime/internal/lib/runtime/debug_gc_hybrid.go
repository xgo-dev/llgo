//go:build (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

package runtime

import "github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"

func setCollectorGCPercent(percent int32) int32 { return hybridgc.SetGCPercent(percent) }
