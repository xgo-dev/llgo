// ESP-IDF SOC header parsing: register offsets, field bit ranges and block
// base addresses, read from the v6.1.1 headers without modifying them.
package main

import (
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// field is one header field with its bit range.
type field struct {
	name string // normalized: lowercase snake, e.g. "mem_size"
	lo   int
	hi   int
	file string // header basename
}

// regDef is one *_REG define with its offset from the block base.
type regDef struct {
	name string // e.g. "UART_CONF0_REG"
	off  uint64
	file string
}

// chipDB is everything parsed from one chip's SOC headers.
type chipDB struct {
	chip  string
	roots []string // dirs searched

	fields []field
	regs   map[string]regDef // key: upper-case register name incl. _REG
	// bases maps a base macro name to its address.
	bases map[string]uint64
	// baseVals maps an address to the base macro names that have it.
	baseVals map[uint64][]string
}

var (
	regDefineRe  = regexp.MustCompile(`#define\s+([A-Z][A-Z0-9_]*_REG)(?:\([a-z]\))?\s+\(?\s*[A-Za-z0-9_]+(?:\([a-z]\))?\s*\+\s*(0[xX][0-9a-fA-F]+|\d+)\s*\)?`)
	baseDefineRe = regexp.MustCompile(`#define\s+((?:DR_REG_|REG_)[A-Z0-9_]*?BASE)\s*=?\s*\(?\s*(0[xX][0-9a-fA-F]+|\d+)\b`)
	// regFieldRe matches the field comment of a *_reg.h entry, both the C3
	// "/* NAME : R/W ;bitpos:[25:23] ;default: ... */" form and the S3/S31
	// "/** NAME : RW; bitpos: [25:23]; default: ..." form.
	regFieldRe  = regexp.MustCompile(`([A-Z][A-Z0-9_]+)\s*:\s*[^;\n]*;?\s*bitpos:\s*\[\s*(\d+)(?:\s*:\s*(\d+))?\s*\]`)
	structPosRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*:\s*[^;\n]*;?\s*bitpos:\s*\[\s*(\d+)(?:\s*:\s*(\d+))?\s*\]`)
	bitfieldRe  = regexp.MustCompile(`uint32_t\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?::\s*(\d+))?\s*;`)
	innerStruct = regexp.MustCompile(`struct\s*\{([^{}]*)\}`)
	// Older headers (io_mux_reg.h and friends) describe fields with a
	// NAME_V value and NAME_S shift pair instead of a bitpos comment.
	fieldVRe = regexp.MustCompile(`#define\s+([A-Za-z][A-Za-z0-9_]*)_V\s+(?:0[xX][0-9a-fA-F]+|\d+)`)
	fieldSRe = regexp.MustCompile(`#define\s+([A-Za-z][A-Za-z0-9_]*)_S\s+(\d+)`)
)

func parseUint(s string) uint64 {
	v, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0
	}
	return v
}

var (
	dbMu    sync.Mutex
	dbCache = map[string]*chipDB{}
)

// loadChipDB parses the SOC register headers of one chip (cached).
func loadChipDB(idf, chip string) (*chipDB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if db, ok := dbCache[chip]; ok {
		return db, nil
	}
	db, err := parseChipDB(idf, chip)
	if err != nil {
		return nil, err
	}
	dbCache[chip] = db
	return db, nil
}

func parseChipDB(idf, chip string) (*chipDB, error) {
	socDir := filepath.Join(idf, "components", "soc", chip)
	if st, err := os.Stat(socDir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("no such chip directory: %s", socDir)
	}
	db := &chipDB{
		chip:     chip,
		regs:     map[string]regDef{},
		bases:    map[string]uint64{},
		baseVals: map[uint64][]string{},
	}
	roots := []string{
		filepath.Join(socDir, "register", "soc"),
		filepath.Join(socDir, "include", "soc"),
	}
	db.roots = roots
	for _, dir := range roots {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".h") {
				continue
			}
			name := e.Name()
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			text := string(data)
			switch {
			case strings.HasSuffix(name, "_reg.h"):
				db.parseRegHeader(name, text)
			case strings.HasSuffix(name, "_struct.h"):
				db.parseStructHeader(name, text)
			default:
				db.parseBases(name, text)
			}
		}
	}
	// reg_base.h and friends also carry bases; parse all headers for bases.
	for _, dir := range roots {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".h") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			db.parseBases(e.Name(), string(data))
		}
	}
	if len(db.fields) == 0 && len(db.regs) == 0 {
		return nil, fmt.Errorf("no register headers found under %s", socDir)
	}
	return db, nil
}

