//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

package usbhost

import "testing"

// mapRegs is a plain word map standing in for a register window (used by
// the chip-init tests and the controller model below).
type mapRegs struct {
	words map[uintptr]uint32
}

func newMapRegs() *mapRegs { return &mapRegs{words: map[uintptr]uint32{}} }

func (r *mapRegs) Read(addr uintptr) uint32        { return r.words[addr] }
func (r *mapRegs) Write(addr uintptr, v uint32)    { r.words[addr] = v }
func (r *mapRegs) Set(addr uintptr, mask uint32)   { r.words[addr] |= mask }
func (r *mapRegs) Clear(addr uintptr, mask uint32) { r.words[addr] &^= mask }

// fakeDevice is a scripted USB device behind the fake DWC2 controller.
type fakeDevice struct {
	devDesc []byte
	cfgDesc []byte
	strings map[uint8]string
	present bool
	speed   uint32 // HPRT PRTSPD encoding: 0=high, 1=full, 2=low

	inData  map[uint8][][]byte // queued IN responses per endpoint number
	outData map[uint8][]byte   // captured OUT payloads per endpoint number
	nakIn   map[uint8]bool
	stallEp map[uint8]bool

	inToggle  map[uint8]uint32
	outToggle map[uint8]uint32

	address     uint8
	configValue uint8
	hidProtocol uint8
	hidIdle     uint8

	lineCoding    []byte
	cdcLineState  uint16
	ifaceAlt      uint8
	ifaceAltNum   uint8
	mscMaxLUN     byte
	maxLUNStall   bool
	hubDesc       []byte
	hubStatus     []uint16 // 1-based port status words
	hubChange     []uint16
	hubStuckReset bool
	outHook       func(ep uint8, data []byte)

	stallSetup  bool
	stallReq    int // bRequest value that STALLs, -1 = none
	stallData   bool
	stallStatus bool
	errInj      uint32 // extra HCINT bits injected at the next channel start
}

func newFakeDevice() *fakeDevice {
	return &fakeDevice{
		present:   true,
		speed:     1,
		strings:   map[uint8]string{},
		inData:    map[uint8][][]byte{},
		outData:   map[uint8][]byte{},
		nakIn:     map[uint8]bool{},
		stallEp:   map[uint8]bool{},
		inToggle:  map[uint8]uint32{},
		outToggle: map[uint8]uint32{},
		stallReq:  -1,
	}
}

type ctrlState struct {
	active      bool
	setup       [8]byte
	dirIn       bool
	wLength     int
	resp        []byte
	stall       bool
	statusStall bool
	pendingAddr uint8
	setAddr     bool
	pendingCfg  uint8
	setCfg      bool
	outData     []byte
}

type fakeChanCfg struct {
	mps      uint32
	epNum    uint32
	epType   uint32
	in       bool
	devAddr  uint8
	pid      uint32
	xferSize uint32
	pktCnt   uint32
}

type fakeRxStatus struct {
	ch     int
	bcnt   int
	pktsts int
}

const testBase uintptr = 0x10000000

// initSentinels runs before every test so the error sentinels (which llgo
// initialises lazily at entry points) are usable in the package tests.
func init() { initSentinels() }

// fakeController emulates the DWC2 host core in slave mode closely enough
// for the driver's register sequences: core reset/flush handshakes, port
// power/reset/connect, channel enable/disable, RX status + FIFO and the
// FIFO-space counters.
type fakeController struct {
	*mapRegs
	t           *testing.T // set by newHost; enables protocol assertions
	dev         *fakeDevice
	s31         bool // S31 core: CSFTRSTDONE handshake instead of self-clear
	hs          bool
	chCfg       [16]fakeChanCfg
	chActive    [16]bool
	tx          [16][]byte
	rxStatus    []fakeRxStatus
	rxWords     []uint32
	ctrl        ctrlState
	stuckRst    bool
	stuckFlsh   bool
	stuckRxFlsh bool
	noIdle      bool
	noReset     bool
	noComplete  bool
	noTxSpace   bool
	anyAddr     bool
	stuckChDis  bool
}

func newFakeController(dev *fakeDevice) *fakeController {
	f := &fakeController{mapRegs: newMapRegs(), dev: dev}
	f.words[testBase+regGSNPSID] = 0x4F54400A
	hwcfg2 := uint32((8-1)<<14) | 0 // 8 channels, FSLS PHY
	f.words[testBase+regGHWCFG2] = hwcfg2
	f.words[testBase+regGHWCFG3] = uint32(256) << 16
	f.words[testBase+regGNPTXSTS] = 64 * 4
	f.words[testBase+regHPTXSTS] = 64 * 4
	return f
}

