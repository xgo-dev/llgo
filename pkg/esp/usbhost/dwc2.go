// DWC2 host-controller core: register access, host-mode bring-up, port
// control, channel allocation and slave-mode (PIO) transfers.
//
// The code is chip-independent: the register window and the controller base
// address are passed in, so the same logic runs on the ESP32-S3/S31
// baremetal backend (bound to pkg/esp/internal/mmio) and on the host under
// a scripted fake controller in tests.
package usbhost

import (
	"unsafe"
)

// DWC2 register offsets relative to the controller base (Synopsys
// DesignWare USB 2.0 OTG core, databook section 5).
const (
	regGOTGCTL    = 0x000
	regGOTGINT    = 0x004
	regGAHBCFG    = 0x008
	regGUSBCFG    = 0x00c
	regGRSTCTL    = 0x010
	regGINTSTS    = 0x014
	regGINTMSK    = 0x018
	regGRXSTSR    = 0x01c
	regGRXSTSP    = 0x020
	regGRXFSIZ    = 0x024
	regGNPTXFSIZ  = 0x028
	regGNPTXSTS   = 0x02c
	regGSNPSID    = 0x040
	regGHWCFG1    = 0x044
	regGHWCFG2    = 0x048
	regGHWCFG3    = 0x04c
	regGHWCFG4    = 0x050
	regGDFIFOCFG  = 0x05c
	regHPTXFSIZ   = 0x100
	regHCFG       = 0x400
	regHFIR       = 0x404
	regHFNUM      = 0x408
	regHPTXSTS    = 0x410
	regHAINT      = 0x414
	regHAINTMSK   = 0x418
	regHFLBAddr   = 0x41c
	regHPRT       = 0x440
	regChanBase   = 0x500
	regChanStride = 0x20
	regPCGCCTL    = 0xe00
	regFIFO0      = 0x1000
	regFIFOStride = 0x1000
)

// Host channel register offsets (channel i base is regChanBase+i*regChanStride).
const (
	chHCCHAR   = 0x00
	chHCSPLT   = 0x04
	chHCINT    = 0x08
	chHCINTMSK = 0x0c
	chHCTSIZ   = 0x10
	chHCDMA    = 0x14
	chHCDMAB   = 0x18
)

// Global register bits.
const (
	gahbGlobalIntrEn = 1 << 0
	gahbDMAEn        = 1 << 5

	gusbTOUTCALMsk = 0x7
	gusbPHYIF16    = 1 << 3
	gusbULPIUTMI   = 1 << 4
	gusbPHYSel     = 1 << 6
	gusbForceHost  = 1 << 29
	gusbForceDev   = 1 << 30

	grstCSftRst     = 1 << 0
	grstFrmCntRst   = 1 << 2
	grstRxFlsH      = 1 << 4
	grstTxFlsH      = 1 << 5
	grstTxFNumSh    = 6
	grstTxFNumAll   = 0x10
	grstCSftRstDone = 1 << 29
	grstAHBIdle     = 1 << 31

	gintRXFLVL   = 1 << 4
	gintNPTXFEMP = 1 << 5
	gintPRTINT   = 1 << 24
	gintHCHINT   = 1 << 25
	gintPTXFEMP  = 1 << 26
	gintDisconn  = 1 << 29
	gintWakeup   = 1 << 31

	hcfgFSLSPclkSelMsk = 0x3
	hcfgFSLSSupp       = 1 << 2
	hcfgDescDMA        = 1 << 23
	hcfgFrListEnSh     = 24
	hcfgPerSchedEna    = 1 << 26

	hprtConnSts  = 1 << 0
	hprtConnDet  = 1 << 1
	hprtEna      = 1 << 2
	hprtEnaChg   = 1 << 3
	hprtOvCurAct = 1 << 4
	hprtOvCurChg = 1 << 5
	hprtRes      = 1 << 6
	hprtSusp     = 1 << 7
	hprtReset    = 1 << 8
	hprtPwr      = 1 << 12
	hprtSpdSh    = 17
	hprtSpdMsk   = 0x3 << 17
	// hprtW1C are the write-1-to-clear change bits; bit 2 (PRTENA) is also
	// write-1-to-disable, so every ordinary port update masks them out.
	hprtW1C = hprtConnDet | hprtEna | hprtEnaChg | hprtOvCurChg

	hccharMPSMsk    = 0x7ff
	hccharEPNumSh   = 11
	hccharEPDir     = 1 << 15
	hccharLspdDev   = 1 << 17
	hccharEPTypeSh  = 18
	hccharDevAddrSh = 22
	hccharOddFrm    = 1 << 29
	hccharChDis     = 1 << 30
	hccharChEna     = 1 << 31

	hcintXferCompl  = 1 << 0
	hcintChHltd     = 1 << 1
	hcintAHBErr     = 1 << 2
	hcintStall      = 1 << 3
	hcintNAK        = 1 << 4
	hcintACK        = 1 << 5
	hcintNYET       = 1 << 6
	hcintXactErr    = 1 << 7
	hcintBblErr     = 1 << 8
	hcintFrmOvRun   = 1 << 9
	hcintDataTglErr = 1 << 10
	hcintBNA        = 1 << 11
	hcintXCS        = 1 << 12
	hcintDescRoll   = 1 << 13

	hcintErrMask = hcintAHBErr | hcintStall | hcintXactErr | hcintBblErr |
		hcintFrmOvRun | hcintDataTglErr | hcintBNA | hcintXCS
	hcintDoneMask = hcintXferCompl | hcintChHltd

	hctsizXferSizeMsk = 0x7ffff
	hctsizPktCntSh    = 19
	hctsizPktCntMsk   = 0x3ff << hctsizPktCntSh
	hctsizPIDSh       = 29
	hctsizPIDMsk      = 0x3 << hctsizPIDSh
	hctsizDoPng       = 1 << 31

	// HCTSIZ.PID encoding on the DWC2 host core (databook HCTSIZ field):
	// DATA0=0, DATA2=1, DATA1=2, MDATA/SETUP=3.
	pidData0 = 0
	pidData2 = 1
	pidData1 = 2
	pidSetup = 3
)

