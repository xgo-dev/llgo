//go:build !darwin && !linux && !windows

package flash

import (
	"path/filepath"
	"runtime"
)

func openSerial(name string, mode SerialMode) (SerialPort, error) {
	return nil, &PortError{Code: PortErrorUnsupported, Err: ErrUnsupportedOS}
}

func listSerialPorts() ([]PortInfo, error) {
	if runtime.GOOS == "freebsd" {
		matches, err := filepath.Glob("/dev/cuaU*")
		if err != nil {
			return nil, err
		}
		ports := make([]PortInfo, 0, len(matches))
		for _, m := range matches {
			ports = append(ports, PortInfo{Name: m, IsUSB: true})
		}
		sortPorts(ports)
		return ports, nil
	}
	return nil, &PortError{Code: PortErrorUnsupported, Err: ErrUnsupportedOS}
}
