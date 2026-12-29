//go:build windows

package diskcache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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

func TestPlatformRenameNoReplaceAndTouchWithOpenReaderWindows(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "immutable-d")
	src1 := filepath.Join(dir, "src1")
	src2 := filepath.Join(dir, "src2")
	want := []byte("immutable-payload")
	if err := os.WriteFile(src1, want, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("duplicate-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First move onto absent destination succeeds.
	if err := platformRenameNoReplace(src1, dst); err != nil {
		t.Fatalf("platformRenameNoReplace(absent): %v", err)
	}

	// Hold dst open for reading; no-replace move must fail with os.ErrExist
	// without disturbing the open reader, and touchFileTime must also succeed.
	reader, err := os.Open(dst)
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer reader.Close()

	if err := platformRenameNoReplace(src2, dst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("platformRenameNoReplace(existing) err = %v, want os.ErrExist", err)
	}
	targetTS := time.Unix(1_700_000_000, 0)
	if err := touchFileTime(dst, targetTS); err != nil {
		t.Fatalf("touchFileTime with open reader: %v", err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(targetTS) {
		t.Fatalf("ModTime = %v, want %v", info.ModTime(), targetTS)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read dst while open = (%q, %v), want %q", got, err, want)
	}
}
