package gc

import "testing"

func TestTinyProfileRequestsShadowRoots(t *testing.T) {
	c := ProfileTiny.Caps()
	if !c.NeedsShadowRoots {
		t.Fatal("ProfileTiny.Caps().NeedsShadowRoots = false; the bare-metal precise GC overlay cannot see stack or package-global roots without shadow-root metadata")
	}
	if !c.NeedsTypeBitmap {
		t.Fatal("ProfileTiny.Caps().NeedsTypeBitmap = false; heap pointer bitmaps are required")
	}
	if c.NeedsWriteBarrier {
		t.Fatal("ProfileTiny.Caps().NeedsWriteBarrier = true; the tiny/bare-metal collector is stop-the-world and has no write barrier")
	}
}

func TestShadowRootProfiles(t *testing.T) {
	for _, p := range []Profile{ProfilePrecise, ProfileLinear, ProfileTiny} {
		if !p.Caps().NeedsShadowRoots {
			t.Errorf("profile %d does not request shadow roots", p)
		}
	}
	for _, p := range []Profile{ProfileNoGC, ProfileBDWGC, ProfileArena} {
		if p.Caps().NeedsShadowRoots {
			t.Errorf("profile %d unexpectedly requests shadow roots", p)
		}
	}
}
