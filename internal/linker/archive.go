package linker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	arMagic             = "!<arch>\n"
	arHeaderSize        = 60
	arMaxMemberNameSize = 1 << 20  // 1 MiB safety cap for BSD #1/<len> names
	arMaxStringTabSize  = 64 << 20 // 64 MiB safety cap for GNU // table
)

// InspectArchiveMembers parses a standard Unix `ar` archive ("!<arch>\n") in
// pure Go and returns its member object names in archive order. It supports
// short POSIX/GNU names, BSD extended names ("#1/<len>"), and GNU long names
// ("/<offset>" referencing the "//" string table), while skipping symbol table
// pseudo-members ("/", "/SYM64/", "__.SYMDEF*"). Truncated or malformed
// archives return an error. Seekable files skip member payloads via Seek
// without reading object bodies through userspace.
func InspectArchiveMembers(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("linker: open archive %s: %w", path, err)
	}
	defer f.Close()

	var fileSize int64 = -1
	if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
		fileSize = fi.Size()
	}
	members, err := parseArchiveMembers(f, fileSize)
	if err != nil {
		return nil, fmt.Errorf("linker: inspect archive %s: %w", path, err)
	}
	return members, nil
}

func parseArchiveMembers(r io.Reader, fileSize int64) ([]string, error) {
	rs, seekable := r.(io.ReadSeeker)
	if seekable && fileSize < 0 {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err == nil {
			end, err := rs.Seek(0, io.SeekEnd)
			if err == nil && end >= cur {
				if _, err := rs.Seek(cur, io.SeekStart); err == nil {
					fileSize = end - cur
				}
			}
		}
	}

	var magic [len(arMagic)]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("truncated archive magic: %w", err)
	}
	if string(magic[:]) != arMagic {
		return nil, fmt.Errorf("invalid archive magic %q", string(magic[:]))
	}

	knownSize := fileSize >= 0
	var totalSize uint64
	if knownSize {
		totalSize = uint64(fileSize)
	}
	offset := uint64(len(arMagic))

	var gnuNames []byte
	var members []string
	var hdr [arHeaderSize]byte

	for {
		if knownSize && offset == totalSize {
			return members, nil
		}
		n, err := io.ReadFull(r, hdr[:])
		if err == io.EOF && n == 0 {
			return members, nil
		}
		if err != nil {
			return nil, fmt.Errorf("truncated member header at offset %d: %w", offset, err)
		}
		offset += arHeaderSize

		if hdr[58] != '`' || hdr[59] != '\n' {
			return nil, fmt.Errorf("malformed member header trailer at offset %d", offset-arHeaderSize)
		}

		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		if sizeStr == "" {
			return nil, fmt.Errorf("empty member size at offset %d", offset-arHeaderSize)
		}
		memberSize, err := strconv.ParseUint(sizeStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid member size %q at offset %d: %w", sizeStr, offset-arHeaderSize, err)
		}
		if knownSize {
			var avail uint64
			if offset <= totalSize {
				avail = totalSize - offset
			}
			if memberSize > avail {
				return nil, fmt.Errorf("truncated member body at offset %d: need %d bytes, have %d", offset, memberSize, avail)
			}
		}

		rawName := string(hdr[0:16])
		trimmed := strings.TrimRight(rawName, " ")
		remaining := memberSize

		switch {
		case trimmed == "//":
			if memberSize > arMaxStringTabSize || memberSize > uint64(math.MaxInt) {
				return nil, fmt.Errorf("GNU long-name table too large (%d bytes) at offset %d", memberSize, offset)
			}
			gnuNames = make([]byte, int(memberSize))
			if _, err := io.ReadFull(r, gnuNames); err != nil {
				return nil, fmt.Errorf("truncated GNU long-name table at offset %d: %w", offset, err)
			}
			remaining = 0

		case trimmed == "/" || trimmed == "/SYM64/":
			// GNU/SVR4 symbol index table: skip body.

		case strings.HasPrefix(rawName, "#1/"):
			lenStr := strings.TrimSpace(rawName[3:])
			nameLen, err := strconv.ParseUint(lenStr, 10, 64)
			if err != nil || nameLen == 0 {
				return nil, fmt.Errorf("invalid BSD extended name length %q at offset %d", lenStr, offset-arHeaderSize)
			}
			if nameLen > memberSize {
				return nil, fmt.Errorf("BSD extended name length %d exceeds member size %d at offset %d", nameLen, memberSize, offset-arHeaderSize)
			}
			if nameLen > arMaxMemberNameSize || nameLen > uint64(math.MaxInt) {
				return nil, fmt.Errorf("BSD extended name length %d exceeds limit at offset %d", nameLen, offset-arHeaderSize)
			}
			nameBuf := make([]byte, int(nameLen))
			if _, err := io.ReadFull(r, nameBuf); err != nil {
				return nil, fmt.Errorf("truncated BSD extended name at offset %d: %w", offset, err)
			}
			remaining -= nameLen
			name := strings.TrimRight(string(nameBuf), "\x00")
			if name == "" {
				return nil, fmt.Errorf("empty BSD extended name at offset %d", offset-arHeaderSize)
			}
			if !isBSDSymdef(name) {
				members = append(members, name)
			}

		case strings.HasPrefix(trimmed, "/"):
			offStr := trimmed[1:]
			nameOff, err := strconv.ParseUint(offStr, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid GNU long-name offset %q at offset %d: %w", trimmed, offset-arHeaderSize, err)
			}
			name, err := lookupGNULongName(gnuNames, nameOff)
			if err != nil {
				return nil, fmt.Errorf("resolve GNU long name %q at offset %d: %w", trimmed, offset-arHeaderSize, err)
			}
			members = append(members, name)

		default:
			name := strings.TrimSuffix(trimmed, "/")
			if name == "" {
				return nil, fmt.Errorf("empty member name at offset %d", offset-arHeaderSize)
			}
			if !isBSDSymdef(name) {
				members = append(members, name)
			}
		}

		// Unix archives align every member header on a 2-byte boundary.
		if seekable && knownSize {
			var pad uint64
			if memberSize&1 == 1 && offset+memberSize < totalSize {
				pad = 1
			}
			if err := seekForward(rs, remaining+pad); err != nil {
				return nil, fmt.Errorf("seek past member payload at offset %d: %w", offset, err)
			}
			offset += memberSize + pad
			continue
		}

		if err := discardExact(r, remaining); err != nil {
			return nil, fmt.Errorf("truncated member payload at offset %d: %w", offset, err)
		}
		offset += memberSize

		if memberSize&1 == 1 {
			var pad [1]byte
			n, err := io.ReadFull(r, pad[:])
			if err != nil {
				if errors.Is(err, io.EOF) && n == 0 {
					return members, nil
				}
				return nil, fmt.Errorf("read alignment padding at offset %d: %w", offset, err)
			}
			offset++
		}
	}
}

