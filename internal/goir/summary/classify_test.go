package summary_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir/summary"
)

func TestReflectValueCallEnablesTypeLinks(t *testing.T) {
	for _, sym := range []string{
		"(reflect.Value).Call",
		"(*reflect.Value).Call",
		"(reflect.Value).CallSlice",
		"(*reflect.Value).CallSlice",
		"(reflect.Value).call",
		"(*reflect.Value).call",
	} {
		if !summary.IsReflectTypeLinksSym(sym) {
			t.Errorf("IsReflectTypeLinksSym(%q) = false, want true", sym)
		}
		var fs summary.FuncSummary
		summary.RecordReflectTypeCapRef("main.main", sym, &fs)
		if !fs.UsesTypeLinks {
			t.Errorf("RecordReflectTypeCapRef(%q) did not set UsesTypeLinks", sym)
		}
		if fs.UsesDirectTypeLinks {
			t.Errorf("RecordReflectTypeCapRef(%q) must not set UsesDirectTypeLinks", sym)
		}
	}
	if summary.IsReflectTypeLinksSym("runtime.reflectcall") {
		t.Error("IsReflectTypeLinksSym(runtime.reflectcall) = true, want false so fmt/reflect.valueInterface strips typelinks")
	}
}
