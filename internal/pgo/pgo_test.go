package pgo

import (
	"bytes"
	"compress/gzip"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/pprof/profile"
)

func TestLoadHotFunctions(t *testing.T) {
	const hot = "example.com/lib.v2.(*Buffer).WriteByte"
	const cold = "example.com/lib.v2.(*Writer).WriteByte"
	const caller = "example.com/lib.v2.Run"
	functions := []*profile.Function{
		{ID: 1, Name: "example.com/lib%2ev2.(*Buffer).WriteByte (inline)"},
		{ID: 2, Name: cold},
		{ID: 3, Name: caller},
	}
	locations := []*profile.Location{
		{ID: 1, Line: []profile.Line{{Function: functions[0]}, {Function: functions[2]}}},
		{ID: 2, Line: []profile.Line{{Function: functions[1]}}},
		{ID: 3, Line: []profile.Line{{Function: functions[2]}}},
		{ID: 4}, // Unsymbolized leaf still contributes to the CPU total.
	}
	source := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "cpu", Unit: "nanoseconds"}, {Type: "samples", Unit: "count"}},
		Sample: []*profile.Sample{
			{Location: []*profile.Location{locations[0], locations[2]}, Value: []int64{100, 1}},
			{Location: []*profile.Location{locations[1]}, Value: []int64{99, 10000}},
			{Location: []*profile.Location{locations[3]}, Value: []int64{9801, 1}},
		},
		Function: functions,
		Location: locations,
	}
	for _, format := range []string{"gzip", "raw"} {
		t.Run(format, func(t *testing.T) {
			p, err := Load(writeProfile(t, source, format == "gzip"))
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Total(); got != 10000 {
				t.Fatalf("CPU total = %d, want 10000", got)
			}
			if got := p.Weight(hot); got != 100 || !p.Hot(hot) {
				t.Errorf("%s weight = %d, hot = %v", hot, got, p.Hot(hot))
			}
			if got := p.Weight(cold); got != 99 || p.Hot(cold) {
				t.Errorf("%s weight = %d, hot = %v", cold, got, p.Hot(cold))
			}
			for _, name := range []string{caller, "example.com/lib.v2.WriteByte", "example.com/lib.v2.Buffer.WriteByte"} {
				if p.Hot(name) || p.Weight(name) != 0 {
					t.Errorf("profile leaf weight unexpectedly assigned to %s", name)
				}
			}
			if p.Digest() == "" {
				t.Fatal("empty profile digest")
			}
		})
	}
}

func TestLoadCPUProfileSampleWeights(t *testing.T) {
	fn := &profile.Function{ID: 1, Name: "example.com/lib.F"}
	loc := &profile.Location{ID: 1, Line: []profile.Line{{Function: fn}}}
	for _, test := range []struct {
		name       string
		sampleType *profile.ValueType
		weights    []int64
		wantErr    bool
	}{
		{"count and fractional threshold", &profile.ValueType{Type: "samples", Unit: "count"}, []int64{1, 100}, false},
		{"heap profile", &profile.ValueType{Type: "alloc_space", Unit: "bytes"}, []int64{100}, true},
		{"negative weight", &profile.ValueType{Type: "cpu", Unit: "nanoseconds"}, []int64{-100}, true},
		{"overflowing total", &profile.ValueType{Type: "cpu", Unit: "nanoseconds"}, []int64{math.MaxInt64, 1}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := &profile.Profile{
				SampleType: []*profile.ValueType{test.sampleType},
				Function:   []*profile.Function{fn},
				Location:   []*profile.Location{loc},
			}
			for i, weight := range test.weights {
				sample := &profile.Sample{Value: []int64{weight}}
				if i == 0 {
					sample.Location = []*profile.Location{loc}
				}
				source.Sample = append(source.Sample, sample)
			}
			p, err := Load(writeProfile(t, source, false))
			if test.wantErr {
				if err == nil {
					t.Fatal("Load accepted an invalid CPU profile")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Total() != 101 || p.Weight(fn.Name) != 1 || p.Hot(fn.Name) {
				t.Fatalf("total = %d, weight = %d, hot = %v", p.Total(), p.Weight(fn.Name), p.Hot(fn.Name))
			}
		})
	}
}

func writeProfile(t *testing.T, source *profile.Profile, gzip bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cpu.pgo")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	write := source.WriteUncompressed
	if gzip {
		write = source.Write
	}
	writeErr := write(f)
	closeErr := f.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	return path
}

func TestFirstCPUSampleType(t *testing.T) {
	p := &profile.Profile{
		SampleType: []*profile.ValueType{
			{Type: "alloc_space", Unit: "bytes"},
			{Type: "samples", Unit: "count"},
			{Type: "cpu", Unit: "nanoseconds"},
		},
		Sample: []*profile.Sample{{Value: []int64{50, 3, 1000}}},
	}
	got, err := Load(writeProfile(t, p, false))
	if err != nil || got.Total() != 3 {
		t.Fatalf("first CPU sample type: profile=%v err=%v", got, err)
	}
}

func TestEmptyProfile(t *testing.T) {
	if (*Profile)(nil).Weight("pkg.F") != 0 || (*Profile)(nil).Hot("pkg.F") {
		t.Fatal("disabled PGO must not report hot functions")
	}
	for _, path := range []string{
		writeRawProfile(t, nil), writeProfile(t, &profile.Profile{}, true),
	} {
		got, err := Load(path)
		if err != nil || got.Total() != 0 || got.Hot("not-sampled") {
			t.Fatalf("empty profile: got=%v err=%v", got, err)
		}
	}
}

func TestReadProfileErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.pgo")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing profile: %v", err)
	}
	bad := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "cpu", Unit: "nanoseconds"}},
		Sample:     []*profile.Sample{{Value: []int64{1, 2}}},
	}
	if _, err := Load(writeProfile(t, bad, false)); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("inconsistent sample: %v", err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"large raw", make([]byte, 65), "exceeds 64 bytes"},
		{"large inflated", gz.Bytes(), "exceeds 64 bytes"},
		{"bad gzip header", []byte{0x1f, 0x8b, 0}, ""},
		{"malformed protobuf", []byte{0xff}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readProfile(bytes.NewReader(tc.data), 64)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func writeRawProfile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
