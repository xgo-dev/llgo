package rtcontract

// GCProfile selects the compile-time GC / memory-management backend.
type GCProfile uint8

const (
	GCProfilePrecise GCProfile = iota // Default Native concurrent tri-color hybrid-WB
	GCProfileLinear                   // Wasm linear-memory precise GC
	GCProfileTiny                     // Embedded MCU 16B bitmap GC
	GCProfileNoGC                     // Zero-overhead monotonic bump allocator
	GCProfileBDWGC                    // Optional conservative Boehm-Demers-Weiser adapter
	GCProfileArena                    // Optional global/scoped region allocator
)

// GCModeCaps drives Stage 6.4 lowering so the compiler never hardcodes profile names.
type GCModeCaps struct {
	NeedsShadowRoots  bool // true: precise, linear, tiny; false: bdwgc, nogc, arena
	NeedsWriteBarrier bool // true: precise (conc.);   false: bdwgc, stw, tiny, nogc, arena
	NeedsTypeBitmap   bool // true: precise, linear, tiny; false: bdwgc (scan vs noscan only), nogc
	NeedsThreadReg    bool // true: bdwgc (GC_register_my_thread / GC_pthread_create)
	SupportsWeak      bool
	SupportsFinalizer bool
}

// Caps returns the lowering capability bits for p.
func (p GCProfile) Caps() GCModeCaps {
	switch p {
	case GCProfilePrecise:
		return GCModeCaps{
			NeedsShadowRoots:  true,
			NeedsWriteBarrier: true,
			NeedsTypeBitmap:   true,
			SupportsWeak:      true,
			SupportsFinalizer: true,
		}
	case GCProfileLinear:
		return GCModeCaps{
			NeedsShadowRoots:  true,
			NeedsTypeBitmap:   true,
			SupportsWeak:      true,
			SupportsFinalizer: true,
		}
	case GCProfileTiny:
		return GCModeCaps{
			NeedsShadowRoots: true,
			NeedsTypeBitmap:  true,
		}
	case GCProfileBDWGC:
		return GCModeCaps{
			NeedsThreadReg:    true,
			SupportsFinalizer: true,
		}
	default: // GCProfileNoGC, GCProfileArena
		return GCModeCaps{}
	}
}