// completeCh records a channel completion: the transfer-completed RX status
// entry (the host core queues one for OUT and SETUP completions as well as
// IN packets), the XFERCOMPL|CHHLTD interrupt bits and the channel clear.
func (f *fakeController) completeCh(ch int) {
	f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, 0, 3})
	f.setHCINT(ch, hcintXferCompl|hcintChHltd)
	f.clearChan(ch)
}

func (f *fakeController) setHCINT(ch int, bits uint32) {
	addr := testBase + regChanBase + uintptr(ch)*regChanStride + chHCINT
	f.words[addr] |= bits
}

func (f *fakeController) clearChan(ch int) {
	addr := testBase + regChanBase + uintptr(ch)*regChanStride + chHCCHAR
	f.words[addr] &^= hccharChEna
	f.chActive[ch] = false
}

func (f *fakeController) Read(addr uintptr) uint32 {
	off := addr - testBase
	switch off {
	case regGINTSTS:
		v := f.words[addr]
		v &^= gintRXFLVL | gintNPTXFEMP | gintPTXFEMP
		if len(f.rxStatus) > 0 {
			v |= gintRXFLVL
		}
		v |= gintNPTXFEMP | gintPTXFEMP
		return v
	case regGRXSTSP:
		if len(f.rxStatus) == 0 {
			return 0
		}
		s := f.rxStatus[0]
		f.rxStatus = f.rxStatus[1:]
		return uint32(s.ch&0xf) | uint32(s.bcnt&0x7ff)<<4 | uint32(s.pktsts&0xf)<<17
	case regFIFO0:
		if len(f.rxWords) == 0 {
			return 0
		}
		w := f.rxWords[0]
		f.rxWords = f.rxWords[1:]
		return w
	case regGNPTXSTS, regHPTXSTS:
		if f.noTxSpace {
			return 0
		}
		return f.words[addr]
	}
	return f.words[addr]
}

func (f *fakeController) Write(addr uintptr, v uint32) {
	off := addr - testBase
	if off >= regFIFO0 && (off-regFIFO0)%regFIFOStride == 0 {
		f.fifoWrite(int((off-regFIFO0)/regFIFOStride), v)
		return
	}
	switch {
	case off == regGRSTCTL:
		f.writeGRSTCTL(v)
	case off == regGINTSTS:
		f.words[addr] &^= v
	case off == regHPRT:
		f.writeHPRT(v)
	case off >= regChanBase && off < regChanBase+16*regChanStride:
		rel := off - regChanBase
		ch := int(rel / regChanStride)
		sub := rel % regChanStride
		switch sub {
		case chHCCHAR:
			f.writeHCCHAR(ch, v)
		case chHCINT:
			f.words[addr] &^= v
		default:
			f.words[addr] = v
		}
	default:
		f.words[addr] = v
	}
}

func (f *fakeController) writeGRSTCTL(v uint32) {
	addr := testBase + regGRSTCTL
	if f.stuckRst {
		f.words[addr] = v
		return
	}
	if v&grstCSftRst != 0 {
		if f.s31 {
			f.words[addr] = grstCSftRst | grstCSftRstDone | grstAHBIdle
		} else {
			f.words[addr] = grstAHBIdle
		}
		return
	}
	if v&grstCSftRstDone != 0 {
		f.words[addr] &^= grstCSftRstDone
	}
	if f.stuckFlsh && v&(grstTxFlsH|grstRxFlsH) != 0 {
		f.words[addr] = v | grstAHBIdle
		return
	}
	if f.stuckRxFlsh && v&grstRxFlsH != 0 {
		f.words[addr] = v | grstAHBIdle
		return
	}
	w := grstAHBIdle | (v &^ (grstTxFlsH | grstRxFlsH))
	if f.noIdle {
		w &^= grstAHBIdle
	}
	f.words[addr] = w
}

