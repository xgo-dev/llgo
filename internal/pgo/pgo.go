// Package pgo loads CPU profiles for profile-guided inlining decisions.
package pgo

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Profile is a minimal, symbol-level view of a pprof CPU profile.
type Profile struct {
	flat      map[string]int64
	total     int64
	threshold int64
	digest    string
}

// Load reads a pprof CPU profile and builds a function-level hotness map.
func Load(path string) (*Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		data, err = io.ReadAll(zr)
		zr.Close()
		if err != nil {
			return nil, err
		}
	}
	p, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse pgo profile %s: %w", path, err)
	}
	p.digest = hex.EncodeToString(digest[:])
	return p, nil
}

// Hot reports whether name exceeds the profile's hotness threshold.
func (p *Profile) Hot(name string) bool {
	if p == nil || name == "" {
		return false
	}
	return p.flat[normalize(name)] >= p.threshold
}

// Weight returns the accumulated sample weight for name.
func (p *Profile) Weight(name string) int64 {
	if p == nil {
		return 0
	}
	return p.flat[normalize(name)]
}

// Total returns the total sample weight.
func (p *Profile) Total() int64 { return p.total }

// Digest returns a content hash of the source profile.
func (p *Profile) Digest() string { return p.digest }

// Top returns the hottest normalized names, for diagnostics.
func (p *Profile) Top(n int) []string {
	type entry struct {
		name string
		w    int64
	}
	all := make([]entry, 0, len(p.flat))
	for name, w := range p.flat {
		all = append(all, entry{name, w})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].w != all[j].w {
			return all[i].w > all[j].w
		}
		return all[i].name < all[j].name
	})
	if n > len(all) {
		n = len(all)
	}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("%s %d", all[i].name, all[i].w)
	}
	return out
}

func parse(data []byte) (*Profile, error) {
	var stringsTab []string
	funcs := make(map[uint64]uint64) // function id -> string index
	locs := make(map[uint64]uint64)  // location id -> function id
	type sample struct {
		locs []uint64
		vals []int64
	}
	var samples []sample

	r := wireReader{b: data}
	for r.i < len(data) {
		field, wire, err := r.field()
		if err != nil {
			return nil, err
		}
		switch field {
		case 2: // sample
			b, err := r.bytes()
			if err != nil {
				return nil, err
			}
			s, err := parseSample(b)
			if err != nil {
				return nil, err
			}
			samples = append(samples, s)
		case 4: // location
			b, err := r.bytes()
			if err != nil {
				return nil, err
			}
			id, fn, err := parseLocation(b)
			if err != nil {
				return nil, err
			}
			if id != 0 && fn != 0 {
				locs[id] = fn
			}
		case 5: // function
			b, err := r.bytes()
			if err != nil {
				return nil, err
			}
			id, name, err := parseFunction(b)
			if err != nil {
				return nil, err
			}
			if id != 0 && name != 0 {
				funcs[id] = name
			}
		case 6: // string table
			b, err := r.bytes()
			if err != nil {
				return nil, err
			}
			stringsTab = append(stringsTab, string(b))
		default:
			if err := r.skip(wire); err != nil {
				return nil, err
			}
		}
	}

	p := &Profile{flat: make(map[string]int64)}
	for _, s := range samples {
		if len(s.locs) == 0 || len(s.vals) == 0 {
			continue
		}
		// The CPU profile stores samples first and cpu nanoseconds last.
		w := s.vals[len(s.vals)-1]
		if w < 0 {
			w = -w
		}
		fnID := locs[s.locs[0]]
		idx, ok := funcs[fnID]
		if !ok || idx >= uint64(len(stringsTab)) {
			continue
		}
		name := normalize(stringsTab[idx])
		if name == "" {
			continue
		}
		p.flat[name] += w
		p.total += w
	}
	// 1% of total samples: enough to pick hot leaf helpers without
	// force-inlining the whole profile.
	p.threshold = p.total / 100
	if p.threshold < 1 {
		p.threshold = 1
	}
	return p, nil
}