func (db *chipDB) addField(f field) {
	f.name = strings.ToLower(f.name)
	db.fields = append(db.fields, f)
}

func (db *chipDB) parseRegHeader(name, text string) {
	for _, m := range regDefineRe.FindAllStringSubmatch(text, -1) {
		db.regs[m[1]] = regDef{name: m[1], off: parseUint(m[2]), file: name}
	}
	for _, m := range regFieldRe.FindAllStringSubmatch(text, -1) {
		hi := int(parseUint(m[2]))
		lo := hi
		if m[3] != "" {
			hi = int(parseUint(m[2]))
			lo = int(parseUint(m[3]))
		}
		db.addField(field{name: m[1], lo: lo, hi: hi, file: name})
	}
	// Fallback for headers whose fields are declared as NAME_V / NAME_S
	// macro pairs (C3 io_mux_reg.h, gpio_pins and similar).
	vvals := map[string]uint64{}
	for _, m := range fieldVRe.FindAllString(text, -1) {
		// "#define NAME_V 0x7"
		f := strings.Fields(m)
		vvals[strings.TrimSuffix(f[1], "_V")] = parseUint(f[2])
	}
	for _, m := range fieldSRe.FindAllStringSubmatch(text, -1) {
		v, ok := vvals[m[1]]
		if !ok || v == 0 {
			continue
		}
		lo := int(parseUint(m[2]))
		width := 64 - bits.LeadingZeros64(v)
		db.addField(field{name: m[1], lo: lo, hi: lo + width - 1, file: name})
	}
	db.parseBases(name, text)
}

func (db *chipDB) parseStructHeader(name, text string) {
	// S3/S31 style: bitpos comments inside the union typedefs.
	posComments := structPosRe.FindAllStringSubmatch(text, -1)
	if len(posComments) > 0 {
		for _, m := range posComments {
			hi := int(parseUint(m[2]))
			lo := hi
			if m[3] != "" {
				hi = int(parseUint(m[2]))
				lo = int(parseUint(m[3]))
			}
			db.addField(field{name: m[1], lo: lo, hi: hi, file: name})
		}
		return
	}
	// C3 style: plain C bitfields; the bit offset is the running sum of the
	// preceding field widths inside each struct block.
	for _, blk := range innerStruct.FindAllStringSubmatch(text, -1) {
		body := blk[1]
		off := 0
		for _, m := range bitfieldRe.FindAllStringSubmatch(body, -1) {
			width := 32
			if m[2] != "" {
				width = int(parseUint(m[2]))
			}
			fname := m[1]
			if !strings.HasPrefix(fname, "reserved") && width > 0 {
				db.addField(field{name: fname, lo: off, hi: off + width - 1, file: name})
			}
			off += width
		}
	}
}

func (db *chipDB) parseBases(name, text string) {
	for _, m := range baseDefineRe.FindAllStringSubmatch(text, -1) {
		v := parseUint(m[2])
		if v < 0x1000 {
			continue
		}
		if _, ok := db.bases[m[1]]; !ok {
			db.bases[m[1]] = v
			db.baseVals[v] = append(db.baseVals[v], m[1])
		}
	}
}

// resolveHeader turns a cited header path from a Go comment into an absolute
// path inside the IDF tree, or "" when it cannot be found.
func (db *chipDB) resolveHeader(idf, cite string) string {
	cite = strings.TrimPrefix(cite, "components/")
	socDir := filepath.Join(idf, "components", "soc", db.chip)
	cands := []string{
		filepath.Join(socDir, cite),
		filepath.Join(idf, "components", cite),
	}
	base := filepath.Base(cite)
	for _, dir := range db.roots {
		cands = append(cands, filepath.Join(dir, base))
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// poolFor returns the (field, reg) candidates from the headers a Go file
// cites. When no citation resolves it falls back to all of the chip's headers.
func (db *chipDB) poolFor(cited []string) (fields []field, regs map[string]regDef) {
	regs = map[string]regDef{}
	want := map[string]bool{}
	for _, c := range cited {
		want[filepath.Base(c)] = true
	}
	if len(want) == 0 {
		return db.fields, db.regs
	}
	seen := map[string]bool{}
	for _, f := range db.fields {
		key := f.name + "\x00" + strconv.Itoa(f.lo) + "\x00" + strconv.Itoa(f.hi)
		if want[f.file] && !seen[key] {
			seen[key] = true
			fields = append(fields, f)
		}
	}
	for name, r := range db.regs {
		if want[r.file] {
			regs[name] = r
		}
	}
	if len(fields) == 0 && len(regs) == 0 {
		return db.fields, db.regs
	}
	return fields, regs
}