// USB transfer types as encoded in HCCHAR.EPTYPE and the endpoint
// descriptor bmAttributes.
const (
	epTypeControl = 0
	epTypeIso     = 1
	epTypeBulk    = 2
	epTypeIntr    = 3
)

// regWindow is the register access layer the controller drives: the
// baremetal backend binds it to pkg/esp/internal/mmio, host tests bind a
// word map with a scripted controller model.
type regWindow interface {
	Read(addr uintptr) uint32
	Write(addr uintptr, v uint32)
	Set(addr uintptr, mask uint32)
	Clear(addr uintptr, mask uint32)
}

// frameListMem backs the periodic frame list the DWC2 scheduler reads via
// AHB master. It is a package global so its address is stable, and the
// controller programs HFLBAddr with a 512-byte-aligned slice of it (the
// core needs that alignment for frame-list rollover).
var frameListMem [192]uint32

func frameList() *[32]uint32 {
	base := unsafe.Pointer(&frameListMem[0])
	off := (uintptr(512) - uintptr(base)%512) % 512
	return (*[32]uint32)(unsafe.Add(base, off))
}

func frameListAddr() uintptr {
	return uintptr(unsafe.Pointer(frameList()))
}

// controller is the DWC2 host core instance.
type controller struct {
	reg    regWindow
	base   uintptr
	chans  int
	hsPHY  bool
	fifoRX uint32
	fifoNP uint32
	fifoP  uint32

	frameAddr uintptr

	// waitUS spins for approximately us microseconds. The baremetal backend
	// points it at the chip cycle counter; host tests leave it as a no-op.
	waitUS func(uint32)
	// idle optionally yields the cooperative scheduler between port polls.
	idle func()

	chInUse  uint32
	nextAddr uint8
	closed   bool
}

