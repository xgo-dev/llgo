//go:build windows

package diskcache

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestIsPlatformTransientAccessErrWindows(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "access_denied_errno", err: syscall.ERROR_ACCESS_DENIED, want: true},
		{name: "sharing_violation_errno", err: errSharingViolation, want: true},
		{
			name: "wrapped_link_error_access_denied",
			err:  &os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.ERROR_ACCESS_DENIED},
			want: true,
		},
		{
			name: "wrapped_path_error_sharing_violation",
			err:  &os.PathError{Op: "open", Path: "a", Err: errSharingViolation},
			want: true,
		},
		{name: "os_err_permission", err: os.ErrPermission, want: true},
		{name: "file_not_found_errno", err: syscall.ERROR_FILE_NOT_FOUND, want: false},
		{name: "path_not_found_errno", err: syscall.ERROR_PATH_NOT_FOUND, want: false},
		{name: "os_err_not_exist", err: os.ErrNotExist, want: false},
		{name: "generic_error", err: errors.New("other"), want: false},
	}

	for _, tc := range cases {
		if got := isPlatformTransientAccessErr(tc.err); got != tc.want {
			t.Errorf("%s: isPlatformTransientAccessErr(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