func parseSample(b []byte) (struct {
	locs []uint64
	vals []int64
}, error) {
	var s struct {
		locs []uint64
		vals []int64
	}
	r := wireReader{b: b}
	for r.i < len(b) {
		field, wire, err := r.field()
		if err != nil {
			return s, err
		}
		if field != 1 && field != 2 {
			if err := r.skip(wire); err != nil {
				return s, err
			}
			continue
		}
		var raw []byte
		if wire == 2 {
			raw, err = r.bytes()
			if err != nil {
				return s, err
			}
		} else {
			v, err := r.varint()
			if err != nil {
				return s, err
			}
			raw = appendVarint(nil, v)
		}
		pr := wireReader{b: raw}
		for pr.i < len(raw) {
			v, err := pr.varint()
			if err != nil {
				return s, err
			}
			if field == 1 {
				s.locs = append(s.locs, v)
			} else {
				s.vals = append(s.vals, int64(v))
			}
		}
	}
	return s, nil
}

func parseLocation(b []byte) (id, fn uint64, err error) {
	r := wireReader{b: b}
	for r.i < len(b) {
		field, wire, err := r.field()
		if err != nil {
			return 0, 0, err
		}
		switch field {
		case 1:
			id, err = r.varint()
			if err != nil {
				return 0, 0, err
			}
		case 4:
			line, err := r.bytes()
			if err != nil {
				return 0, 0, err
			}
			if fn == 0 {
				fn, err = parseLineFunc(line)
				if err != nil {
					return 0, 0, err
				}
			}
		default:
			if err := r.skip(wire); err != nil {
				return 0, 0, err
			}
		}
	}
	return id, fn, nil
}

func parseLineFunc(b []byte) (uint64, error) {
	r := wireReader{b: b}
	for r.i < len(b) {
		field, wire, err := r.field()
		if err != nil {
			return 0, err
		}
		if field == 1 {
			return r.varint()
		}
		if err := r.skip(wire); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

func parseFunction(b []byte) (id, name uint64, err error) {
	r := wireReader{b: b}
	for r.i < len(b) {
		field, wire, err := r.field()
		if err != nil {
			return 0, 0, err
		}
		switch field {
		case 1:
			id, err = r.varint()
			if err != nil {
				return 0, 0, err
			}
		case 2:
			name, err = r.varint()
			if err != nil {
				return 0, 0, err
			}
		default:
			if err := r.skip(wire); err != nil {
				return 0, 0, err
			}
		}
	}
	return id, name, nil
}

// normalize reduces pprof and go/ssa names to "<package-base>.<function>".
func normalize(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, " (inline)")
	if name == "" || strings.ContainsAny(name, "[]$") {
		return ""
	}
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 || dot+1 == len(name) {
		return ""
	}
	fn := name[dot+1:]
	prefix := name[:dot]
	if i := strings.Index(prefix, ".("); i >= 0 {
		prefix = prefix[:i]
	}
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		prefix = prefix[i+1:]
	}
	prefix = strings.Trim(prefix, "()")
	if prefix == "" {
		return fn
	}
	return prefix + "." + fn
}

type wireReader struct {
	b []byte
	i int
}

func (r *wireReader) varint() (uint64, error) {
	var v uint64
	for shift := uint(0); shift < 64; shift += 7 {
		if r.i >= len(r.b) {
			return 0, fmt.Errorf("truncated varint")
		}
		c := r.b[r.i]
		r.i++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, nil
		}
	}
	return 0, fmt.Errorf("varint overflow")
}

func (r *wireReader) field() (field, wire int, err error) {
	v, err := r.varint()
	if err != nil {
		return 0, 0, err
	}
	return int(v >> 3), int(v & 7), nil
}

func (r *wireReader) bytes() ([]byte, error) {
	n, err := r.varint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.b)-r.i) {
		return nil, fmt.Errorf("truncated length-delimited field")
	}
	out := r.b[r.i : r.i+int(n)]
	r.i += int(n)
	return out, nil
}

func (r *wireReader) skip(wire int) error {
	switch wire {
	case 0:
		_, err := r.varint()
		return err
	case 1:
		if len(r.b)-r.i < 8 {
			return fmt.Errorf("truncated fixed64")
		}
		r.i += 8
		return nil
	case 2:
		_, err := r.bytes()
		return err
	case 5:
		if len(r.b)-r.i < 4 {
			return fmt.Errorf("truncated fixed32")
		}
		r.i += 4
		return nil
	default:
		return fmt.Errorf("unsupported wire type %d", wire)
	}
}

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}
