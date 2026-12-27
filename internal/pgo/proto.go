// Package pgo parses Go CPU pprof protobuf profiles and computes normalized
// call-graph edge weights and per-function sample fractions for profile-guided
// optimization.
package pgo

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5
)

type rawValueType struct {
	typeIdx int64
	unitIdx int64
}

type rawLine struct {
	functionID uint64
	line       int64
}

type rawLocation struct {
	id    uint64
	lines []rawLine
}

type rawFunction struct {
	id         uint64
	nameIdx    int64
	sysNameIdx int64
	fileIdx    int64
	startLine  int64
}

type rawSample struct {
	locationIDs []uint64
	values      []int64
}

type rawProfile struct {
	sampleTypes []rawValueType
	samples     []rawSample
	locations   []rawLocation
	functions   []rawFunction
	stringTable []string
}

type protoReader struct {
	data []byte
	pos  int
}

func (r *protoReader) eof() bool { return r.pos >= len(r.data) }

func (r *protoReader) readVarint() (uint64, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	v, n := binary.Uvarint(r.data[r.pos:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("pgo: varint overflow")
	}
	r.pos += n
	return v, nil
}

func (r *protoReader) readTag() (fieldNum uint64, wireType uint64, err error) {
	tag, err := r.readVarint()
	if err != nil {
		return 0, 0, err
	}
	fieldNum = tag >> 3
	wireType = tag & 7
	if fieldNum == 0 {
		return 0, 0, errors.New("pgo: invalid protobuf field number 0")
	}
	return fieldNum, wireType, nil
}

func (r *protoReader) readBytes() ([]byte, error) {
	n, err := r.readVarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.data)-r.pos) {
		return nil, io.ErrUnexpectedEOF
	}
	b := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return b, nil
}

func (r *protoReader) skipField(wireType uint64) error {
	switch wireType {
	case wireVarint:
		_, err := r.readVarint()
		return err
	case wireFixed64:
		if len(r.data)-r.pos < 8 {
			return io.ErrUnexpectedEOF
		}
		r.pos += 8
		return nil
	case wireBytes:
		_, err := r.readBytes()
		return err
	case wireFixed32:
		if len(r.data)-r.pos < 4 {
			return io.ErrUnexpectedEOF
		}
		r.pos += 4
		return nil
	default:
		return fmt.Errorf("pgo: unsupported protobuf wire type %d", wireType)
	}
}

func maybeGunzip(data []byte) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("pgo: gunzip header: %w", err)
		}
		defer gz.Close()
		out, err := io.ReadAll(gz)
		if err != nil {
			return nil, fmt.Errorf("pgo: gunzip body: %w", err)
		}
		return out, nil
	}
	return data, nil
}

