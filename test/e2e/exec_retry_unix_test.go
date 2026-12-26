//go:build unix

package e2e

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
)

func isETXTBSY(err error) bool {
	return errors.Is(err, syscall.ETXTBSY)
}

func TestETXTBSYRetry_TransientThenSuccess(t *testing.T) {
	t.Parallel()
	attempts := 0
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		if attempts < 3 {
			return &os.PathError{Op: "fork/exec", Path: "/tmp/app", Err: syscall.ETXTBSY}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("runWithETXTBSYRetry returned error: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestETXTBSYRetry_NonETXTBSYFailsImmediately(t *testing.T) {
	t.Parallel()
	attempts := 0
	wantErr := &os.PathError{Op: "fork/exec", Path: "/tmp/missing", Err: syscall.EACCES}
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}
