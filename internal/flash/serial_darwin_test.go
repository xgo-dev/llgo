//go:build darwin

package flash

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestDarwinListSerialPortsSmoke(t *testing.T) {
	ports, err := ListSerialPorts()
	if err != nil {
		t.Fatalf("ListSerialPorts failed on darwin: %v", err)
	}
	for i := 1; i < len(ports); i++ {
		if ports[i].Name < ports[i-1].Name {
			t.Fatalf("ports not sorted: %q after %q", ports[i].Name, ports[i-1].Name)
		}
	}
}

func TestDarwinTermiosIOCTLOnNonTTY(t *testing.T) {
	f, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer f.Close()

	err = configureDarwinTermios(int(f.Fd()), SerialMode{BaudRate: 115200}.withDefaults())
	if err == nil {
		t.Fatal("expected TIOCGETA on /dev/null to fail")
	}
	if !errors.Is(err, syscall.ENOTTY) && !errors.Is(err, syscall.ENODEV) {
		t.Fatalf("expected ENOTTY/ENODEV from Darwin ioctl, got: %v", err)
	}
}
