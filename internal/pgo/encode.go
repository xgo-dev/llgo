package pgo

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
)

// SyntheticFrame describes one stack frame in a synthetic pprof sample.
type SyntheticFrame struct {
	FuncName string
	Line     int64
}

// SyntheticSample describes one CPU sample whose Frames are ordered leaf-first
// (matching profile.proto's Sample.location_id ordering: Frames[0] is the leaf
// callee, Frames[1] is its caller, and so on).
type SyntheticSample struct {
	// Frames are ordered leaf-first (Frames[0] = leaf, Frames[len-1] = root).
	Frames []SyntheticFrame
	// Value is the sample weight (CPU nanoseconds or sample count).
	Value int64
}

// SyntheticSpec configures synthetic pprof protobuf generation for tests.
type SyntheticSpec struct {
	SampleType string // Defaults to "cpu"
	SampleUnit string // Defaults to "nanoseconds"
	Samples    []SyntheticSample
	Gzip       bool
}

// EncodeSynthetic encodes spec as a valid profile.proto binary (optionally
// gzipped when spec.Gzip is true).
func EncodeSynthetic(spec SyntheticSpec) ([]byte, error) {
	stType := spec.SampleType
	if stType == "" {
		stType = "cpu"
	}
	stUnit := spec.SampleUnit
	if stUnit == "" {
		stUnit = "nanoseconds"
	}

	strIdx := map[string]int64{"": 0}
	stringsList := []string{""}
	intern := func(s string) int64 {
		if idx, ok := strIdx[s]; ok {
			return idx
		}
		idx := int64(len(stringsList))
		stringsList = append(stringsList, s)
		strIdx[s] = idx
		return idx
	}

	type funcEntry struct {
		id      uint64
		nameIdx int64
	}
	funcIDByName := make(map[string]uint64)
	var funcs []funcEntry
	internFunc := func(name string) uint64 {
		if id, ok := funcIDByName[name]; ok {
			return id
		}
		id := uint64(len(funcs) + 1)
		funcIDByName[name] = id
		funcs = append(funcs, funcEntry{id: id, nameIdx: intern(name)})
		return id
	}

	type locKey struct {
		funcID uint64
		line   int64
	}
	type locEntry struct {
		id     uint64
		funcID uint64
		line   int64
	}
	locIDByKey := make(map[locKey]uint64)
	var locs []locEntry
	internLoc := func(name string, line int64) uint64 {
		fid := internFunc(name)
		k := locKey{funcID: fid, line: line}
		if id, ok := locIDByKey[k]; ok {
			return id
		}
		id := uint64(len(locs) + 1)
		locIDByKey[k] = id
		locs = append(locs, locEntry{id: id, funcID: fid, line: line})
		return id
	}

	type encSample struct {
		locIDs []uint64
		value  int64
	}
	encSamples := make([]encSample, 0, len(spec.Samples))
	for _, s := range spec.Samples {
		ids := make([]uint64, len(s.Frames))
		for i, fr := range s.Frames {
			ids[i] = internLoc(fr.FuncName, fr.Line)
		}
		encSamples = append(encSamples, encSample{locIDs: ids, value: s.Value})
	}

	stTypeIdx := intern(stType)
	stUnitIdx := intern(stUnit)

	var out []byte
	var sub []byte

	// Field 1: SampleType
	sub = sub[:0]
	sub = appendProtoVarint(sub, 1, uint64(stTypeIdx))
	sub = appendProtoVarint(sub, 2, uint64(stUnitIdx))
	out = appendProtoBytes(out, 1, sub)

	// Field 2: Samples
	for _, s := range encSamples {
		sub = sub[:0]
		for _, lid := range s.locIDs {
			sub = appendProtoVarint(sub, 1, lid)
		}
		sub = appendProtoVarint(sub, 2, uint64(s.value))
		out = appendProtoBytes(out, 2, sub)
	}

	// Field 4: Locations
	for _, l := range locs {
		var ln []byte
		ln = appendProtoVarint(ln, 1, l.funcID)
		if l.line != 0 {
			ln = appendProtoVarint(ln, 2, uint64(l.line))
		}
		sub = sub[:0]
		sub = appendProtoVarint(sub, 1, l.id)
		sub = appendProtoBytes(sub, 4, ln)
		out = appendProtoBytes(out, 4, sub)
	}

	// Field 5: Functions
	for _, f := range funcs {
		sub = sub[:0]
		sub = appendProtoVarint(sub, 1, f.id)
		sub = appendProtoVarint(sub, 2, uint64(f.nameIdx))
		out = appendProtoBytes(out, 5, sub)
	}

	// Field 6: string_table
	for _, s := range stringsList {
		out = appendProtoBytes(out, 6, []byte(s))
	}

	if !spec.Gzip {
		return out, nil
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(out); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func appendProtoVarint(dst []byte, fieldNum uint64, v uint64) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|wireVarint)
	return binary.AppendUvarint(dst, v)
}

func appendProtoBytes(dst []byte, fieldNum uint64, b []byte) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|wireBytes)
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}
