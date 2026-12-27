package monitor

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const maxTrackedLineBytes = 64 * 1024

var (
	// Matches TinyGo / LLGo baremetal runtime panic format:
	//   "panic: runtime error at 0x08001234: nil pointer dereference"
	//   "panic: ... at 0x42001234"
	rePanicAt = regexp.MustCompile(`(?i)\bpanic:.*?\bat\s+0x([0-9a-fA-F]{1,16})\b`)

	// Matches ESP-IDF / Xtensa / RISC-V backtrace lines:
	//   "Backtrace: 0x400d1234:0x3ffb1234 0x400d5678:0x3ffb1250"
	reBacktraceLine = regexp.MustCompile(`(?i)\bbacktrace\s*:\s*(.+)`)
	reBacktracePair = regexp.MustCompile(`0x([0-9a-fA-F]{4,16})(?::0x[0-9a-fA-F]{4,16})?`)

	// Matches fault/register dump PC/LR/MEPC/RA fields:
	//   "MEPC    : 0x42001234  RA      : 0x42001456"
	//   "pc=0x08001234 lr=0x08001456"
	reRegPC = regexp.MustCompile(`(?i)\b(?:pc|lr|mepc|ra|epc\d?)\s*[:=]\s*0x([0-9a-fA-F]{4,16})\b`)

	// Matches crash/fault banners carrying an inline code address:
	//   "HardFault at 0x08001234"
	//   "Guru Meditation Error: Core 0 panic'ed ... 0x400d1234"
	reFaultBanner = regexp.MustCompile(`(?i)\b(?:fatal error|hardfault|guru meditation|core\s+\d+\s+panic|exception|abort)\b`)
	reHexAddr     = regexp.MustCompile(`\b0x([0-9a-fA-F]{4,16})\b`)

	// Matches numbered backtrace frames:
	//   "#0 0x08001234" or "#1  0x42001456 in ..."
	reFrameLine = regexp.MustCompile(`^\s*#\d+\s+0x([0-9a-fA-F]{4,16})\b`)
)

// ExtractPanicAddresses inspects a single log line for panic, fault, register,
// or backtrace program-counter hex addresses. It returns isPanic=true when the
// line matches the canonical "panic: ... at 0x..." message, along with a
// deduplicated slice of non-zero candidate addresses in order of appearance.
func ExtractPanicAddresses(line string) (isPanic bool, addrs []uint64) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.Contains(strings.ToLower(trimmed), "0x") {
		return false, nil
	}

	appendUnique := func(hexStr string) {
		v, err := strconv.ParseUint(hexStr, 16, 64)
		if err != nil || v == 0 {
			return
		}
		if !slices.Contains(addrs, v) {
			addrs = append(addrs, v)
		}
	}

	if m := rePanicAt.FindStringSubmatch(trimmed); len(m) == 2 {
		isPanic = true
		appendUnique(m[1])
	}

	if m := reBacktraceLine.FindStringSubmatch(trimmed); len(m) == 2 {
		for _, pm := range reBacktracePair.FindAllStringSubmatch(m[1], -1) {
			appendUnique(pm[1])
		}
	}

	for _, rm := range reRegPC.FindAllStringSubmatch(trimmed, -1) {
		appendUnique(rm[1])
	}

	if fm := reFrameLine.FindStringSubmatch(trimmed); len(fm) == 2 {
		appendUnique(fm[1])
	}

	if len(addrs) == 0 && reFaultBanner.MatchString(trimmed) {
		for _, hm := range reHexAddr.FindAllStringSubmatch(trimmed, -1) {
			appendUnique(hm[1])
		}
	}

	return isPanic, addrs
}

// SymbolizingWriter wraps an io.Writer to normalize CRLF line endings and
// inject inline symbolization annotations after panic/backtrace lines.
type SymbolizingWriter struct {
	out           io.Writer
	sym           Symbolizer
	normalizeCRLF bool
	pendingCR     bool
	line          []byte
	lineOverflow  bool
}