func decodeRawProfile(data []byte) (*rawProfile, error) {
	raw, err := maybeGunzip(data)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("pgo: empty profile")
	}
	r := &protoReader{data: raw}
	p := &rawProfile{}
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return nil, fmt.Errorf("pgo: decode profile tag: %w", err)
		}
		switch fieldNum {
		case 1: // repeated ValueType sample_type
			if wireType != wireBytes {
				return nil, fmt.Errorf("pgo: sample_type wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return nil, err
			}
			vt, err := decodeValueType(b)
			if err != nil {
				return nil, err
			}
			p.sampleTypes = append(p.sampleTypes, vt)
		case 2: // repeated Sample sample
			if wireType != wireBytes {
				return nil, fmt.Errorf("pgo: sample wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return nil, err
			}
			s, err := decodeSample(b)
			if err != nil {
				return nil, err
			}
			p.samples = append(p.samples, s)
		case 4: // repeated Location location
			if wireType != wireBytes {
				return nil, fmt.Errorf("pgo: location wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return nil, err
			}
			loc, err := decodeLocation(b)
			if err != nil {
				return nil, err
			}
			p.locations = append(p.locations, loc)
		case 5: // repeated Function function
			if wireType != wireBytes {
				return nil, fmt.Errorf("pgo: function wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return nil, err
			}
			fn, err := decodeFunction(b)
			if err != nil {
				return nil, err
			}
			p.functions = append(p.functions, fn)
		case 6: // repeated string string_table
			if wireType != wireBytes {
				return nil, fmt.Errorf("pgo: string_table wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return nil, err
			}
			p.stringTable = append(p.stringTable, string(b))
		default:
			if err := r.skipField(wireType); err != nil {
				return nil, fmt.Errorf("pgo: skip profile field %d: %w", fieldNum, err)
			}
		}
	}
	if len(p.stringTable) == 0 || p.stringTable[0] != "" {
		return nil, errors.New("pgo: malformed profile string_table (entry 0 must be empty string)")
	}
	return p, nil
}

func decodeValueType(data []byte) (rawValueType, error) {
	r := &protoReader{data: data}
	var vt rawValueType
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return vt, err
		}
		switch fieldNum {
		case 1:
			if wireType != wireVarint {
				return vt, fmt.Errorf("pgo: ValueType.type wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return vt, err
			}
			vt.typeIdx = int64(v)
		case 2:
			if wireType != wireVarint {
				return vt, fmt.Errorf("pgo: ValueType.unit wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return vt, err
			}
			vt.unitIdx = int64(v)
		default:
			if err := r.skipField(wireType); err != nil {
				return vt, err
			}
		}
	}
	return vt, nil
}

func decodeSample(data []byte) (rawSample, error) {
	r := &protoReader{data: data}
	var s rawSample
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return s, err
		}
		switch fieldNum {
		case 1: // repeated uint64 location_id (packed or unpacked)
			switch wireType {
			case wireVarint:
				v, err := r.readVarint()
				if err != nil {
					return s, err
				}
				s.locationIDs = append(s.locationIDs, v)
			case wireBytes:
				b, err := r.readBytes()
				if err != nil {
					return s, err
				}
				pr := &protoReader{data: b}
				for !pr.eof() {
					v, err := pr.readVarint()
					if err != nil {
						return s, err
					}
					s.locationIDs = append(s.locationIDs, v)
				}
			default:
				return s, fmt.Errorf("pgo: Sample.location_id wire type %d", wireType)
			}
		case 2: // repeated int64 value (packed or unpacked)
			switch wireType {
			case wireVarint:
				v, err := r.readVarint()
				if err != nil {
					return s, err
				}
				s.values = append(s.values, int64(v))
			case wireBytes:
				b, err := r.readBytes()
				if err != nil {
					return s, err
				}
				pr := &protoReader{data: b}
				for !pr.eof() {
					v, err := pr.readVarint()
					if err != nil {
						return s, err
					}
					s.values = append(s.values, int64(v))
				}
			default:
				return s, fmt.Errorf("pgo: Sample.value wire type %d", wireType)
			}
		default:
			if err := r.skipField(wireType); err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

func decodeLocation(data []byte) (rawLocation, error) {
	r := &protoReader{data: data}
	var loc rawLocation
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return loc, err
		}
		switch fieldNum {
		case 1:
			if wireType != wireVarint {
				return loc, fmt.Errorf("pgo: Location.id wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return loc, err
			}
			loc.id = v
		case 4:
			if wireType != wireBytes {
				return loc, fmt.Errorf("pgo: Location.line wire type %d", wireType)
			}
			b, err := r.readBytes()
			if err != nil {
				return loc, err
			}
			ln, err := decodeLine(b)
			if err != nil {
				return loc, err
			}
			loc.lines = append(loc.lines, ln)
		default:
			if err := r.skipField(wireType); err != nil {
				return loc, err
			}
		}
	}
	return loc, nil
}

func decodeLine(data []byte) (rawLine, error) {
	r := &protoReader{data: data}
	var ln rawLine
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return ln, err
		}
		switch fieldNum {
		case 1:
			if wireType != wireVarint {
				return ln, fmt.Errorf("pgo: Line.function_id wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return ln, err
			}
			ln.functionID = v
		case 2:
			if wireType != wireVarint {
				return ln, fmt.Errorf("pgo: Line.line wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return ln, err
			}
			ln.line = int64(v)
		default:
			if err := r.skipField(wireType); err != nil {
				return ln, err
			}
		}
	}
	return ln, nil
}

func decodeFunction(data []byte) (rawFunction, error) {
	r := &protoReader{data: data}
	var fn rawFunction
	for !r.eof() {
		fieldNum, wireType, err := r.readTag()
		if err != nil {
			return fn, err
		}
		switch fieldNum {
		case 1:
			if wireType != wireVarint {
				return fn, fmt.Errorf("pgo: Function.id wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return fn, err
			}
			fn.id = v
		case 2:
			if wireType != wireVarint {
				return fn, fmt.Errorf("pgo: Function.name wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return fn, err
			}
			fn.nameIdx = int64(v)
		case 3:
			if wireType != wireVarint {
				return fn, fmt.Errorf("pgo: Function.system_name wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return fn, err
			}
			fn.sysNameIdx = int64(v)
		case 4:
			if wireType != wireVarint {
				return fn, fmt.Errorf("pgo: Function.filename wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return fn, err
			}
			fn.fileIdx = int64(v)
		case 5:
			if wireType != wireVarint {
				return fn, fmt.Errorf("pgo: Function.start_line wire type %d", wireType)
			}
			v, err := r.readVarint()
			if err != nil {
				return fn, err
			}
			fn.startLine = int64(v)
		default:
			if err := r.skipField(wireType); err != nil {
				return fn, err
			}
		}
	}
	return fn, nil
}

func stringAt(table []string, idx int64) (string, error) {
	if idx < 0 || idx >= int64(len(table)) {
		return "", fmt.Errorf("pgo: string_table index %d out of range [0,%d)", idx, len(table))
	}
	return table[idx], nil
}
