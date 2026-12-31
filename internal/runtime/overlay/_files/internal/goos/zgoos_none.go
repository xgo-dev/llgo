//go:build none

// GOOS=none has no upstream GOROOT port (internal/goos has only zgoos_<knownOS>.go
// files), so bare-metal targets would otherwise leave goos.GOOS and the
// goos.Is* constants undefined (e.g. internal/runtime/sys/consts.go uses
// goos.IsAix and goos.IsOpenbsd).
package goos

const GOOS = `none`

const IsAix = 0
const IsAndroid = 0
const IsDarwin = 0
const IsDragonfly = 0
const IsFreebsd = 0
const IsHurd = 0
const IsIllumos = 0
const IsIos = 0
const IsJs = 0
const IsLinux = 0
const IsNacl = 0
const IsNetbsd = 0
const IsOpenbsd = 0
const IsPlan9 = 0
const IsSolaris = 0
const IsWasip1 = 0
const IsWindows = 0
const IsZos = 0
