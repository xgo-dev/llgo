package target

import "testing"

func TestFlashSizeInheritanceAndFormatDetail(t *testing.T) {
	parent, err := DecodeJSON([]byte(`{"binary-format":"esp32s3","flash-size":16}`))
	if err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	child, err := DecodeJSON([]byte(`{"binary-format":"esp32s3"}`))
	if err != nil {
		t.Fatalf("decode child: %v", err)
	}
	override, err := DecodeJSON([]byte(`{"binary-format":"esp32s3","flash-size":8}`))
	if err != nil {
		t.Fatalf("decode override: %v", err)
	}

	var spec Spec
	parent.ApplyTo(&spec)
	if spec.FlashSize != 16 || spec.FormatDetail() != "16" {
		t.Fatalf("parent flash-size/detail = %d/%q, want 16/16", spec.FlashSize, spec.FormatDetail())
	}
	child.ApplyTo(&spec)
	if spec.FlashSize != 16 || spec.FormatDetail() != "16" {
		t.Fatalf("child zero inherited = %d/%q, want 16/16", spec.FlashSize, spec.FormatDetail())
	}
	override.ApplyTo(&spec)
	if spec.FlashSize != 8 || spec.FormatDetail() != "8" {
		t.Fatalf("child override = %d/%q, want 8/8", spec.FlashSize, spec.FormatDetail())
	}

	if got := (&Spec{BinaryFormat: "uf2", UF2FamilyID: "0xe48bff56", FlashSize: 16}).FormatDetail(); got != "0xe48bff56" {
		t.Fatalf("uf2 FormatDetail = %q, want uf2 family id", got)
	}
	if got := (&Spec{BinaryFormat: "esp32s3"}).FormatDetail(); got != "" {
		t.Fatalf("default FormatDetail = %q, want empty", got)
	}
}
