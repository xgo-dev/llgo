# pkg/esp/usbhost — bare-metal DWC2 USB OTG host

USB host support for the ESP32-S3 (internal full-speed FSLS PHY) and
ESP32-S31 (internal high-speed UTMI PHY) USB OTG controllers, written as a
pure Go driver on the llgo bare-metal runtime: no ESP-IDF, no FreeRTOS, no C
glue.

The driver runs the DesignWare DWC2 core in **host mode, slave (PIO) transfers,
polled completion**: interrupts are masked (`GINTMSK = 0`) and every transfer
is waited on by reading `HCINT` in the calling goroutine. There is no ISR, so
nothing ever hands control back to the cooperative fiber scheduler from an
interrupt context, and the driver keeps working in any goroutine.

## API

```go
h, err := usbhost.Open()          // bring up clock/PHY, host mode, port power
if err != nil { ... }
defer h.Close()

if _, err := h.WaitConnect(2 * time.Second); err != nil { ... }
dev, err := h.Enumerate()         // bus reset, address 1, descriptors, strings
if err != nil { ... }

fmt.Println(dev.Descriptor.VendorID, dev.Product, dev.Configs[0].Interfaces)
```

* `Host`: `Open`, `Close`, `PortStatus`, `WaitConnect`, `ResetPort`, `Enumerate`.
* `Device`: `Control` (raw setup fields), `Transfer` (bulk and interrupt
  endpoints, data toggle tracked per endpoint), plus the parsed descriptor
  fields and strings.
* `OpenKeyboard(dev)` returns a `Keyboard` when the device has a HID boot
  keyboard interface (class 3 / subclass 1 / protocol 1). `Keyboard.Poll`
  waits for one 8-byte boot report; `ParseKeyboardReport` decodes a report.

Errors are `*esperr.Error` sentinels (`ErrNoController`, `ErrStall`,
`ErrTimeout`, ...) and work with `errors.Is`.

## Hardware

**ESP32-S3**: the OTG controller base is `0x60080000`; `chipInit` clocks and
resets the block, routes the internal full-speed PHY to the OTG core (this
takes GPIO19/GPIO20 away from USB-Serial/JTAG, so keep UART0 as the console),
enables the pads with host pull-downs, ties the OTG sense inputs to the
A-device levels and sets 40 mA drive strength on D-/D+.

**ESP32-S31**: USB OTG HS at `0x20300000` with the UTMI high-speed PHY. The
board must route that PHY to the OTG connector.

The controller does not supply VBUS on these boards: the attached device
needs a powered OTG adapter.

## Limits

* One device on the root port: no hubs, no split transactions, no
  isochronous endpoints, no suspend/resume.
* PIO/slave mode only: no DMA, no asynchronous request queue; a transfer
  blocks its caller until it completes or times out.
* The periodic frame list is a fixed 32-entry, 512-byte-aligned buffer;
  interrupt endpoints are scheduled at the largest power-of-two interval that
  divides it.
* Enumeration uses address 1 and the first configuration; alternate settings
  are not selected automatically.
* Timeouts poll the `HCINT`/`HPRT` registers with a short cycle-counter busy
  wait; a single transfer never yields the goroutine.
* The RX FIFO is drained in every direction: the core queues status entries
  for OUT/SETUP completions and channel halts as well as IN packets, so each
  transfer pops its own entries and discards any residue after a timeout or
  error (a stale packet can never be read as the next IN's payload).

## Verification

`go test ./pkg/esp/usbhost/` runs the whole driver against an in-memory DWC2
controller and a scripted USB device (`fake_test.go`): reset/flush timeouts,
port power/reset/connect, channel enable/disable, RX status FIFO, PIO FIFO
writes, control/bulk/interrupt state machines, data toggle checks, every
`HCINT` error bit and the HID keyboard path. The chip-tagged register init
files are covered by `usbhost_regs_esp32s3_test.go` and
`usbhost_regs_esp32s31_test.go` (run with `-tags esp32s3` / `-tags esp32s31`).