func (f *fakeController) writeHPRT(v uint32) {
	addr := testBase + regHPRT
	prev := f.words[addr]
	cur := prev
	cur &^= v & (hprtConnDet | hprtEnaChg | hprtOvCurChg)
	cur &^= hprtReset | hprtPwr | hprtSusp | hprtRes
	cur |= v & (hprtReset | hprtPwr | hprtSusp | hprtRes)
	if v&hprtEna != 0 {
		cur &^= hprtEna
	}
	if cur&hprtPwr != 0 && f.dev.present {
		cur |= hprtConnSts
		cur &^= hprtSpdMsk
		cur |= (f.dev.speed & 3) << hprtSpdSh
	} else {
		cur &^= hprtConnSts | hprtEna
	}
	if v&hprtReset != 0 {
		// A bus reset returns the device to address 0 and default state.
		f.dev.address = 0
		f.dev.configValue = 0
		f.dev.inToggle = map[uint8]uint32{}
		f.dev.outToggle = map[uint8]uint32{}
		f.ctrl = ctrlState{}
	}
	if prev&hprtReset != 0 && cur&hprtReset == 0 && cur&hprtPwr != 0 && f.dev.present && !f.noReset {
		cur |= hprtEna
		cur &^= hprtSpdMsk
		cur |= (f.dev.speed & 3) << hprtSpdSh
	}
	f.words[addr] = cur
}

func (f *fakeController) writeHCCHAR(ch int, v uint32) {
	addr := testBase + regChanBase + uintptr(ch)*regChanStride + chHCCHAR
	prev := f.words[addr]
	f.words[addr] = v
	if v&hccharChDis != 0 {
		if f.stuckChDis {
			f.words[addr] = v | hccharChEna
			return
		}
		f.words[addr] = v &^ hccharChEna
		f.chActive[ch] = false
		// Halting an enabled channel queues a channel-halted RX status entry.
		f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, 0, 6})
		f.setHCINT(ch, hcintChHltd)
		return
	}
	if v&hccharChEna != 0 && prev&hccharChEna == 0 {
		f.startChannel(ch, v)
	}
}

func (f *fakeController) startChannel(ch int, hcchar uint32) {
	tsiz := f.words[testBase+regChanBase+uintptr(ch)*regChanStride+chHCTSIZ]
	cfg := fakeChanCfg{
		mps:      hcchar & 0x7ff,
		epNum:    (hcchar >> 11) & 0xf,
		in:       hcchar&hccharEPDir != 0,
		epType:   (hcchar >> 18) & 3,
		devAddr:  uint8((hcchar >> 22) & 0x7f),
		pid:      (tsiz >> 29) & 3,
		xferSize: tsiz & 0x7ffff,
		pktCnt:   (tsiz >> 19) & 0x3ff,
	}
	f.chCfg[ch] = cfg
	f.chActive[ch] = true
	f.tx[ch] = nil
	if f.t != nil {
		// HCTSIZ is a 10-bit packet count and a 19-bit byte count; a driver
		// that skips the range check would write truncated values whose
		// packet count no longer matches the byte count.
		switch {
		case cfg.pktCnt == 0:
			f.t.Errorf("channel %d: HCTSIZ pktCnt=0", ch)
		case cfg.xferSize == 0:
			if cfg.pktCnt != 1 {
				f.t.Errorf("channel %d: zero-length transfer with pktCnt=%d", ch, cfg.pktCnt)
			}
		case cfg.in:
			if cfg.xferSize != cfg.pktCnt*cfg.mps {
				f.t.Errorf("channel %d: IN xferSize=%d is not pktCnt=%d * mps=%d",
					ch, cfg.xferSize, cfg.pktCnt, cfg.mps)
			}
		default:
			if want := (cfg.xferSize + cfg.mps - 1) / cfg.mps; cfg.pktCnt != want {
				f.t.Errorf("channel %d: OUT pktCnt=%d, want %d for xferSize=%d mps=%d",
					ch, cfg.pktCnt, want, cfg.xferSize, cfg.mps)
			}
		}
	}
	if f.noComplete {
		return
	}
	if cfg.devAddr != f.dev.address && !f.anyAddr {
		// The device does not answer tokens sent to another address.
		f.setHCINT(ch, hcintNAK)
		return
	}
	if f.dev.errInj != 0 {
		inj := f.dev.errInj
		f.dev.errInj = 0
		f.setHCINT(ch, inj|hcintChHltd)
		f.clearChan(ch)
		return
	}
	if cfg.in {
		f.startIN(ch)
		return
	}
	if cfg.xferSize == 0 {
		f.completeOUT(ch)
	}
}

