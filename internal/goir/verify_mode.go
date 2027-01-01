package goir

import (
	"flag"
	"os"
	"strings"
	"sync/atomic"
)

var (
	verifyPushCount atomic.Int32
	verifyOverride  atomic.Int32 // 0 = auto, 1 = force on, -1 = force off (tests only)
)

// PushVerify enables internal GoIR verification for the duration of a build.
// Callers must pair each PushVerify with PopVerify.
func PushVerify() { verifyPushCount.Add(1) }

// PopVerify releases a prior PushVerify activation.
func PopVerify() { verifyPushCount.Add(-1) }

// SetVerifyModeForTest overrides VerifyEnabled for unit tests exercising both
// default production and explicit verification modes. Pass 0 to restore default.
func SetVerifyModeForTest(mode int32) { verifyOverride.Store(mode) }

// VerifyEnabled reports whether internal GoIR verification walks run at
// pipeline freeze boundaries. Always enabled during `go test`, under `-verify`,
// or when LLGO_VERIFY is set to a truthy value (1, true, on, yes).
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

// runningUnderGoTest detects `go test` binaries without importing "testing"
// into production binaries. Go's generated testmain invokes testing.Init()
// before TestMain/Test*, registering -test.v on flag.CommandLine lazily.
func runningUnderGoTest() bool {
	return flag.CommandLine != nil && flag.Lookup("test.v") != nil
}

func envVerifyTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}