// newController brings the DWC2 core up in host mode (slave/PIO transfers,
// polled completion, no interrupts) and powers the root port.
func newController(reg regWindow, base uintptr) (*controller, error) {
	initSentinels()
	id := reg.Read(base + regGSNPSID)
	if id>>16 != 0x4f54 {
		return nil, ErrNoController
	}
	hwcfg2 := reg.Read(base + regGHWCFG2)
	chans := int((hwcfg2>>14)&0xf) + 1
	if chans > 16 {
		chans = 16
	}
	hsPHY := (hwcfg2>>6)&0x3 != 0
	hwcfg3 := reg.Read(base + regGHWCFG3)
	depth := (hwcfg3 >> 16) & 0xffff
	if depth < 128 {
		return nil, ErrNoController
	}

	c := &controller{
		reg:       reg,
		base:      base,
		chans:     chans,
		hsPHY:     hsPHY,
		fifoRX:    depth / 2,
		fifoNP:    depth / 4,
		fifoP:     depth / 4,
		frameAddr: frameListAddr(),
		waitUS:    func(uint32) {},
		nextAddr:  1,
	}
	if err := c.initHost(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *controller) chanBase(ch int) uintptr {
	return c.base + regChanBase + uintptr(ch)*regChanStride
}

// fifoAddr is the host transmit FIFO access for channel ch: host channels
// each have a 4 KiB window at 0x1000+0x1000*ch; the receive FIFO is read
// through channel 0's window.
func (c *controller) fifoAddr(ch int) uintptr {
	return c.base + regFIFO0 + uintptr(ch)*regFIFOStride
}

func (c *controller) rxAddr() uintptr { return c.base + regFIFO0 }

// coreReset issues a soft reset of the core and waits for it to finish.
// The S3 self-clears CSRST; the S31 (v4.30a) core raises CSFTRSTDONE and
// needs CSRST cleared and the done bit written back as 1.
func (c *controller) coreReset() error {
	c.reg.Write(c.base+regGRSTCTL, grstCSftRst)
	for i := 0; i < 10000; i++ {
		v := c.reg.Read(c.base + regGRSTCTL)
		if v&grstCSftRst == 0 || v&grstCSftRstDone != 0 {
			v &^= grstCSftRst
			if v&grstCSftRstDone != 0 {
				v |= grstCSftRstDone // write 1 to clear
			}
			c.reg.Write(c.base+regGRSTCTL, v)
			break
		}
		if i == 9999 {
			return ErrTimeout
		}
	}
	for i := 0; i < 10000; i++ {
		if c.reg.Read(c.base+regGRSTCTL)&grstAHBIdle != 0 {
			return nil
		}
	}
	return ErrTimeout
}

// flushFIFOs flushes all transmit FIFOs (TXFNUM 0x10 selects all) and the
// receive FIFO, waiting for the flush bits to clear.
func (c *controller) flushFIFOs() error {
	c.reg.Write(c.base+regGRSTCTL, grstTxFlsH|(grstTxFNumAll<<grstTxFNumSh))
	for i := 0; i < 10000; i++ {
		if c.reg.Read(c.base+regGRSTCTL)&grstTxFlsH == 0 {
			break
		}
		if i == 9999 {
			return ErrTimeout
		}
	}
	c.reg.Write(c.base+regGRSTCTL, grstRxFlsH)
	for i := 0; i < 10000; i++ {
		if c.reg.Read(c.base+regGRSTCTL)&grstRxFlsH == 0 {
			return nil
		}
		if i == 9999 {
			return ErrTimeout
		}
	}
	return ErrTimeout
}

// initHost runs the host-mode bring-up sequence: slave mode, forced host
// mode, FIFO partition, FIFO flush, periodic frame list, channel reset and
// root-port power.
func (c *controller) initHost() error {
	c.reg.Write(c.base+regGAHBCFG, 0) // slave mode, AHB single, interrupts off
	gusb := c.reg.Read(c.base + regGUSBCFG)
	gusb &^= gusbForceDev
	gusb |= gusbForceHost
	if c.hsPHY {
		gusb &^= gusbTOUTCALMsk
		gusb |= 5 // 5 PHY clocks for the HS UTMI PHY (IDF set_defaults)
		gusb |= gusbPHYIF16
		gusb &^= gusbULPIUTMI
		gusb &^= gusbPHYSel
	}
	c.reg.Write(c.base+regGUSBCFG, gusb)

	// Soft-reset the core before touching the FIFO geometry: the reset
	// returns the FIFO pointers and channel state to their defaults.
	if err := c.coreReset(); err != nil {
		return err
	}

	c.reg.Write(c.base+regGINTMSK, 0)
	c.reg.Write(c.base+regGINTSTS, 0xffffffff) // write 1 to clear all

	// FIFO partition: RX at 0, non-periodic TX after RX, periodic TX after
	// both. Start addresses and depths are in 32-bit words.
	c.reg.Write(c.base+regGRXFSIZ, c.fifoRX)
	c.reg.Write(c.base+regGNPTXFSIZ, (c.fifoNP<<16)|c.fifoRX)
	c.reg.Write(c.base+regHPTXFSIZ, (c.fifoP<<16)|(c.fifoRX+c.fifoNP))
	if err := c.flushFIFOs(); err != nil {
		return err
	}

	// Host config: slave mode (DESCDMA=0), 32-entry periodic frame list and
	// the periodic scheduler enabled. FSLSPCLKSEL is programmed in
	// configurePortClock once the device speed is known.
	hcfg := uint32(2) << hcfgFrListEnSh
	hcfg |= hcfgPerSchedEna
	c.reg.Write(c.base+regHCFG, hcfg)
	c.reg.Write(c.base+regHFLBAddr, uint32(c.frameAddr))
	fl := frameList()
	for i := range fl {
		fl[i] = 0
	}

	c.reg.Write(c.base+regHAINTMSK, 0)
	for ch := 0; ch < c.chans; ch++ {
		cr := c.chanBase(ch)
		c.reg.Write(cr+chHCCHAR, 0)
		c.reg.Write(cr+chHCINTMSK, 0)
		c.reg.Write(cr+chHCINT, 0xffffffff)
	}
	// Power the root port (PRTPWR) without touching the W1C change bits.
	c.hprtUpdate(hprtPwr, 0)
	return nil
}

// hprtUpdate updates the port register: bits in set are ORed, bits in clr
// are cleared, and the write-1-to-clear change bits (including the W1C
// PRTENA disable bit) are masked out first so they are never triggered by
// accident. Passing a W1C bit in set writes 1 to clear it.
func (c *controller) hprtUpdate(set, clr uint32) uint32 {
	v := c.reg.Read(c.base + regHPRT)
	v &^= hprtW1C
	v |= set
	v &^= clr
	c.reg.Write(c.base+regHPRT, v)
	return v
}

// PortStatus is the root-hub port state decoded from HPRT.
type PortStatus struct {
	Connected   bool
	Enabled     bool
	Powered     bool
	Overcurrent bool
	Speed       Speed
	// Latched HPRT change bits (cleared with ClearPortChanges or ResetPort).
	ConnectChanged     bool
	EnableChanged      bool
	OvercurrentChanged bool
}

func portStatusFrom(v uint32) PortStatus {
	return PortStatus{
		Connected:          v&hprtConnSts != 0,
		Enabled:            v&hprtEna != 0,
		Powered:            v&hprtPwr != 0,
		Overcurrent:        v&hprtOvCurAct != 0,
		Speed:              speedFromHPRT(v),
		ConnectChanged:     v&hprtConnDet != 0,
		EnableChanged:      v&hprtEnaChg != 0,
		OvercurrentChanged: v&hprtOvCurChg != 0,
	}
}

func speedFromHPRT(v uint32) Speed {
	switch (v & hprtSpdMsk) >> hprtSpdSh {
	case 0:
		return SpeedHigh
	case 1:
		return SpeedFull
	case 2:
		return SpeedLow
	}
	return SpeedUnknown
}

func (c *controller) portStatus() PortStatus {
	return portStatusFrom(c.reg.Read(c.base + regHPRT))
}

// configurePortClock sets the FSLS PHY clock divider and frame interval for
// the detected device speed (IDF usb_dwc_ll_hcfg_set_fsls_phy_clock and
// usb_dwc_ll_hfir_set_frame_interval). HS UTMI PHYs need no such setup.
func (c *controller) configurePortClock(speed Speed) {
	if c.hsPHY {
		return
	}
	hcfg := c.reg.Read(c.base + regHCFG)
	hcfg &^= hcfgFSLSPclkSelMsk
	frint := uint32(6000)
	if speed == SpeedFull {
		hcfg |= 1 // 30/60 MHz PHY clock
		frint = 48000
	} else {
		hcfg |= 2 // 48 MHz PHY clock
	}
	c.reg.Write(c.base+regHCFG, hcfg)
	c.reg.Write(c.base+regHFIR, frint)
}

// resetPort pulses the root-port reset for 10 ms and waits for the port to
// enable, then programs the port clock for the detected speed.
func (c *controller) resetPort() (PortStatus, error) {
	st := c.portStatus()
	if !st.Powered {
		c.hprtUpdate(hprtPwr, 0)
	}
	c.hprtUpdate(hprtConnDet|hprtEnaChg|hprtOvCurChg, 0)
	c.hprtUpdate(hprtReset, 0)
	c.waitUS(10000)
	c.hprtUpdate(0, hprtReset)
	for i := 0; i < 1000; i++ {
		v := c.reg.Read(c.base + regHPRT)
		if v&hprtReset == 0 && v&hprtEna != 0 {
			st = portStatusFrom(v)
			c.configurePortClock(st.Speed)
			return st, nil
		}
		c.waitUS(100)
	}
	return PortStatus{}, ErrTimeout
}

// waitConnect polls the port for a connected device for up to ms milliseconds.
func (c *controller) waitConnect(ms int) (PortStatus, error) {
	if ms < 1 {
		ms = 1
	}
	for i := 0; i < ms; i++ {
		st := c.portStatus()
		if st.Connected {
			return st, nil
		}
		c.waitPollIdle()
	}
	return PortStatus{}, ErrNoDevice
}

// waitDisconnect polls until the root port reports no device. It returns
// ErrTimeout if the device stays connected for the whole window.
func (c *controller) waitDisconnect(ms int) (PortStatus, error) {
	if ms < 1 {
		ms = 1
	}
	for i := 0; i < ms; i++ {
		st := c.portStatus()
		if !st.Connected {
			return st, nil
		}
		c.waitPollIdle()
	}
	return PortStatus{}, ErrTimeout
}

// waitPollIdle advances a port-poll interval. On baremetal the backend
// installs an idle hook that parks the cooperative fiber until the next
// millisecond tick; host tests leave it nil and stay fast.
func (c *controller) waitPollIdle() {
	if c.idle != nil {
		c.idle()
		return
	}
	c.waitUS(1000)
}

func (c *controller) allocChannel() int {
	for ch := 0; ch < c.chans; ch++ {
		if c.chInUse&(1<<uint(ch)) == 0 {
			c.chInUse |= 1 << uint(ch)
			return ch
		}
	}
	return -1
}

func (c *controller) freeChannel(ch int) {
	if ch >= 0 && ch < 16 {
		c.chInUse &^= 1 << uint(ch)
	}
}

// haltChannel requests a channel disable and waits until the core clears
// CHENA (the channel-halted condition).
func (c *controller) haltChannel(ch int) error {
	cr := c.chanBase(ch)
	v := c.reg.Read(cr + chHCCHAR)
	if v&hccharChEna == 0 {
		return nil
	}
	c.reg.Write(cr+chHCCHAR, (v&^hccharChEna)|hccharChDis)
	for i := 0; i < 1000; i++ {
		if c.reg.Read(cr+chHCCHAR)&hccharChEna == 0 {
			return nil
		}
	}
	return ErrTimeout
}

// schedulePeriodic adds or removes channel ch from the 32-entry periodic
// frame list. The endpoint interval is rounded down to a power of two so
// the slots divide the frame list evenly (IDF usb_dwc_hal_chan_set_ep_char).
func (c *controller) schedulePeriodic(ch, interval int, on bool) {
	if interval <= 1 {
		interval = 1
	}
	if interval > 32 {
		interval = 32
	}
	step := 1
	for step*2 <= interval {
		step *= 2
	}
	fl := frameList()
	bit := uint32(1) << uint(ch)
	for i := 0; i < 32; i += step {
		if on {
			fl[i] |= bit
		} else {
			fl[i] &^= bit
		}
	}
}

func hcintError(ints uint32) error {
	switch {
	case ints&hcintStall != 0:
		return ErrStall
	case ints&hcintDataTglErr != 0:
		return ErrDataToggle
	case ints&hcintBblErr != 0:
		return ErrBabble
	case ints&hcintXactErr != 0:
		return ErrTransaction
	case ints&hcintBNA != 0 || ints&hcintAHBErr != 0:
		return ErrBusError
	case ints&hcintFrmOvRun != 0:
		return ErrFrameOverrun
	case ints&hcintXCS != 0:
		return ErrTransaction
	}
	return ErrTransaction
}

// xferReq describes one host-channel transaction.
type xferReq struct {
	devAddr  uint8
	epNum    uint8
	epType   uint8
	in       bool
	mps      uint16
	lspd     bool
	pid      uint32
	data     []byte
	periodic bool
	interval int
	timeout  int // loop iterations; 0 selects the default
}

type xferResult struct {
	n   int
	pid uint32
}

// drainRXEntry processes one pending RX status entry (GRXSTSP + FIFO data
// for an IN data packet) and reports whether an entry was consumed. When
// buf or recv is nil the payload words of an IN data packet are still
// popped from the RX FIFO (they belong to the entry) but not stored, which
// is how stale or foreign entries are discarded.
func (c *controller) drainRXEntry(buf []byte, recv *int) bool {
	if c.reg.Read(c.base+regGINTSTS)&gintRXFLVL == 0 {
		return false
	}
	sts := c.reg.Read(c.base + regGRXSTSP)
	bcnt := int((sts >> 4) & 0x7ff)
	pktsts := (sts >> 17) & 0xf
	if pktsts == 2 && bcnt > 0 {
		words := (bcnt + 3) / 4
		for w := 0; w < words; w++ {
			v := c.reg.Read(c.rxAddr())
			if buf == nil || recv == nil {
				continue
			}
			for b := 0; b < 4; b++ {
				if w*4+b >= bcnt {
					break
				}
				if *recv < len(buf) {
					buf[*recv] = byte(v >> (8 * b))
				}
				*recv++
			}
		}
	}
	return true
}

// drainRXEntries pops up to max pending RX status entries. It returns the
// number of entries consumed.
func (c *controller) drainRXEntries(buf []byte, recv *int, max int) int {
	n := 0
	for n < max && c.drainRXEntry(buf, recv) {
		n++
	}
	return n
}

// discardRX pops every pending RX status entry and its payload words
// without storing anything. The DWC2 host core queues a status entry for
// OUT and SETUP completions as well as IN data packets and channel halts;
// after a failed or aborted transfer those entries would otherwise linger
// and be read as the next transfer's data (or overflow the RX FIFO).
func (c *controller) discardRX() {
	c.drainRXEntries(nil, nil, 4096)
}

// transfer executes one slave-mode host transfer on a freshly allocated
// channel and returns the byte count and the HCTSIZ PID the core leaves
// for the next transfer (data-toggle tracking).
func (c *controller) transfer(req *xferReq) (xferResult, error) {
	ch := c.allocChannel()
	if ch < 0 {
		return xferResult{}, ErrNoChannel
	}
	defer c.freeChannel(ch)

	cr := c.chanBase(ch)
	if err := c.haltChannel(ch); err != nil {
		return xferResult{}, err
	}
	c.reg.Write(cr+chHCINT, 0xffffffff)
	c.reg.Write(cr+chHCINTMSK, 0)

	mps := req.mps
	if mps == 0 {
		mps = 64
	}
	nbytes := len(req.data)
	var buf []byte
	var xferSize, pktCnt uint32
	if req.in {
		if nbytes == 0 {
			pktCnt, xferSize = 1, 0
		} else {
			np := (nbytes + int(mps) - 1) / int(mps)
			xferSize = uint32(np) * uint32(mps)
			pktCnt = uint32(np)
			if nbytes == int(xferSize) {
				buf = req.data
			} else {
				// The core expects XFERSIZE as a multiple of MPS for IN;
				// receive into a bounce buffer and copy the short result out.
				buf = make([]byte, xferSize)
			}
		}
	} else {
		buf = req.data
		if nbytes == 0 {
			pktCnt, xferSize = 1, 0
		} else {
			np := (nbytes + int(mps) - 1) / int(mps)
			xferSize = uint32(nbytes)
			pktCnt = uint32(np)
		}
	}

	if pktCnt > hctsizPktCntMsk>>hctsizPktCntSh || xferSize > hctsizXferSizeMsk {
		return xferResult{}, ErrTransferTooLarge
	}

	tsiz := (xferSize & hctsizXferSizeMsk) |
		((pktCnt << hctsizPktCntSh) & hctsizPktCntMsk) |
		((req.pid << hctsizPIDSh) & hctsizPIDMsk)
	c.reg.Write(cr+chHCTSIZ, tsiz)

	hcchar := uint32(mps) & hccharMPSMsk
	hcchar |= uint32(req.epNum&0xf) << hccharEPNumSh
	if req.in {
		hcchar |= hccharEPDir
	}
	if req.lspd {
		hcchar |= hccharLspdDev
	}
	hcchar |= uint32(req.epType&0x3) << hccharEPTypeSh
	hcchar |= uint32(req.devAddr&0x7f) << hccharDevAddrSh
	if req.periodic {
		if c.reg.Read(c.base+regHFNUM)&1 != 0 {
			hcchar |= hccharOddFrm
		}
		c.schedulePeriodic(ch, req.interval, true)
	}
	c.reg.Write(cr+chHCCHAR, hcchar|hccharChEna)

	limit := req.timeout
	if limit <= 0 {
		limit = 2000000
	}
	recv := 0
	sent := 0
	done := false
	var xerr error
	for i := 0; i < limit; i++ {
		progressed := false
		// The RX FIFO carries status entries for OUT/SETUP completions and
		// channel halts too, not only IN data packets: pop them in every
		// direction (discarding their payload) so the FIFO never fills up.
		if req.in {
			if c.drainRXEntry(buf, &recv) {
				progressed = true
			}
		} else if c.drainRXEntry(nil, nil) {
			progressed = true
		}
		if !req.in && sent < len(req.data) {
			chunk := len(req.data) - sent
			if chunk > int(mps) {
				chunk = int(mps)
			}
			words := (chunk + 3) / 4
			var space uint32
			if req.periodic {
				space = c.reg.Read(c.base+regHPTXSTS) & 0xffff
			} else {
				space = c.reg.Read(c.base+regGNPTXSTS) & 0xffff
			}
			if space >= uint32(words) {
				fifo := c.fifoAddr(ch)
				for w := 0; w < words; w++ {
					var v uint32
					for b := 0; b < 4; b++ {
						idx := sent + w*4 + b
						if idx < len(req.data) {
							v |= uint32(req.data[idx]) << (8 * b)
						}
					}
					c.reg.Write(fifo, v)
				}
				sent += chunk
				progressed = true
			}
		}
		ints := c.reg.Read(cr + chHCINT)
		if ints&hcintErrMask != 0 {
			xerr = hcintError(ints)
			break
		}
		if ints&hcintDoneMask != 0 {
			// The core queues one RX status entry per data packet plus the
			// transfer-completed entry before raising XFERCOMPL. Pop the
			// transfer's own entries into buf (IN only), then drop anything
			// still queued (OUT/SETUP status entries, stale entries from an
			// earlier aborted transfer).
			if req.in {
				c.drainRXEntries(buf, &recv, int(pktCnt)+2)
			}
			c.discardRX()
			done = true
			break
		}
		if !progressed {
			c.waitUS(1)
		}
	}

	if xerr != nil || !done {
		_ = c.haltChannel(ch)
		c.reg.Write(cr+chHCINT, 0xffffffff)
		if req.periodic {
			c.schedulePeriodic(ch, req.interval, false)
		}
		// Drop whatever the aborted transfer left in the RX FIFO so the
		// next IN does not read a stale packet (or status entry) as its own.
		c.discardRX()
		if xerr != nil {
			return xferResult{}, xerr
		}
		return xferResult{}, ErrTimeout
	}

	if err := c.haltChannel(ch); err != nil {
		c.reg.Write(cr+chHCINT, 0xffffffff)
		if req.periodic {
			c.schedulePeriodic(ch, req.interval, false)
		}
		c.discardRX()
		return xferResult{}, err
	}
	// Halting the channel queues a channel-halted RX status entry; pop it
	// now rather than leaving it for the next transfer.
	c.discardRX()
	nextPID := (c.reg.Read(cr+chHCTSIZ) >> hctsizPIDSh) & 0x3
	c.reg.Write(cr+chHCINT, 0xffffffff)
	if req.periodic {
		c.schedulePeriodic(ch, req.interval, false)
	}

	if req.in {
		n := recv
		if n > nbytes {
			n = nbytes
		}
		if buf != nil && len(req.data) > 0 && len(buf) > 0 && &buf[0] != &req.data[0] {
			copy(req.data, buf[:n])
		}
		return xferResult{n: n, pid: nextPID}, nil
	}
	return xferResult{n: sent, pid: nextPID}, nil
}

// controlTransfer runs a control transfer: setup stage, optional data stage
// and the status stage in the opposite direction.
func (c *controller) controlTransfer(devAddr uint8, mps uint16, lspd bool, setup [8]byte, data []byte) (int, error) {
	if len(data) > 0xffff {
		return 0, ErrTransferTooLarge
	}
	dirIn := setup[0]&0x80 != 0
	wLength := int(setup[6]) | int(setup[7])<<8
	if wLength > len(data) {
		wLength = len(data)
	}
	setupSlice := setup[:]
	if _, err := c.transfer(&xferReq{
		devAddr: devAddr, epType: epTypeControl, in: false,
		mps: mps, lspd: lspd, pid: pidSetup, data: setupSlice,
	}); err != nil {
		return 0, err
	}
	n := 0
	if wLength > 0 {
		r, err := c.transfer(&xferReq{
			devAddr: devAddr, epType: epTypeControl, in: dirIn,
			mps: mps, lspd: lspd, pid: pidData1, data: data[:wLength],
		})
		if err != nil {
			return 0, err
		}
		n = r.n
	}
	// Status stage: opposite direction of the data stage, zero length, DATA1.
	statusIn := !dirIn || wLength == 0
	if _, err := c.transfer(&xferReq{
		devAddr: devAddr, epType: epTypeControl, in: statusIn,
		mps: mps, lspd: lspd, pid: pidData1, data: nil,
	}); err != nil {
		return 0, err
	}
	return n, nil
}

// getDescriptor issues GET_DESCRIPTOR and returns the bytes received.
func (c *controller) getDescriptor(devAddr uint8, mps uint16, lspd bool, descType, descIndex uint8, langID, length uint16) ([]byte, error) {
	var setup [8]byte
	setup[0] = 0x80      // device-to-host, standard, device
	setup[1] = 6         // GET_DESCRIPTOR
	setup[2] = descIndex // wValue low byte: descriptor index
	setup[3] = descType  // wValue high byte: descriptor type
	setup[4] = byte(langID)
	setup[5] = byte(langID >> 8)
	setup[6] = byte(length)
	setup[7] = byte(length >> 8)
	buf := make([]byte, length)
	n, err := c.controlTransfer(devAddr, mps, lspd, setup, buf)
	if err != nil {
		return nil, err
	}
	if n > len(buf) {
		n = len(buf)
	}
	return buf[:n], nil
}

// setAddress issues SET_ADDRESS (host-to-device, no data stage).
func (c *controller) setAddress(addr uint8, mps uint16, lspd bool) error {
	var setup [8]byte
	setup[0] = 0x00 // host-to-device, standard, device
	setup[1] = 5    // SET_ADDRESS
	setup[2] = addr
	_, err := c.controlTransfer(0, mps, lspd, setup, nil)
	return err
}

// setConfiguration issues SET_CONFIGURATION (host-to-device, no data stage).
func (c *controller) setConfiguration(devAddr uint8, mps uint16, lspd bool, value uint8) error {
	var setup [8]byte
	setup[0] = 0x00
	setup[1] = 9 // SET_CONFIGURATION
	setup[2] = value
	_, err := c.controlTransfer(devAddr, mps, lspd, setup, nil)
	return err
}

// readString reads a string descriptor (index 0 returns the first LANGID,
// which then selects the language for the requested string).
func (c *controller) readString(addr uint8, mps uint16, lspd bool, index uint8) (string, error) {
	lang, err := c.getDescriptor(addr, mps, lspd, DescString, 0, 0, 4)
	if err != nil {
		return "", err
	}
	if len(lang) < 4 || lang[1] != DescString {
		return "", ErrInvalidDescriptor
	}
	langID := uint16(lang[2]) | uint16(lang[3])<<8
	raw, err := c.getDescriptor(addr, mps, lspd, DescString, index, langID, 255)
	if err != nil {
		return "", err
	}
	return parseStringDescriptor(raw)
}

// enumerate resets the root port, assigns address 1 and reads the device
// and configuration descriptors, then selects the first configuration.
func (c *controller) enumerate() (*Device, error) {
	st := c.portStatus()
	if !st.Connected {
		return nil, ErrNoDevice
	}
	st, err := c.resetPort()
	if err != nil {
		return nil, err
	}
	c.nextAddr = 2 // root reset invalidates downstream hub addresses
	return c.enumerateDevice(st.Speed, 1, nil, 0)
}

// allocateAddress returns the next free bus address for a downstream hub
// device. Address 0 is reserved for enumeration and address 1 for the root
// device; one-level hub enumeration needs only a few addresses.
func (c *controller) allocateAddress() (uint8, error) {
	for i := 0; i < 126; i++ {
		a := c.nextAddr
		c.nextAddr++
		if c.nextAddr == 0 {
			c.nextAddr = 2
		}
		if a >= 2 && a <= 127 {
			return a, nil
		}
	}
	return 0, ErrNoDevice
}

// enumerateDevice reads descriptors and initializes a device already given
// a bus address. The caller resets the root port or hub port beforehand.
func (c *controller) enumerateDevice(speed Speed, addr uint8, parent *Hub, port int) (*Device, error) {
	st := PortStatus{Speed: speed}
	lspd := speed == SpeedLow
	mps := uint16(64)
	if lspd {
		mps = 8
	}
	// Standard enumeration step 1: read the first 8 bytes of the device
	// descriptor to learn bMaxPacketSize0, then use it for everything else.
	head, err := c.getDescriptor(0, mps, lspd, DescDevice, 0, 0, 8)
	if err != nil {
		return nil, err
	}
	if len(head) < 8 || head[1] != DescDevice {
		return nil, ErrInvalidDescriptor
	}
	switch head[7] {
	case 8, 16, 32, 64:
		mps = uint16(head[7])
	}
	raw, err := c.getDescriptor(0, mps, lspd, DescDevice, 0, 0, 18)
	if err != nil {
		return nil, err
	}
	dd, err := parseDeviceDescriptor(raw)
	if err != nil {
		return nil, err
	}

	if err := c.setAddress(addr, mps, lspd); err != nil {
		return nil, err
	}
	// USB 2.0 9.2.6.3: the device needs 2 ms of SetAddress recovery time.
	c.waitUS(2000)

	raw, err = c.getDescriptor(addr, mps, lspd, DescDevice, 0, 0, 18)
	if err != nil {
		return nil, err
	}
	dd, err = parseDeviceDescriptor(raw)
	if err != nil {
		return nil, err
	}

	hdr, err := c.getDescriptor(addr, mps, lspd, DescConfig, 0, 0, 9)
	if err != nil {
		return nil, err
	}
	if len(hdr) < 9 || hdr[1] != DescConfig {
		return nil, ErrInvalidDescriptor
	}
	total := uint16(hdr[2]) | uint16(hdr[3])<<8
	if total < 9 {
		return nil, ErrInvalidDescriptor
	}
	full, err := c.getDescriptor(addr, mps, lspd, DescConfig, 0, 0, total)
	if err != nil {
		return nil, err
	}
	cfgs, err := parseConfigDescriptors(full)
	if err != nil {
		return nil, err
	}
	if len(cfgs) > 0 {
		if err := c.setConfiguration(addr, mps, lspd, cfgs[0].Value); err != nil {
			return nil, err
		}
	}

	activeCfg := uint8(0)
	if len(cfgs) > 0 {
		activeCfg = cfgs[0].Value
	}
	d := &Device{
		c:              c,
		parent:         parent,
		Port:           port,
		Speed:          st.Speed,
		Configuration:  activeCfg,
		Address:        addr,
		MaxPacketSize0: uint8(mps),
		Descriptor:     dd,
		Configs:        cfgs,
	}
	// String descriptors are optional; a failure leaves the name empty.
	if dd.Manufacturer != 0 {
		if s, err := c.readString(addr, mps, lspd, dd.Manufacturer); err == nil {
			d.Manufacturer = s
		}
	}
	if dd.Product != 0 {
		if s, err := c.readString(addr, mps, lspd, dd.Product); err == nil {
			d.Product = s
		}
	}
	if dd.Serial != 0 {
		if s, err := c.readString(addr, mps, lspd, dd.Serial); err == nil {
			d.Serial = s
		}
	}
	return d, nil
}

// close shuts the controller down: halts every channel and drops port power.
func (c *controller) close() error {
	if c.closed {
		return nil
	}
	for ch := 0; ch < c.chans; ch++ {
		_ = c.haltChannel(ch)
		c.reg.Write(c.chanBase(ch)+chHCINT, 0xffffffff)
	}
	c.hprtUpdate(0, hprtPwr)
	c.reg.Write(c.base+regGINTMSK, 0)
	c.closed = true
	return nil
}
