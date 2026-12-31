//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build: no TWAI register window exists, so every binding reports
// errUnsupported. The bindings are package-level variables so host tests can
// substitute a scripted backend and exercise the state machine in twai.go.
package twai

var (
	hwInit = func(cfg *hwConfig) int32 {
		_ = cfg
		return errUnsupported
	}
	hwSend = func(ctrl int, f *Frame, self bool, timeoutUS uint32) int32 {
		_, _, _, _ = ctrl, f, self, timeoutUS
		return errUnsupported
	}
	hwRecv = func(ctrl int, f *Frame, timeoutUS uint32, filter Filter) int32 {
		_, _, _, _ = ctrl, f, timeoutUS, filter
		return errUnsupported
	}
	hwStatus = func(ctrl int, st *Status) int32 {
		_, _ = ctrl, st
		return errUnsupported
	}
	hwSetFilter = func(ctrl int, filter Filter) int32 {
		_, _ = ctrl, filter
		return errUnsupported
	}
	hwRecover = func(ctrl int, timeoutUS uint32) int32 {
		_, _ = ctrl, timeoutUS
		return errUnsupported
	}
	hwClose = func(ctrl int) int32 {
		_ = ctrl
		return errUnsupported
	}
)
