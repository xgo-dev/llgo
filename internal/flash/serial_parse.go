package flash

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func parseUSBInterfaceSpec(spec string) (uint16, uint16, error) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("flash: could not parse USB VID/PID pair %q", spec)
	}
	vidStr := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[0])), "0x")
	pidStr := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[1])), "0x")
	if vidStr == "" || pidStr == "" {
		return 0, 0, fmt.Errorf("flash: could not parse USB VID/PID pair %q", spec)
	}
	vid, err := strconv.ParseUint(vidStr, 16, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("flash: could not parse USB vendor ID %q: %w", parts[0], err)
	}
	pid, err := strconv.ParseUint(pidStr, 16, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("flash: could not parse USB product ID %q: %w", parts[1], err)
	}
	return uint16(vid), uint16(pid), nil
}

func formatHexID(v uint64) string {
	return fmt.Sprintf("%04x", v&0xffff)
}

func sortPorts(ports []PortInfo) {
	slices.SortFunc(ports, func(a, b PortInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
}

// isLikelyDarwinUSBSerialName identifies common macOS USB serial callout device
// names as a fallback when ioreg metadata is unavailable.
func isLikelyDarwinUSBSerialName(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	for _, marker := range []string{
		"usbmodem",
		"usbserial",
		"slab_usbtouart",
		"wchusbserial",
		"pl2303",
		"cp210",
		"ftdi",
	} {
		if strings.Contains(base, marker) {
			return true
		}
	}
	return false
}

// parseDarwinIORegPlist parses the XML plist output of
// `ioreg -a -r -c IOUSBHostDevice` (or `IOUSBDevice`) and extracts all USB
// serial callout devices together with their ancestor USB VID, PID, serial
// number, and product name.
func parseDarwinIORegPlist(data []byte) ([]PortInfo, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	var root any
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("flash: parse ioreg plist: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "plist" {
			continue
		}
		val, err := decodePlistValue(dec, se)
		if err != nil {
			return nil, fmt.Errorf("flash: parse ioreg plist: %w", err)
		}
		root = val
		break
	}

	var ports []PortInfo
	seen := make(map[string]bool)
	collectDarwinIORegPorts(root, darwinUSBContext{}, &ports, seen)
	sortPorts(ports)
	return ports, nil
}

type darwinUSBContext struct {
	vid          string
	pid          string
	serialNumber string
	product      string
}

func decodePlistValue(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		m := make(map[string]any)
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				if t.Name.Local == "dict" {
					return m, nil
				}
			case xml.StartElement:
				if t.Name.Local != "key" {
					if _, err := decodePlistValue(dec, t); err != nil {
						return nil, err
					}
					continue
				}
				var key string
				if err := dec.DecodeElement(&key, &t); err != nil {
					return nil, err
				}
				valStart, err := nextStartElement(dec, "dict")
				if err != nil {
					return nil, err
				}
				if valStart == nil {
					return m, nil
				}
				val, err := decodePlistValue(dec, *valStart)
				if err != nil {
					return nil, err
				}
				m[key] = val
			}
		}
	case "array":
		var arr []any
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				if t.Name.Local == "array" {
					return arr, nil
				}
			case xml.StartElement:
				val, err := decodePlistValue(dec, t)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
		}
	case "string":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		return s, nil
	case "integer":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		v, err := strconv.ParseInt(strings.TrimSpace(s), 0, 64)
		if err != nil {
			return s, nil
		}
		return v, nil
	case "true":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return true, nil
	case "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return false, nil
	default:
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func nextStartElement(dec *xml.Decoder, parentEnd string) (*xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cp := t
			return &cp, nil
		case xml.EndElement:
			if t.Name.Local == parentEnd {
				return nil, nil
			}
		}
	}
}

func collectDarwinIORegPorts(node any, ctx darwinUSBContext, out *[]PortInfo, seen map[string]bool) {
	switch v := node.(type) {
	case []any:
		for _, elem := range v {
			collectDarwinIORegPorts(elem, ctx, out, seen)
		}
	case map[string]any:
		next := ctx
		if vid, ok := plistUint64(v["idVendor"]); ok {
			next.vid = formatHexID(vid)
		}
		if pid, ok := plistUint64(v["idProduct"]); ok {
			next.pid = formatHexID(pid)
		}
		for _, k := range []string{"USB Serial Number", "kUSBSerialNumberString"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				next.serialNumber = strings.TrimSpace(s)
				break
			}
		}
		for _, k := range []string{"USB Product Name", "kUSBProductString"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				next.product = strings.TrimSpace(s)
				break
			}
		}
		if callout, ok := v["IOCalloutDevice"].(string); ok && callout != "" {
			if !seen[callout] {
				seen[callout] = true
				*out = append(*out, PortInfo{
					Name:         callout,
					IsUSB:        true,
					VID:          next.vid,
					PID:          next.pid,
					SerialNumber: next.serialNumber,
					Product:      next.product,
				})
			}
		}
		if children, ok := v["IORegistryEntryChildren"]; ok {
			collectDarwinIORegPorts(children, next, out, seen)
		}
	}
}

func plistUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case string:
		u, err := strconv.ParseUint(strings.TrimSpace(n), 0, 64)
		if err != nil {
			return 0, false
		}
		return u, true
	default:
		return 0, false
	}
}

// discoverLinuxSysfsPorts enumerates serial devices from a Linux sysfs
// `/sys/class/tty` tree and resolves USB VID/PID/serial/product metadata from
// ancestor USB device directories.
func discoverLinuxSysfsPorts(sysClassTTY, devDir string) ([]PortInfo, error) {
	entries, err := os.ReadDir(sysClassTTY)
	if err != nil {
		return nil, err
	}
	var ports []PortInfo
	for _, entry := range entries {
		name := entry.Name()
		ttyDir := filepath.Join(sysClassTTY, name)
		devLink := filepath.Join(ttyDir, "device")
		if _, err := os.Stat(devLink); err != nil {
			// Skip virtual consoles and pseudo-terminals without a backing device.
			continue
		}
		devPath := filepath.Join(devDir, name)
		if _, err := os.Stat(devPath); err != nil {
			continue
		}

		info := PortInfo{Name: devPath}
		resolvedDev, err := filepath.EvalSymlinks(devLink)
		if err != nil {
			resolvedDev = devLink
		}
		if subsys, err := filepath.EvalSymlinks(filepath.Join(resolvedDev, "subsystem")); err == nil {
			base := filepath.Base(subsys)
			if base == "usb" || base == "usb-serial" {
				info.IsUSB = true
			}
		}

		cur := resolvedDev
		for range 8 {
			vidBytes, err1 := os.ReadFile(filepath.Join(cur, "idVendor"))
			pidBytes, err2 := os.ReadFile(filepath.Join(cur, "idProduct"))
			if err1 == nil && err2 == nil {
				vidStr := strings.ToLower(strings.TrimSpace(string(vidBytes)))
				pidStr := strings.ToLower(strings.TrimSpace(string(pidBytes)))
				if vid, e1 := strconv.ParseUint(vidStr, 16, 16); e1 == nil {
					if pid, e2 := strconv.ParseUint(pidStr, 16, 16); e2 == nil {
						info.IsUSB = true
						info.VID = formatHexID(vid)
						info.PID = formatHexID(pid)
						if b, err := os.ReadFile(filepath.Join(cur, "serial")); err == nil {
							info.SerialNumber = strings.TrimSpace(string(b))
						}
						if b, err := os.ReadFile(filepath.Join(cur, "product")); err == nil {
							info.Product = strings.TrimSpace(string(b))
						}
						break
					}
				}
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}

		// For legacy platform UARTs (ttyS*), skip ports without a bound driver.
		if !info.IsUSB && strings.HasPrefix(name, "ttyS") {
			if _, err := os.Stat(filepath.Join(resolvedDev, "driver")); err != nil {
				continue
			}
		}
		ports = append(ports, info)
	}
	sortPorts(ports)
	return ports, nil
}

// parseWindowsUSBDeviceID extracts 4-digit lowercase hex VID and PID from a
// Windows USB device registry key or hardware ID such as
// `VID_303A&PID_1001&MI_00` or `USB\VID_2341&PID_0043`.
func parseWindowsUSBDeviceID(hwID string) (vid, pid string, ok bool) {
	upper := strings.ToUpper(hwID)
	vidIdx := strings.Index(upper, "VID_")
	pidIdx := strings.Index(upper, "PID_")
	if vidIdx < 0 || pidIdx < 0 {
		return "", "", false
	}
	vidStart := vidIdx + 4
	pidStart := pidIdx + 4
	if vidStart+4 > len(upper) || pidStart+4 > len(upper) {
		return "", "", false
	}
	vHex := upper[vidStart : vidStart+4]
	pHex := upper[pidStart : pidStart+4]
	v, err1 := strconv.ParseUint(vHex, 16, 16)
	p, err2 := strconv.ParseUint(pHex, 16, 16)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return formatHexID(v), formatHexID(p), true
}

// normalizeWindowsPortPath converts COM port names like "COM10" into the
// Win32 device namespace form "\\.\COM10" required for ports >= COM10.
func normalizeWindowsPortPath(name string) string {
	trimmed := strings.TrimSpace(name)
	if strings.HasPrefix(trimmed, `\\.\`) || strings.HasPrefix(trimmed, `\\?\`) {
		return trimmed
	}
	if len(trimmed) >= 4 && strings.EqualFold(trimmed[:3], "COM") {
		if _, err := strconv.Atoi(trimmed[3:]); err == nil {
			return `\\.\` + strings.ToUpper(trimmed)
		}
	}
	return trimmed
}
