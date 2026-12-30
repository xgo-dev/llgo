//go:build llgo && baremetal && esp32s31

package twai

var s31Installed [twaiMaxControllers]bool

func hwInit(cfg *hwConfig) int32 {
	if cfg.controller < 0 || cfg.controller >= twaiMaxControllers {
		return errBadController
	}
	if s31Installed[cfg.controller] {
		return errAlreadyInit
	}
	if code := twaiS31Init(mmioReg{}, cfg); code != 0 {
		return code
	}
	s31Installed[cfg.controller] = true
	return 0
}

func hwSend(ctrl int, f *Frame, self bool, timeoutUS uint32) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	return twaiS31Send(mmioReg{}, ctrl, f, self, timeoutUS)
}

func hwRecv(ctrl int, f *Frame, timeoutUS uint32, filter Filter) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	return twaiS31Recv(mmioReg{}, ctrl, f, timeoutUS, filter)
}

func hwStatus(ctrl int, st *Status) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	return twaiS31Status(mmioReg{}, ctrl, st)
}

func hwSetFilter(ctrl int, filter Filter) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	return twaiS31SetFilter(mmioReg{}, ctrl, filter)
}

func hwRecover(ctrl int, timeoutUS uint32) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	return twaiS31Recover(mmioReg{}, ctrl, timeoutUS)
}

func hwClose(ctrl int) int32 {
	if ctrl < 0 || ctrl >= twaiMaxControllers {
		return errBadController
	}
	if !s31Installed[ctrl] {
		return errNotInit
	}
	code := twaiS31Close(mmioReg{}, ctrl)
	s31Installed[ctrl] = false
	return code
}