func (f *fakeController) startIN(ch int) {
	cfg := f.chCfg[ch]
	if cfg.epType == epTypeControl {
		if cfg.pid != pidData1 {
			f.setHCINT(ch, hcintDataTglErr|hcintChHltd)
			f.clearChan(ch)
			return
		}
		if cfg.xferSize == 0 {
			// Status stage IN (after an OUT/no-data stage).
			if f.ctrl.statusStall {
				f.setHCINT(ch, hcintStall|hcintChHltd)
				f.clearChan(ch)
				return
			}
			f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, 0, 3})
			f.applyCtrlStatus()
			f.setHCINT(ch, hcintXferCompl|hcintChHltd)
			f.clearChan(ch)
			return
		}
		if f.ctrl.stall || f.dev.stallData {
			f.setHCINT(ch, hcintStall|hcintChHltd)
			f.clearChan(ch)
			return
		}
		f.sendINPackets(ch, f.ctrl.resp)
		f.setHCINT(ch, hcintXferCompl|hcintChHltd)
		f.clearChan(ch)
		return
	}
	// Bulk or interrupt IN: data toggle + queued response.
	ep := uint8(cfg.epNum)
	exp := f.dev.inToggle[ep]
	if exp != 0 && exp != pidData1 {
		exp = pidData0
	}
	if cfg.pid != exp {
		f.setHCINT(ch, hcintDataTglErr|hcintChHltd)
		f.clearChan(ch)
		return
	}
	if f.dev.stallEp[ep] {
		f.setHCINT(ch, hcintStall|hcintChHltd)
		f.clearChan(ch)
		return
	}
	q := f.dev.inData[ep]
	if len(q) == 0 || f.dev.nakIn[ep] {
		f.setHCINT(ch, hcintNAK)
		return
	}
	data := q[0]
	f.dev.inData[ep] = q[1:]
	f.sendINPackets(ch, data)
	next := exp ^ pidData1
	f.dev.inToggle[ep] = next
	tsizAddr := testBase + regChanBase + uintptr(ch)*regChanStride + chHCTSIZ
	f.words[tsizAddr] &^= hctsizPIDMsk
	f.words[tsizAddr] |= (next << hctsizPIDSh) & hctsizPIDMsk
	if cfg.epType == epTypeIntr {
		// Periodic: channel stays enabled; CHHLTD only after CHDIS.
		f.setHCINT(ch, hcintXferCompl)
	} else {
		f.setHCINT(ch, hcintXferCompl|hcintChHltd)
		f.clearChan(ch)
	}
}

func (f *fakeController) completeOUT(ch int) {
	cfg := f.chCfg[ch]
	data := f.tx[ch]
	if int(cfg.xferSize) < len(data) {
		data = data[:cfg.xferSize]
	}
	if cfg.epType == epTypeControl {
		switch {
		case cfg.pid == pidSetup:
			var setup [8]byte
			copy(setup[:], data)
			f.handleSetup(setup)
			if f.ctrl.stall {
				f.setHCINT(ch, hcintStall|hcintChHltd)
				f.clearChan(ch)
			} else {
				f.completeCh(ch)
			}
		case cfg.xferSize == 0:
			if cfg.pid != pidData1 {
				f.setHCINT(ch, hcintDataTglErr|hcintChHltd)
				f.clearChan(ch)
				return
			}
			if f.ctrl.statusStall {
				f.setHCINT(ch, hcintStall|hcintChHltd)
				f.clearChan(ch)
			} else {
				f.applyCtrlStatus()
				f.completeCh(ch)
			}
		default:
			if cfg.pid != pidData1 {
				f.setHCINT(ch, hcintDataTglErr|hcintChHltd)
				f.clearChan(ch)
				return
			}
			if f.ctrl.stall || f.dev.stallData {
				f.setHCINT(ch, hcintStall|hcintChHltd)
				f.clearChan(ch)
			} else {
				f.ctrl.outData = append([]byte(nil), data...)
				f.completeCh(ch)
			}
		}
		return
	}
	ep := uint8(cfg.epNum)
	if f.dev.stallEp[ep] {
		f.setHCINT(ch, hcintStall|hcintChHltd)
		f.clearChan(ch)
		return
	}
	exp := f.dev.outToggle[ep]
	if exp != 0 && exp != pidData1 {
		exp = pidData0
	}
	if cfg.pid != exp {
		f.setHCINT(ch, hcintDataTglErr|hcintChHltd)
		f.clearChan(ch)
		return
	}
	f.dev.outData[ep] = append([]byte(nil), data...)
	if f.dev.outHook != nil {
		f.dev.outHook(ep, data)
	}
	next := exp ^ pidData1
	f.dev.outToggle[ep] = next
	tsizAddr := testBase + regChanBase + uintptr(ch)*regChanStride + chHCTSIZ
	f.words[tsizAddr] &^= hctsizPIDMsk
	f.words[tsizAddr] |= (next << hctsizPIDSh) & hctsizPIDMsk
	f.completeCh(ch)
}

