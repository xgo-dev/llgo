// Command esp-usbhost-s3 brings the ESP32-S3 native USB OTG port up in host
// mode, enumerates the attached device and prints its descriptors. If the
// device is a HID boot keyboard its reports are polled and key presses are
// printed.
//
// The OTG port is the same pair of pads (GPIO19/GPIO20) as USB-Serial/JTAG,
// so after the host controller takes the PHY over the only console left is
// UART0 (the CP2102N on the board, /dev/cu.usbmodem585A0472461). The board
// does not supply VBUS on that connector from software: the USB device needs
// a powered OTG adapter.
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"fmt"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/usbhost"
)

func printDevice(dev *usbhost.Device) {
	d := dev.Descriptor
	fmt.Printf("device: speed=%s addr=%d vid=%04x pid=%04x class=%d/%d/%d bcdUSB=%04x bcdDevice=%04x\n",
		dev.Speed, dev.Address, d.VendorID, d.ProductID, d.Class, d.SubClass, d.Protocol,
		d.USBVersion, d.DeviceVersion)
	fmt.Printf("  strings: manufacturer=%q product=%q serial=%q\n",
		dev.Manufacturer, dev.Product, dev.Serial)
	for ci, cfg := range dev.Configs {
		fmt.Printf("  config[%d]: value=%d total=%d attributes=0x%02x maxPower=%dmA\n",
			ci, cfg.Value, cfg.TotalLength, cfg.Attributes, int(cfg.MaxPower)*2)
		for ii, iface := range cfg.Interfaces {
			fmt.Printf("    interface[%d]: num=%d alt=%d class=%d/%d/%d endpoints=%d\n",
				ii, iface.Number, iface.AlternateSetting, iface.Class, iface.SubClass,
				iface.Protocol, len(iface.Endpoints))
			for ei, ep := range iface.Endpoints {
				fmt.Printf("      endpoint[%d]: addr=0x%02x type=%d mps=%d interval=%d\n",
					ei, ep.Address, ep.Type(), ep.MaxPacketSize, ep.Interval)
			}
		}
	}
}

func pollKeyboard(kb *usbhost.Keyboard, h *usbhost.Host) {
	println("usbhost-s3: HID keyboard ready, press keys")
	var prev usbhost.KeyboardReport
	for {
		if !h.PortStatus().Connected {
			println("usbhost-s3: device disconnected")
			return
		}
		rep, err := kb.Poll(100 * time.Millisecond)
		if err != nil {
			continue // ErrTimeout: no report this interval
		}
		if rep == prev {
			continue
		}
		prev = rep
		fmt.Printf("key report: mod=0x%02x keys=%d,%d,%d,%d,%d,%d\n",
			rep.Modifiers, rep.Keys[0], rep.Keys[1], rep.Keys[2],
			rep.Keys[3], rep.Keys[4], rep.Keys[5])
	}
}

func main() {
	println("usbhost-s3: start")
	h, err := usbhost.Open()
	if err != nil {
		println("usbhost-s3: open failed:", err.Error())
		return
	}
	defer h.Close()
	println("usbhost-s3: host controller up, plug a USB device into the OTG port")

	sawDevice := false
	for {
		st, err := h.WaitConnect(500 * time.Millisecond)
		if err != nil {
			if sawDevice {
				println("usbhost-s3: waiting for a device again")
				sawDevice = false
			}
			continue
		}
		sawDevice = true
		println("usbhost-s3: connected, speed:", st.Speed.String())
		dev, err := h.Enumerate()
		if err != nil {
			println("usbhost-s3: enumerate failed:", err.Error())
			time.Sleep(time.Second)
			continue
		}
		printDevice(dev)
		kb, err := usbhost.OpenKeyboard(dev)
		if err != nil {
			println("usbhost-s3: no HID keyboard on this device:", err.Error())
			for h.PortStatus().Connected {
				time.Sleep(100 * time.Millisecond)
			}
			println("usbhost-s3: device disconnected")
			continue
		}
		pollKeyboard(kb, h)
	}
}
