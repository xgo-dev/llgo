package semantics

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"testing"
)

type jsonFlatMsg struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type jsonMeta struct {
	Note string `json:"note,omitempty"`
	Rev  uint32 `json:"rev"`
}

type jsonRichItem struct {
	ID    int64    `json:"id"`
	Name  string   `json:"name"`
	Score float64  `json:"score"`
	Tags  []string `json:"tags"`
	OK    bool     `json:"ok"`
	Meta  jsonMeta `json:"meta"`
}

func TestJSONMarshalUnmarshalRoundTrip(t *testing.T) {
	// 1. Flat struct round-trip via encoding/json.
	b, err := json.Marshal(jsonFlatMsg{Name: "llgo", Count: 7})
	if err != nil {
		t.Fatalf("json.Marshal(flat): %v", err)
	}
	if string(b) != `{"name":"llgo","count":7}` {
		t.Fatalf("flat json = %s", string(b))
	}
	var flatOut jsonFlatMsg
	if err := json.Unmarshal(b, &flatOut); err != nil {
		t.Fatalf("json.Unmarshal(flat): %v", err)
	}
	if flatOut.Name != "llgo" || flatOut.Count != 7 {
		t.Fatalf("flat round-trip = %+v", flatOut)
	}

	// 2. Rich struct with HTML escaping, floats, slices, nested struct, and omitempty.
	in := jsonRichItem{
		ID:    42,
		Name:  `a<b>&"c"`,
		Score: 98.75,
		Tags:  []string{"compiler", "goir", "coro", "gc"},
		OK:    true,
		Meta:  jsonMeta{Rev: 3},
	}
	rb, err := json.Marshal(&in)
	if err != nil {
		t.Fatalf("json.Marshal(rich): %v", err)
	}
	const wantRich = `{"id":42,"name":"a\u003cb\u003e\u0026\"c\"","score":98.75,"tags":["compiler","goir","coro","gc"],"ok":true,"meta":{"rev":3}}`
	if string(rb) != wantRich {
		t.Fatalf("rich json mismatch:\ngot : %s\nwant: %s", string(rb), wantRich)
	}
	var richOut jsonRichItem
	if err := json.Unmarshal(rb, &richOut); err != nil {
		t.Fatalf("json.Unmarshal(rich): %v", err)
	}
	if richOut.ID != 42 || richOut.Name != in.Name || richOut.Score != 98.75 ||
		len(richOut.Tags) != 4 || richOut.Tags[3] != "gc" || !richOut.OK ||
		richOut.Meta.Rev != 3 || richOut.Meta.Note != "" {
		t.Fatalf("rich round-trip = %+v", richOut)
	}
}

func TestJSONv2AndJSONTextRoundTrip(t *testing.T) {
	in := jsonRichItem{
		ID:    99,
		Name:  `a<b>&"c"`,
		Score: 12.5,
		Tags:  []string{"v2", "jsontext"},
		OK:    true,
		Meta:  jsonMeta{Rev: 5},
	}

	raw, err := jsonv2.Marshal(in)
	if err != nil {
		t.Fatalf("jsonv2.Marshal: %v", err)
	}
	var out jsonRichItem
	if err := jsonv2.Unmarshal(raw, &out); err != nil {
		t.Fatalf("jsonv2.Unmarshal: %v", err)
	}
	if out.ID != in.ID || out.Name != in.Name || out.Score != in.Score ||
		len(out.Tags) != 2 || out.Tags[0] != "v2" || out.Tags[1] != "jsontext" ||
		!out.OK || out.Meta.Rev != 5 || out.Meta.Note != "" {
		t.Fatalf("jsonv2 round-trip mismatch: got %+v", out)
	}

	// Exercise jsontext.Encoder / jsontext.Decoder / jsontext.Value.Compact directly.
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	for _, tok := range []jsontext.Token{
		jsontext.BeginObject,
		jsontext.String("k"),
		jsontext.Int(123),
		jsontext.String("ok"),
		jsontext.Bool(true),
		jsontext.EndObject,
	} {
		if err := enc.WriteToken(tok); err != nil {
			t.Fatalf("jsontext WriteToken: %v", err)
		}
	}
	val := jsontext.Value(buf.Bytes())
	if err := val.Compact(); err != nil {
		t.Fatalf("jsontext Compact: %v", err)
	}
	if string(val) != `{"k":123,"ok":true}` {
		t.Fatalf("jsontext compact = %q, want {\"k\":123,\"ok\":true}", string(val))
	}

	dec := jsontext.NewDecoder(bytes.NewReader(val))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		t.Fatalf("jsontext ReadToken(0) = (%v, %v)", tok, err)
	}
	if tok, err := dec.ReadToken(); err != nil || tok.String() != "k" {
		t.Fatalf("jsontext ReadToken(1) = (%v, %v)", tok, err)
	}
	if tok, err := dec.ReadToken(); err != nil {
		t.Fatalf("jsontext ReadToken(2): %v", err)
	} else if v, ierr := tok.Int(); ierr != nil || v != 123 {
		t.Fatalf("jsontext ReadToken(2).Int() = (%d, %v), want (123, nil)", v, ierr)
	}
}
