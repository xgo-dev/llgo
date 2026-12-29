package ipa

import (
	"github.com/xgo-dev/llgo/internal/bincodec"
)

type binWriter struct {
	*bincodec.Encoder
}

func (w *binWriter) escapeSummary(es EscapeSummary) {
	mask := bincodec.PackBits8(
		es.known,
		es.noEscapeParamMask != 0,
		es.readOnlyParamMask != 0,
		es.retAliasParamMask != 0,
		es.envFieldNoEscapeMask != 0,
		len(es.retSlotParamMasks) > 0,
		es.contentEscapeParamMask != 0,
	)
	w.WriteUint8(mask)
	if mask&(1<<1) != 0 {
		w.WriteUvarint(es.noEscapeParamMask)
	}
	if mask&(1<<2) != 0 {
		w.WriteUvarint(es.readOnlyParamMask)
	}
	if mask&(1<<3) != 0 {
		w.WriteUvarint(es.retAliasParamMask)
	}
	if mask&(1<<4) != 0 {
		w.WriteUvarint(es.envFieldNoEscapeMask)
	}
	if mask&(1<<5) != 0 {
		w.WriteUvarintSlice(es.retSlotParamMasks)
	}
	if mask&(1<<6) != 0 {
		w.WriteUvarint(es.contentEscapeParamMask)
	}
}

type binReader struct {
	*bincodec.Decoder
}

func (r *binReader) readStringSet() map[string]bool {
	items := r.ReadInternedStrings()
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func (r *binReader) escapeSummary() EscapeSummary {
	var es EscapeSummary
	mask := r.ReadUint8()
	if r.Err() != nil {
		return es
	}
	if mask & ^uint8(0x7f) != 0 {
		r.Failf("invalid escape mask 0x%x", mask)
		return es
	}
	es.known = mask&(1<<0) != 0
	if mask&(1<<1) != 0 {
		es.noEscapeParamMask = r.ReadUvarint()
	}
	if mask&(1<<2) != 0 {
		es.readOnlyParamMask = r.ReadUvarint()
	}
	if mask&(1<<3) != 0 {
		es.retAliasParamMask = r.ReadUvarint()
	}
	if mask&(1<<4) != 0 {
		es.envFieldNoEscapeMask = r.ReadUvarint()
	}
	if mask&(1<<5) != 0 {
		es.retSlotParamMasks = r.ReadUvarintSlice()
	}
	if mask&(1<<6) != 0 {
		es.contentEscapeParamMask = r.ReadUvarint()
	}
	return es
}
