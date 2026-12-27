//go:build windows

package flash

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var (
	procGetLogicalDrives     = kernel32DLL.NewProc("GetLogicalDrives")
	procGetVolumeInformation = kernel32DLL.NewProc("GetVolumeInformationW")
)

func findOSMSDVolume(names []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("%w: no volume names specified", ErrMSDVolumeNotFound)
	}

	// Support explicit drive letters if provided directly (e.g. "D" or "D:").
	for _, want := range names {
		w := strings.TrimSpace(want)
		if len(w) == 1 && ((w[0] >= 'A' && w[0] <= 'Z') || (w[0] >= 'a' && w[0] <= 'z')) {
			root := strings.ToUpper(w) + `:\`
			if st, err := os.Stat(root); err == nil && st.IsDir() {
				return root, nil
			}
		} else if len(w) == 2 && w[1] == ':' {
			root := strings.ToUpper(w) + `\`
			if st, err := os.Stat(root); err == nil && st.IsDir() {
				return root, nil
			}
		}
	}

	mask, _, _ := procGetLogicalDrives.Call()
	if mask == 0 {
		return "", fmt.Errorf("%w: expected one of %v", ErrMSDVolumeNotFound, names)
	}

	volNameBuf := make([]uint16, 261)
	fsNameBuf := make([]uint16, 261)
	for i := range 26 {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		rootPtr, err := syscall.UTF16PtrFromString(root)
		if err != nil {
			continue
		}
		r1, _, _ := procGetVolumeInformation.Call(
			uintptr(unsafe.Pointer(rootPtr)),
			uintptr(unsafe.Pointer(&volNameBuf[0])),
			uintptr(len(volNameBuf)),
			0,
			0,
			0,
			uintptr(unsafe.Pointer(&fsNameBuf[0])),
			uintptr(len(fsNameBuf)),
		)
		if r1 == 0 {
			continue
		}
		label := strings.TrimSpace(syscall.UTF16ToString(volNameBuf))
		for _, want := range names {
			if strings.EqualFold(label, strings.TrimSpace(want)) {
				return root, nil
			}
		}
	}
	return "", fmt.Errorf("%w: expected one of %v", ErrMSDVolumeNotFound, names)
}
