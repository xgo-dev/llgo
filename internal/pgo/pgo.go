// Package pgo loads CPU profiles for profile-guided inlining decisions.
package pgo

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"strings"

	"github.com/google/pprof/profile"
)

// Profile is a symbol-level view of a pprof CPU profile.
type Profile struct {
	flat      map[string]int64
	total     int64
	threshold int64
	digest    string
}

// Limit both the input and inflated protobuf before parsing into memory.
const maxProfileBytes = 256 << 20

// Load reads a raw or gzip-compressed pprof CPU profile.
func Load(path string) (*Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := readProfile(f, maxProfileBytes)
	if err != nil {
		return nil, fmt.Errorf("read PGO profile %s: %w", path, err)
	}
	return p, nil
}

func readProfile(r io.Reader, limit int64) (*Profile, error) {
	read := func(r io.Reader) ([]byte, error) {
		data, err := io.ReadAll(io.LimitReader(r, limit+1))
		if int64(len(data)) > limit {
			return nil, fmt.Errorf("PGO profile exceeds %d bytes", limit)
		}
		return data, err
	}
	data, err := read(r)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer z.Close()
		data, err = read(z)
		if err != nil {
			return nil, err
		}
	}
	p, err := parse(data)
	if err != nil {
		return nil, err
	}
	p.digest = hex.EncodeToString(digest[:])
	return p, nil
}

// Hot reports whether the function accounts for at least 1% of the profile.
func (p *Profile) Hot(name string) bool {
	return p != nil && p.threshold > 0 && p.Weight(name) >= p.threshold
}

// Weight returns the flat sample weight for the package-qualified symbol name.
func (p *Profile) Weight(name string) int64 {
	if p == nil {
		return 0
	}
	return p.flat[normalize(name)]
}

// Total returns the CPU weight including samples without a symbolized leaf.
func (p *Profile) Total() int64 { return p.total }

// Digest returns a content hash of the source profile.
func (p *Profile) Digest() string { return p.digest }

func parse(data []byte) (*Profile, error) {
	// Go accepts both an empty file and a profile with no samples as a no-op.
	if len(data) == 0 {
		return &Profile{}, nil
	}
	source, err := profile.ParseUncompressed(data)
	if err != nil {
		return nil, err
	}
	if err := source.CheckValid(); err != nil {
		return nil, err
	}
	if len(source.Sample) == 0 {
		return &Profile{}, nil
	}
	index := cpuSampleIndex(source.SampleType)
	if index < 0 {
		return nil, fmt.Errorf("missing cpu/nanoseconds or samples/count sample type")
	}

	p := &Profile{flat: make(map[string]int64)}
	for _, sample := range source.Sample {
		weight := sample.Value[index]
		if weight < 0 || weight > math.MaxInt64-p.total {
			return nil, fmt.Errorf("invalid CPU sample weight %d", weight)
		}
		p.total += weight
		if len(sample.Location) == 0 || len(sample.Location[0].Line) == 0 {
			continue
		}
		// Both locations and their inlined frames are ordered leaf first.
		if name := normalize(sample.Location[0].Line[0].Function.Name); name != "" {
			p.flat[name] += weight
		}
	}
	p.threshold = p.total / 100
	if p.total%100 != 0 {
		p.threshold++
	}
	return p, nil
}

func cpuSampleIndex(types []*profile.ValueType) int {
	// As in cmd/internal/pgo.FromPProf, use the first CPU weight in the
	// declared sample types. CPU time and sample counts are both supported.
	for i, sample := range types {
		if (sample.Type == "cpu" && sample.Unit == "nanoseconds") ||
			(sample.Type == "samples" && sample.Unit == "count") {
			return i
		}
	}
	return -1
}

// normalize keeps the package and receiver identity in pprof symbols. The Go
// linker percent-escapes some package paths, whereas LLGo uses the source path.
func normalize(name string) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), " (inline)")
	if strings.Contains(name, "%") {
		if raw, err := url.PathUnescape(name); err == nil {
			return raw
		}
	}
	return name
}
