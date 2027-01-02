//go:build llgo && baremetal && (esp32c3 || esp32s3)

package twai

// classicInstalled records whether the single classic TWAI controller has
// been initialized through New. The baremetal runtime runs one goroutine per
// controller owner in practice, so a simple flag is enough to reject a second
// New without tracking more state than the hardware has.
var classicInstalled bool

func hwInit(cfg *hwConfig) int32 {
	if cfg.controller != 0 {
		return errBadController
	}
	if classicInstalled {
		return errAlreadyInit
	}
	if code := classicInit(mmioReg{}, cfg); code != 0 {
		return code
	}
	classicInstalled = true
	return 0
}

func hwSend(ctrl int, f *Frame, self bool, timeoutUS uint32) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	return classicSend(mmioReg{}, f, self, timeoutUS)
}

func hwRecv(ctrl int, f *Frame, timeoutUS uint32, filter Filter) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	return classicRecv(mmioReg{}, f, timeoutUS, filter)
}

func hwStatus(ctrl int, st *Status) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	return classicStatus(mmioReg{}, st)
}

func hwSetFilter(ctrl int, filter Filter) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	return classicSetFilter(mmioReg{}, filter)
}

func hwRecover(ctrl int, timeoutUS uint32) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	return classicRecover(mmioReg{}, timeoutUS)
}

func hwClose(ctrl int) int32 {
	if ctrl != 0 {
		return errBadController
	}
	if !classicInstalled {
		return errNotInit
	}
	code := classicClose(mmioReg{})
	classicInstalled = false
	return code
}
