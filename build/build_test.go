package build

import (
	"context"
	"errors"
	"testing"
)

func TestSessionRequiresExplicitDriver(t *testing.T) {
	sess, err := NewSession(Config{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Build(context.Background(), "."); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("Build error = %v, want ErrNoDriver", err)
	}
	if _, err := sess.Test(context.Background(), "."); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("Test error = %v, want ErrNoDriver", err)
	}
}