// NewSymbolizingWriter returns a streaming writer that forwards serial output
// to out, optionally normalizes CRLF to LF, and appends symbolized source
// annotations whenever panic or backtrace hex addresses resolve via sym.
func NewSymbolizingWriter(out io.Writer, sym Symbolizer, normalizeCRLF bool) *SymbolizingWriter {
	return &SymbolizingWriter{
		out:           out,
		sym:           sym,
		normalizeCRLF: normalizeCRLF,
	}
}

// Write streams p into the underlying writer while tracking complete lines for
// panic/backtrace symbolization.
func (w *SymbolizingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var chunk []byte
	flushed := 0
	flushChunk := func(upto int) error {
		if len(chunk) == 0 {
			flushed = upto
			return nil
		}
		if _, err := w.out.Write(chunk); err != nil {
			return err
		}
		chunk = chunk[:0]
		flushed = upto
		return nil
	}

	for i := 0; i < len(p); i++ {
		b := p[i]
		if w.normalizeCRLF {
			if w.pendingCR {
				w.pendingCR = false
				if b == '\n' {
					// Collapse CRLF into LF.
					chunk = append(chunk, '\n')
					if err := flushChunk(i + 1); err != nil {
						return flushed, err
					}
					if err := w.annotateCurrentLine(false); err != nil {
						return i + 1, err
					}
					continue
				}
				chunk = append(chunk, '\r')
				w.recordLineByte('\r')
			}
			if b == '\r' {
				w.pendingCR = true
				continue
			}
		}

		chunk = append(chunk, b)
		if b == '\n' {
			if err := flushChunk(i + 1); err != nil {
				return flushed, err
			}
			if err := w.annotateCurrentLine(false); err != nil {
				return i + 1, err
			}
		} else {
			w.recordLineByte(b)
		}
	}

	if err := flushChunk(len(p)); err != nil {
		return flushed, err
	}
	return len(p), nil
}

// Flush emits any held trailing CR byte and symbolizes a final unterminated
// line if one was buffered at EOF.
func (w *SymbolizingWriter) Flush() error {
	if w.pendingCR {
		w.pendingCR = false
		if _, err := w.out.Write([]byte{'\r'}); err != nil {
			return err
		}
	}
	if len(w.line) > 0 {
		return w.annotateCurrentLine(true)
	}
	return nil
}

func (w *SymbolizingWriter) recordLineByte(b byte) {
	if w.lineOverflow {
		return
	}
	if len(w.line) >= maxTrackedLineBytes {
		w.lineOverflow = true
		return
	}
	w.line = append(w.line, b)
}

func (w *SymbolizingWriter) annotateCurrentLine(needsLeadingNewline bool) error {
	lineStr := strings.TrimRight(string(w.line), "\r")
	w.line = w.line[:0]
	w.lineOverflow = false

	if w.sym == nil || lineStr == "" {
		return nil
	}
	isPanic, addrs := ExtractPanicAddresses(lineStr)
	if len(addrs) == 0 {
		return nil
	}

	var annotations strings.Builder
	for _, addr := range addrs {
		loc, ok := w.sym.Symbolize(addr)
		if !ok || !loc.Valid() {
			continue
		}
		if isPanic && len(addrs) == 1 {
			fmt.Fprintf(&annotations, "[llgo: panic at %s]\n", loc.String())
		} else {
			fmt.Fprintf(&annotations, "[llgo: 0x%x -> %s]\n", addr, loc.String())
		}
	}
	if annotations.Len() == 0 {
		return nil
	}
	if needsLeadingNewline {
		if _, err := w.out.Write([]byte{'\n'}); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w.out, annotations.String())
	return err
}

// SymbolizeStream copies serial output from r to w while normalizing CRLF line
// endings and injecting inline symbolization annotations resolved via sym.
func SymbolizeStream(r io.Reader, w io.Writer, sym Symbolizer) error {
	sw := NewSymbolizingWriter(w, sym, true)
	buf := make([]byte, 4096)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, werr := sw.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return sw.Flush()
			}
			_ = sw.Flush()
			return rerr
		}
	}
}
