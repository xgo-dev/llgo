// USB descriptor types, parsers and the device-side descriptor structures.
package usbhost

// Standard descriptor types (USB 2.0 table 9-5).
const (
	DescDevice    = 1
	DescConfig    = 2
	DescString    = 3
	DescInterface = 4
	DescEndpoint  = 5
	DescHID       = 0x21
	DescReport    = 0x22
	DescHub       = 0x29
)

func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }

// DeviceDescriptor is the standard 18-byte device descriptor.
type DeviceDescriptor struct {
	Length            uint8
	DescriptorType    uint8
	USBVersion        uint16
	Class             uint8
	SubClass          uint8
	Protocol          uint8
	MaxPacketSize0    uint8
	VendorID          uint16
	ProductID         uint16
	DeviceVersion     uint16
	Manufacturer      uint8
	Product           uint8
	Serial            uint8
	NumConfigurations uint8
}

func parseDeviceDescriptor(b []byte) (DeviceDescriptor, error) {
	if len(b) < 18 || b[0] < 18 || b[1] != DescDevice {
		return DeviceDescriptor{}, ErrInvalidDescriptor
	}
	return DeviceDescriptor{
		Length:            b[0],
		DescriptorType:    b[1],
		USBVersion:        le16(b[2:4]),
		Class:             b[4],
		SubClass:          b[5],
		Protocol:          b[6],
		MaxPacketSize0:    b[7],
		VendorID:          le16(b[8:10]),
		ProductID:         le16(b[10:12]),
		DeviceVersion:     le16(b[12:14]),
		Manufacturer:      b[14],
		Product:           b[15],
		Serial:            b[16],
		NumConfigurations: b[17],
	}, nil
}

// EndpointDescriptor is one standard endpoint descriptor.
type EndpointDescriptor struct {
	Address       uint8
	Attributes    uint8
	MaxPacketSize uint16
	Interval      uint8
}

// Number returns the endpoint number (0..15).
func (e EndpointDescriptor) Number() uint8 { return e.Address & 0x0f }

// IsIn reports whether the endpoint is device-to-host (IN).
func (e EndpointDescriptor) IsIn() bool { return e.Address&0x80 != 0 }

// Type returns the transfer type: 0 control, 1 isochronous, 2 bulk,
// 3 interrupt.
func (e EndpointDescriptor) Type() uint8 { return e.Attributes & 0x03 }

// InterfaceDescriptor is one interface (alternate setting) within a
// configuration, with its endpoints.
type InterfaceDescriptor struct {
	Number           uint8
	AlternateSetting uint8
	NumEndpoints     uint8
	Class            uint8
	SubClass         uint8
	Protocol         uint8
	Endpoints        []EndpointDescriptor
}

// ConfigDescriptor is one configuration descriptor with its interfaces.
type ConfigDescriptor struct {
	Value       uint8
	Attributes  uint8
	MaxPower    uint8
	TotalLength uint16
	Interfaces  []InterfaceDescriptor
}

// parseConfigDescriptors walks a full configuration-descriptor blob (one or
// more configurations, each followed by its interface/endpoint/class
// descriptors) and returns the parsed configurations. The blob is checked
// against the declared sizes: each configuration's wTotalLength must end
// where the next configuration starts (or at the end of the blob), and
// every interface must be followed by exactly bNumEndpoints endpoint
// descriptors, so a malformed device cannot smuggle a config past the
// parser with a bogus endpoint count or length.
func parseConfigDescriptors(b []byte) ([]ConfigDescriptor, error) {
	var cfgs []ConfigDescriptor
	curCfg := -1
	curIf := -1
	cfgEnd := 0 // offset where the current configuration ends (wTotalLength)
	epSeen := 0 // endpoint descriptors seen under the current interface
	ifDone := func() bool {
		return curIf < 0 || epSeen == int(cfgs[curCfg].Interfaces[curIf].NumEndpoints)
	}
	for i := 0; i < len(b); {
		if i+2 > len(b) {
			return nil, ErrInvalidDescriptor
		}
		l := int(b[i])
		typ := b[i+1]
		if l < 2 || i+l > len(b) {
			return nil, ErrInvalidDescriptor
		}
		d := b[i : i+l]
		switch typ {
		case DescConfig:
			if curCfg >= 0 && i != cfgEnd {
				return nil, ErrInvalidDescriptor
			}
			if !ifDone() {
				return nil, ErrInvalidDescriptor
			}
			if l < 9 {
				return nil, ErrInvalidDescriptor
			}
			total := le16(d[2:4])
			if int(total) < l || i+int(total) > len(b) {
				return nil, ErrInvalidDescriptor
			}
			cfgs = append(cfgs, ConfigDescriptor{
				Value:       d[5],
				Attributes:  d[7],
				MaxPower:    d[8],
				TotalLength: total,
			})
			curCfg = len(cfgs) - 1
			curIf = -1
			cfgEnd = i + int(total)
		case DescInterface:
			if l < 9 || curCfg < 0 {
				return nil, ErrInvalidDescriptor
			}
			if !ifDone() {
				return nil, ErrInvalidDescriptor
			}
			cfgs[curCfg].Interfaces = append(cfgs[curCfg].Interfaces, InterfaceDescriptor{
				Number:           d[2],
				AlternateSetting: d[3],
				NumEndpoints:     d[4],
				Class:            d[5],
				SubClass:         d[6],
				Protocol:         d[7],
			})
			curIf = len(cfgs[curCfg].Interfaces) - 1
			epSeen = 0
		case DescEndpoint:
			if l < 7 || curCfg < 0 || curIf < 0 {
				return nil, ErrInvalidDescriptor
			}
			ep := EndpointDescriptor{
				Address:       d[2],
				Attributes:    d[3],
				MaxPacketSize: le16(d[4:6]),
				Interval:      d[6],
			}
			cfgs[curCfg].Interfaces[curIf].Endpoints =
				append(cfgs[curCfg].Interfaces[curIf].Endpoints, ep)
			epSeen++
		default:
			// Class- or vendor-specific descriptor (e.g. HID 0x21): skip.
		}
		i += l
	}
	if len(cfgs) == 0 || !ifDone() || cfgEnd != len(b) {
		return nil, ErrInvalidDescriptor
	}
	return cfgs, nil
}

// parseStringDescriptor decodes a UTF-16LE string descriptor.
func parseStringDescriptor(b []byte) (string, error) {
	if len(b) < 2 || b[0] < 2 || int(b[0]) > len(b) || b[1] != DescString {
		return "", ErrInvalidDescriptor
	}
	n := int(b[0])
	if (n-2)%2 != 0 {
		return "", ErrInvalidDescriptor
	}
	runes := make([]rune, 0, (n-2)/2)
	for i := 2; i+1 < n; i += 2 {
		runes = append(runes, rune(uint16(b[i])|uint16(b[i+1])<<8))
	}
	return string(runes), nil
}