func seekForward(rs io.ReadSeeker, n uint64) error {
	for n > 0 {
		step := int64(min(n, uint64(math.MaxInt64)))
		if _, err := rs.Seek(step, io.SeekCurrent); err != nil {
			return err
		}
		n -= uint64(step)
	}
	return nil
}

func lookupGNULongName(table []byte, off uint64) (string, error) {
	if len(table) == 0 {
		return "", errors.New("missing GNU long-name table (//)")
	}
	if off >= uint64(len(table)) {
		return "", fmt.Errorf("offset %d out of range (table size %d)", off, len(table))
	}
	rest := table[int(off):]
	end := len(rest)
	if idx := bytes.IndexByte(rest, '\n'); idx >= 0 && idx < end {
		end = idx
	}
	if idx := bytes.IndexByte(rest[:end], 0); idx >= 0 {
		end = idx
	}
	name := strings.TrimSuffix(string(rest[:end]), "\r")
	name = strings.TrimSuffix(name, "/")
	if name == "" {
		return "", fmt.Errorf("empty GNU long name at offset %d", off)
	}
	return name, nil
}

func isBSDSymdef(name string) bool {
	switch name {
	case "__.SYMDEF", "__.SYMDEF SORTED", "__.SYMDEF_64", "__.SYMDEF_64 SORTED":
		return true
	default:
		return false
	}
}

func discardExact(r io.Reader, n uint64) error {
	for n > 0 {
		chunk := int64(min(n, uint64(math.MaxInt64)))
		copied, err := io.CopyN(io.Discard, r, chunk)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		n -= uint64(copied)
	}
	return nil
}
