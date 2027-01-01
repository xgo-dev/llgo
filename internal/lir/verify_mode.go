package lir

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

var (
	verifyPushCount  atomic.Int32
	verifyOverride   atomic.Int32 // 0 = auto, 1 = force on, -1 = force off (tests only)
	detectedTestMode atomic.Bool
)

func init() {
	if hasTestBinaryName(os.Args) {
		detectedTestMode.Store(true)
	}
}

// PushVerify enables internal LIR verification for the duration of a build.
// Callers must pair each PushVerify with PopVerify.
func PushVerify() { verifyPushCount.Add(1) }

// PopVerify releases a prior PushVerify activation.
func PopVerify() { verifyPushCount.Add(-1) }

// SetVerifyModeForTest overrides VerifyEnabled for unit tests exercising both
// default production and explicit verification modes. Pass 0 to restore default.
func SetVerifyModeForTest(mode int32) { verifyOverride.Store(mode) }

// VerifyEnabled reports whether internal LIR verification walks run at
// pipeline freeze, shard materialization, and read boundaries. Always enabled
// during `go test`, under `-verify`, or when LLGO_VERIFY is truthy.
func VerifyEnabled() bool {
	if verifyPushCount.Load() > 0 {
		return true
	}
	if ov := verifyOverride.Load(); ov != 0 {
		return ov > 0
	}
	if runningUnderGoTest() {
		return true
	}
	return envVerifyTruthy(os.Getenv("LLGO_VERIFY"))
}

// ExplicitVerifyEnabled reports whether verification was explicitly requested
// via `-verify` or LLGO_VERIFY (distinct from implicit `go test` mode).
func ExplicitVerifyEnabled() bool {
	return verifyPushCount.Load() > 0 || envVerifyTruthy(os.Getenv("LLGO_VERIFY"))
}

// runningUnderGoTest detects `go test` binaries without importing "testing"
// into production binaries. It checks the standard `.test`/`.test.exe` binary
// suffix (active from package init()) and latches true once `testing.Init()`
// registers `-test.v` on `flag.CommandLine` (covering custom `go test -c -o`
// binary names and remaining true even if a test replaces `flag.CommandLine`).
func runningUnderGoTest() bool {
	if detectedTestMode.Load() {
		return true
	}
	if hasTestBinaryName(os.Args) || (flag.CommandLine != nil && flag.Lookup("test.v") != nil) {
		detectedTestMode.Store(true)
		return true
	}
	return false
}

func hasTestBinaryName(args []string) bool {
	if len(args) == 0 {
		return false
	}
	base := strings.ToLower(filepath.Base(args[0]))
	return strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

func envVerifyTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}