func (f *fakeController) fifoWrite(ch int, word uint32) {
	f.tx[ch] = append(f.tx[ch], byte(word), byte(word>>8), byte(word>>16), byte(word>>24))
	if !f.chActive[ch] {
		return
	}
	cfg := f.chCfg[ch]
	if cfg.in {
		return
	}
	need := int(cfg.xferSize)
	if cfg.epType == epTypeControl && cfg.pid == pidSetup {
		need = 8
	}
	if need == 0 || len(f.tx[ch]) >= need {
		f.completeOUT(ch)
	}
}

func (f *fakeController) sendINPackets(ch int, data []byte) {
	mps := int(f.chCfg[ch].mps)
	if mps == 0 {
		mps = 64
	}
	if len(data) == 0 {
		f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, 0, 2})
	} else {
		for off := 0; off < len(data); off += mps {
			end := off + mps
			if end > len(data) {
				end = len(data)
			}
			chunk := data[off:end]
			f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, len(chunk), 2})
			for i := 0; i < len(chunk); i += 4 {
				var w uint32
				for b := 0; b < 4; b++ {
					if i+b < len(chunk) {
						w |= uint32(chunk[i+b]) << (8 * b)
					}
				}
				f.rxWords = append(f.rxWords, w)
			}
		}
	}
	f.rxStatus = append(f.rxStatus, fakeRxStatus{ch, 0, 3})
}

func (f *fakeController) applyCtrlStatus() {
	if f.ctrl.setAddr {
		f.dev.address = f.ctrl.pendingAddr
		f.ctrl.setAddr = false
	}
	if f.ctrl.setCfg {
		f.dev.configValue = f.ctrl.pendingCfg
		f.ctrl.setCfg = false
	}
	f.ctrl.active = false
}

