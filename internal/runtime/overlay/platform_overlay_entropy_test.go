package overlay_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestBareMetalEntropyOverlayResolution(t *testing.T) {
	for _, name := range []string{"riscv32-none", "cortex-m0"} {
		spec, err := target.Resolve("", "", name)
		if err != nil {
			t.Fatalf("target.Resolve(%q): %v", name, err)
		}
		cfg := overlay.Config{Target: spec, GoMinor: 27}
		if got := overlaySourceNames(t, "crypto/internal/entropy/v1.0.0", cfg); !slices.Equal(got, []string{"entropy_baremetal.go"}) {
			t.Errorf("crypto/internal/entropy/v1.0.0 = %v, want [entropy_baremetal.go]", got)
		}
		if got := overlaySourceNames(t, "crypto/internal/sysrand", cfg); !slices.Equal(got, []string{"rand_baremetal.go"}) {
			t.Errorf("crypto/internal/sysrand = %v, want [rand_baremetal.go]", got)
		}
	}
	host := hostTarget()
	if _, err := overlay.Resolve("crypto/internal/entropy/v1.0.0", overlay.Config{Target: host, GoMinor: 27}); err == nil {
		t.Error("crypto/internal/entropy/v1.0.0 resolved for a non-bare-metal target")
	}
}
