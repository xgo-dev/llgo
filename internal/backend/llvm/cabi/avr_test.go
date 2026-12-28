package cabi

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRTargetClassification(t *testing.T) {
	for _, name := range []string{"atmega328p", "arduino"} {
		spec, err := target.Resolve("", "", name)
		if err != nil {
			t.Fatalf("target.Resolve(%q): %v", name, err)
		}
		ct := ResolveTarget(spec, spec.PtrSize())
		if ct.Family != FamilyAVR {
			t.Fatalf("%s: Family = %v, want %v", name, ct.Family, FamilyAVR)
		}
		if ct.AddrSize != 2 || ct.I64Align != 1 {
			t.Fatalf("%s: AddrSize=%d I64Align=%d, want 2/1", name, ct.AddrSize, ct.I64Align)
		}
		clf, ok := LookupClassifier(ct, lir.CCC)
		if !ok || clf.Name() != "avr" {
			t.Fatalf("%s: LookupClassifier = (%v, %v), want avr", name, clf, ok)
		}
		if ext := ScalarExtAttr(ct, lir.PhysI8, lir.SignSigned); ext != ExtSignExt {
			t.Fatalf("%s: i8 signed ext = %v, want signext", name, ext)
		}
		if ext := ScalarExtAttr(ct, lir.PhysI16, lir.SignSigned); ext != ExtNone {
			t.Fatalf("%s: i16 signed ext = %v, want none", name, ext)
		}
	}
}