func (f *fakeController) handleSetup(setup [8]byte) {
	f.ctrl = ctrlState{
		active:  true,
		setup:   setup,
		dirIn:   setup[0]&0x80 != 0,
		wLength: int(setup[6]) | int(setup[7])<<8,
	}
	f.ctrl.statusStall = f.dev.stallStatus
	if f.dev.stallSetup || (f.dev.stallReq >= 0 && int(setup[1]) == f.dev.stallReq) {
		f.ctrl.stall = true
		return
	}
	typ := (setup[0] >> 5) & 3
	rcp := setup[0] & 0x1f
	req := setup[1]
	wValue := uint16(setup[2]) | uint16(setup[3])<<8
	wIndex := uint16(setup[4]) | uint16(setup[5])<<8
	switch {
	case typ == 0 && rcp == 0 && req == 6: // GET_DESCRIPTOR
		dt := uint8(wValue >> 8)
		idx := uint8(wValue)
		var data []byte
		switch dt {
		case DescDevice:
			data = f.dev.devDesc
		case DescConfig:
			data = f.dev.cfgDesc
		case DescString:
			if idx == 0 {
				data = []byte{4, DescString, 0x09, 0x04}
			} else if s, ok := f.dev.strings[idx]; ok {
				data = encodeString(s)
			} else {
				f.ctrl.stall = true
			}
		case DescHub:
			data = f.dev.hubDesc
		default:
			f.ctrl.stall = true
		}
		if !f.ctrl.stall {
			if len(data) > f.ctrl.wLength {
				data = data[:f.ctrl.wLength]
			}
			f.ctrl.resp = append([]byte(nil), data...)
		}
	case typ == 0 && rcp == 0 && req == 5: // SET_ADDRESS
		f.ctrl.pendingAddr = setup[2]
		f.ctrl.setAddr = true
	case typ == 0 && rcp == 0 && req == 9: // SET_CONFIGURATION
		f.ctrl.pendingCfg = setup[2]
		f.ctrl.setCfg = true
	case typ == 0 && rcp == 0 && req == 0: // GET_STATUS
		f.ctrl.resp = []byte{0, 0}
	case typ == 0 && rcp == 1 && req == 11: // SET_INTERFACE
		f.dev.ifaceAlt = uint8(wValue)
		f.dev.ifaceAltNum = uint8(wIndex)
	case typ == 1 && rcp == 1 && req == 0x0b: // HID SET_PROTOCOL
		f.dev.hidProtocol = uint8(wValue)
	case typ == 1 && rcp == 1 && req == 0x0a: // HID SET_IDLE
		f.dev.hidIdle = uint8(wValue >> 8)
	case typ == 1 && rcp == 1 && req == 0x01: // HID GET_REPORT
		if q := f.dev.inData[1]; len(q) > 0 {
			f.ctrl.resp = q[0]
			f.dev.inData[1] = q[1:]
		} else {
			f.ctrl.resp = make([]byte, 8)
		}
	case typ == 1 && rcp == 1 && req == 0x20: // CDC SET_LINE_CODING
		// Data stage is captured in ctrl.outData.
	case typ == 1 && rcp == 1 && req == 0x21: // CDC GET_LINE_CODING
		if len(f.dev.lineCoding) >= 7 {
			f.ctrl.resp = append([]byte(nil), f.dev.lineCoding[:7]...)
		} else {
			f.ctrl.resp = []byte{0x00, 0xc2, 0x01, 0x00, 0, 0, 8} // 115200 8N1
		}
	case typ == 1 && rcp == 1 && req == 0x22: // CDC SET_CONTROL_LINE_STATE
		f.dev.cdcLineState = wValue
	case typ == 1 && rcp == 1 && req == 0xFE: // MSC GET_MAX_LUN
		if f.dev.maxLUNStall {
			f.ctrl.stall = true
		} else {
			f.ctrl.resp = []byte{f.dev.mscMaxLUN}
		}
	case typ == 1 && rcp == 1 && req == 0xFF: // MSC Bulk-Only reset
	case typ == 1 && rcp == 3 && req == 0: // hub GET_PORT_STATUS
		port := int(wIndex)
		if port < 1 || port > len(f.dev.hubStatus) {
			f.ctrl.stall = true
		} else {
			st := f.dev.hubStatus[port-1]
			ch := uint16(0)
			if port-1 < len(f.dev.hubChange) {
				ch = f.dev.hubChange[port-1]
			}
			f.ctrl.resp = []byte{byte(st), byte(st >> 8), byte(ch), byte(ch >> 8)}
		}
	case typ == 1 && rcp == 3 && (req == 1 || req == 3): // hub CLEAR/SET_FEATURE
		port := int(wIndex)
		if port < 1 || port > len(f.dev.hubStatus) {
			f.ctrl.stall = true
			break
		}
		i := port - 1
		feat := int(wValue)
		switch req {
		case 3: // SET_FEATURE
			if feat == int(hubPortPowerFeature) {
				f.dev.hubStatus[i] |= hubStatusPower
			} else if feat == int(hubPortResetFeature) {
				if f.dev.hubStuckReset {
					f.dev.hubStatus[i] |= hubStatusReset
				} else {
					f.dev.hubStatus[i] &^= hubStatusReset
					f.dev.hubStatus[i] |= hubStatusEnabled
					f.dev.hubChange[i] |= hubCReset
				}
			}
		case 1: // CLEAR_FEATURE
			switch feat {
			case int(hubPortPowerFeature):
				f.dev.hubStatus[i] &^= hubStatusPower
			case int(hubCPortResetFeature):
				f.dev.hubChange[i] &^= hubCReset
			case int(hubCPortConnFeature):
				f.dev.hubChange[i] &^= hubCConnection
			}
		}
	case typ == 2:
		// Vendor requests are accepted (the OUT data stage is captured in
		// ctrl.outData for the test to inspect).
	default:
		f.ctrl.stall = true
	}
}

// encodeString builds a UTF-16LE string descriptor.
func encodeString(s string) []byte {
	runes := []rune(s)
	b := []byte{byte(2 + 2*len(runes)), DescString}
	for _, r := range runes {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func (f *fakeController) newHost(t *testing.T) *Host {
	t.Helper()
	c, err := newController(f, testBase)
	if err != nil {
		t.Fatalf("newController: %v", err)
	}
	c.waitUS = func(uint32) {}
	f.t = t
	return &Host{c: c}
}
