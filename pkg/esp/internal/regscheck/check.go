// Matching of Go register-table constants against the parsed IDF headers.
package main

import (
	"fmt"
	"math/bits"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// FileResult is the outcome of checking one Go register table.
type FileResult struct {
	Path       string
	Chip       string
	Headers    []string // resolved header basenames
	Constants  int
	Mismatches int
	Details    []string
	Unmatched  []string
}

// Summary renders the one-line header plus any mismatch details.
func (r *FileResult) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] headers=%v constants=%d mismatches=%d",
		r.Path, r.Chip, r.Headers, r.Constants, r.Mismatches)
	for _, d := range r.Details {
		b.WriteString("\n  MISMATCH " + d)
	}
	return b.String()
}

// splitTokens splits an identifier into lowercase word tokens, handling both
// snake_case and camelCase (with acronym runs). A letter after a digit starts
// a new token, so CH0CONF0 becomes ch0, conf0.
func splitTokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := rs[i-1]
			if unicode.IsUpper(r) && (unicode.IsLetter(prev) &&
				(unicode.IsLower(prev) || unicode.IsUpper(prev) && i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				flush()
			} else if unicode.IsLetter(r) && unicode.IsDigit(prev) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

var goNameNoise = map[string]bool{
	// Go-side naming decoration.
	"msk": true, "mask": true, "sh": true, "shift": true, "bit": true,
	"val": true, "value": true, "reg": true, "base": true, "addr": true,
	"off": true, "offset": true,
	// Chip tokens that appear in Go names.
	"s3": true, "s31": true, "c3": true,
}

var fieldNameNoise = map[string]bool{
	"chm": true, "chn": true, "ch": true, "i": true,
}

// valueWords are the trailing words of constants that carry a field value
// (a cycle count, a divider, a duration) rather than a bit position.
var valueWords = map[string]bool{
	"cycles": true, "cycle": true, "default": true, "value": true,
	"count": true, "num": true, "max": true, "min": true, "us": true,
	"ms": true, "hz": true, "width": true, "len": true,
}

// tokenSynonym folds the abbreviations the Go names and the IDF headers use
// differently into one canonical token.
var tokenSynonym = map[string]string{
	"rst": "reset", "en": "enable", "sel": "select", "clk": "clock",
	"cnt": "count", "cfg": "config", "conf": "config", "ctrl": "control",
	"sts": "status", "thres": "threshold", "prio": "priority",
	"lv": "level", "addr": "address", "div": "divider", "int": "interrupt",
	"num": "number", "freq": "frequency", "pol": "polarity",
}

func canon(t string) string {
	if s, ok := tokenSynonym[t]; ok {
		return s
	}
	return t
}

// goTokens returns the matching-relevant tokens of a Go constant name.
func goTokens(name string) []string {
	var out []string
	for _, t := range splitTokens(name) {
		if goNameNoise[t] {
			continue
		}
		out = append(out, canon(t))
	}
	return out
}

// canonTokens applies the synonym table to each token.
func canonTokens(toks []string) []string {
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = canon(t)
	}
	return out
}

// fieldTokens returns the matching-relevant tokens of a header field name.
// Per-channel instances (mem_size_ch0 .. ch3) drop their channel token so
// they stay distinguishable as one field family.
func fieldTokens(f field) []string {
	var out []string
	for _, t := range splitTokens(f.name) {
		if fieldNameNoise[t] || channelToken(t) {
			continue
		}
		out = append(out, canon(t))
	}
	return out
}

// channelToken reports whether t is a channel instance suffix (ch0, ch12).
func channelToken(t string) bool {
	if !strings.HasPrefix(t, "ch") || len(t) == 2 {
		return false
	}
	for i := 2; i < len(t); i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return true
}

func overlap(a, b []string) int {
	set := map[string]bool{}
	for _, x := range a {
		set[x] = true
	}
	n := 0
	for _, x := range b {
		if set[x] {
			n++
		}
	}
	return n
}

// matchTok counts how many candidate tokens the Go tokens cover, also
// accepting a header token that concatenates two adjacent Go tokens
// (indscr vs in/dscr).
func matchTok(goToks, candToks []string) int {
	n := overlap(goToks, candToks)
	for _, ct := range candToks {
		if contains(goToks, ct) {
			continue
		}
		for i := 0; i+1 < len(goToks); i++ {
			if goToks[i]+goToks[i+1] == ct {
				n++
				break
			}
		}
	}
	return n
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// candidateScore reports whether a header name is a confident match for the
// Go constant's tokens: either every candidate token appears in the Go name,
// or at least two tokens match and cover half the candidate's words.
func candidateScore(goToks, candToks []string) (matched int, ok bool) {
	if len(candToks) == 0 {
		return 0, false
	}
	if len(candToks) == 1 {
		// A single-word header field (start, status, ...) is too generic to
		// identify a constant on its own; leave it to manual review.
		return 0, false
	}
	matched = matchTok(goToks, candToks)
	if matched == 0 {
		return 0, false
	}
	if matched == len(candToks) {
		return matched, true
	}
	return matched, matched >= 2 && matched*2 >= len(candToks)
}

// checkFiles runs the comparison for the given Go register tables.
func checkFiles(idf string, files []string) []*FileResult {
	var out []*FileResult
	for _, path := range files {
		t, err := parseGoTable(path)
		if err != nil {
			out = append(out, &FileResult{Path: path, Details: []string{"parse error: " + err.Error()}, Mismatches: 1})
			continue
		}
		if t == nil {
			continue // not a chip register table
		}
		out = append(out, checkTable(idf, t))
	}
	return out
}

func checkTable(idf string, t *goTable) *FileResult {
	res := &FileResult{Path: t.path, Chip: t.chip, Constants: len(t.consts)}
	db, err := loadChipDB(idf, t.chip)
	if err != nil {
		res.Details = append(res.Details, "idf: "+err.Error())
		res.Mismatches = 1
		return res
	}
	var resolved []string
	seen := map[string]bool{}
	for _, c := range t.cites {
		if p := db.resolveHeader(idf, c); p != "" && !seen[p] {
			seen[p] = true
			resolved = append(resolved, p)
			res.Headers = append(res.Headers, filepath.Base(p))
		}
	}
	sort.Strings(res.Headers)
	fields, regs := db.poolFor(resolved)

	for _, c := range t.consts {
		if !c.ok {
			res.Unmatched = append(res.Unmatched, fmt.Sprintf("%s (value not evaluated)", c.name))
			continue
		}
		msg, status := matchConst(c, fields, regs, db)
		switch status {
		case statusMismatch:
			res.Mismatches++
			res.Details = append(res.Details, fmt.Sprintf("%s:%d %s", filepath.Base(t.path), c.line, msg))
		case statusUnmatched:
			res.Unmatched = append(res.Unmatched, fmt.Sprintf("line %d: %s", c.line, msg))
		}
	}
	return res
}

type matchStatus int

const (
	statusOK matchStatus = iota
	statusMismatch
	statusUnmatched
)

// isContiguousMask reports whether v is a run of consecutive 1-bits and
// returns its low and high bit positions.
func isContiguousMask(v uint64) (lo, hi int, ok bool) {
	if v == 0 {
		return 0, 0, false
	}
	lo = bits.TrailingZeros64(v)
	shifted := v >> uint(lo)
	if shifted&(shifted+1) != 0 {
		return 0, 0, false
	}
	hi = 63 - bits.LeadingZeros64(v)
	return lo, hi, true
}

// matchConst classifies one Go constant and checks it against the headers.
func matchConst(c constFact, fields []field, regs map[string]regDef, db *chipDB) (string, matchStatus) {
	lower := strings.ToLower(c.name)
	raw := splitTokens(c.name)
	toks := goTokens(c.name)

	// Register offsets: constants whose name carries a "Reg" word.
	if contains(raw, "reg") {
		if msg, st := matchRegister(c, toks, regs, db); st != statusUnmatched {
			return msg, st
		}
	}
	// Block base addresses.
	if _, ok := db.baseVals[c.val]; ok {
		return "", statusOK
	}
	// Names carrying Addr/Off/Offset describe a register address or an
	// offset, not a bit position (e.g. analog-I2C register addresses).
	if contains(raw, "addr") || contains(raw, "off") || contains(raw, "offset") {
		return fmt.Sprintf("%s = %#x (address)", c.name, c.val), statusUnmatched
	}

	// A clock-gate bit lives both in the peripheral block and in the
	// HP_SYS_CLKRST block (uart_reg.h uart_clk_en [21] vs
	// hp_sys_clkrst_reg.h UART0_CLK_EN [7]); name tokens alone cannot tell
	// which one a constant refers to, so leave it to manual review.
	if contains(toks, "clock") && len(toks) > 0 && toks[len(toks)-1] == "enable" {
		return fmt.Sprintf("%s = %#x (clock gate)", c.name, c.val), statusUnmatched
	}
	// A name ending in a value word (slC3Ck8mWaitSlpCycles = 4) is a field
	// value that happens to be a power of two, not a bit flag.
	if len(raw) > 0 && valueWords[raw[len(raw)-1]] {
		return fmt.Sprintf("%s = %#x (value)", c.name, c.val), statusUnmatched
	}

	// Shift constants: name ends in Sh / Shift and the value is a bit index.
	if (strings.HasSuffix(lower, "shift") || strings.HasSuffix(lower, "sh")) && c.val < 64 {
		return matchFieldPos(c, toks, fields, int(c.val), -1)
	}

	// Mask constants: name ends in Msk / Mask. A zero mask (e.g. "no gaps")
	// carries no position fact; a non-contiguous mask is a set of bit flags.
	if strings.HasSuffix(lower, "msk") || strings.HasSuffix(lower, "mask") {
		if c.val == 0 {
			return "", statusOK
		}
		lo, hi, ok := isContiguousMask(c.val)
		if !ok {
			return fmt.Sprintf("%s = %#x (bit set)", c.name, c.val), statusUnmatched
		}
		return matchFieldPos(c, toks, fields, lo, hi)
	}

	// Single-bit flags (1 << N, N >= 1). A name carrying "base" indexes a
	// starting bit (interrupt/channel base) rather than setting one.
	if !contains(raw, "base") && c.val > 1 && c.val&(c.val-1) == 0 {
		lo := bits.TrailingZeros64(c.val)
		return matchFieldPos(c, toks, fields, lo, lo)
	}

	// Value constants, offsets, indices, counts: not position facts.
	return fmt.Sprintf("%s = %#x (value)", c.name, c.val), statusUnmatched
}

// matchRegister checks a Go constant against a header *_REG offset.
func matchRegister(c constFact, toks []string, regs map[string]regDef, db *chipDB) (string, matchStatus) {
	type cand struct {
		r       regDef
		matched int
	}
	var cands []cand
	best := 0
	for _, r := range regs {
		rt := canonTokens(splitTokens(lowerTrimReg(r.name)))
		m, ok := candidateScore(toks, rt)
		if !ok {
			continue
		}
		cands = append(cands, cand{r, m})
		if m > best {
			best = m
		}
	}
	if len(cands) == 0 {
		return "", statusUnmatched
	}
	compatible := func(r regDef) bool {
		if r.off == c.val {
			return true
		}
		// An absolute address: block base + register offset.
		if c.val > r.off {
			if _, ok := db.baseVals[c.val-r.off]; ok {
				return true
			}
		}
		return false
	}
	for _, cd := range cands {
		if cd.matched == best && compatible(cd.r) {
			return "", statusOK
		}
	}
	var top []regDef
	for _, cd := range cands {
		if cd.matched == best {
			top = append(top, cd.r)
		}
	}
	if len(top) != 1 {
		// Several equally-plausible header registers: leave to manual review.
		return fmt.Sprintf("%s = %#x (no exact register match)", c.name, c.val), statusUnmatched
	}
	// The Go constant may be an alias for another register's offset (the
	// same value matching a different register name in the pool).
	for _, r := range regs {
		if r.off == c.val && r.name != top[0].name {
			return fmt.Sprintf("%s = %#x (aliases %s)", c.name, c.val, r.name), statusUnmatched
		}
	}
	return fmt.Sprintf("%s = %#x, header %s = %#x", c.name, c.val, top[0].name, top[0].off), statusMismatch
}

// matchFieldPos checks a Go (lo, hi) position against header fields that
// share name tokens; hi == -1 means "only the low bound is known" (shift).
func matchFieldPos(c constFact, toks []string, fields []field, lo, hi int) (string, matchStatus) {
	type cand struct {
		f        field
		matched  int
		complete bool
	}
	var cands []cand
	best := 0
	for _, f := range fields {
		ft := fieldTokens(f)
		m, ok := candidateScore(toks, ft)
		if !ok {
			continue
		}
		cands = append(cands, cand{f, m, m == len(ft)})
		if m > best {
			best = m
		}
	}
	if len(cands) == 0 {
		return fmt.Sprintf("%s = %#x (lo=%d hi=%d)", c.name, c.val, lo, hi), statusUnmatched
	}
	compatible := func(f field) bool {
		if hi < 0 { // shift: low bound must equal the field's low bound
			return f.lo == lo
		}
		if lo == 0 && f.lo != 0 {
			// A mask starting at bit 0 is the field's unshifted width mask
			// (the shift lives in a sibling constant).
			return f.hi-f.lo == hi-lo
		}
		if lo == hi { // single bit: must sit inside the field
			return f.lo <= lo && lo <= f.hi
		}
		return f.lo == lo && f.hi == hi
	}
	var top []field
	complete := map[field]bool{}
	for _, cd := range cands {
		if cd.matched == best && compatible(cd.f) {
			return "", statusOK
		}
		if cd.matched == best {
			top = append(top, cd.f)
			complete[cd.f] = cd.complete
		}
	}
	// Only judge when the header name is fully accounted for by the Go name:
	// a partial token overlap (xpd_sar_force vs anaI2cSarForcePD) is usually
	// a different register family that the headers we parse do not cover.
	var named []field
	for _, f := range top {
		if complete[f] {
			named = append(named, f)
		}
	}
	if len(named) == 0 {
		return fmt.Sprintf("%s = %#x (partial header match)", c.name, c.val), statusUnmatched
	}
	// Every equally-scored full match is at a different position (e.g. the
	// same field name in tx and rx blocks): report each of them.
	sort.Slice(named, func(i, j int) bool {
		if named[i].name != named[j].name {
			return named[i].name < named[j].name
		}
		if named[i].lo != named[j].lo {
			return named[i].lo < named[j].lo
		}
		return named[i].file < named[j].file
	})
	parts := []string{}
	seen := map[string]bool{}
	for _, f := range named {
		s := fmt.Sprintf("%s [%d:%d] (%s)", f.name, f.hi, f.lo, f.file)
		if !seen[s] {
			seen[s] = true
			parts = append(parts, s)
		}
	}
	if len(parts) > 4 {
		parts = append(parts[:4], fmt.Sprintf("... %d more", len(parts)-4))
	}
	if hi < 0 {
		return fmt.Sprintf("%s = shift %d; header has %s", c.name, lo, strings.Join(parts, ", ")), statusMismatch
	}
	return fmt.Sprintf("%s = bits [%d:%d]; header has %s", c.name, hi, lo, strings.Join(parts, ", ")), statusMismatch
}

// lowerTrimReg normalizes a *_REG macro name for token matching.
func lowerTrimReg(s string) string {
	return strings.TrimSuffix(strings.ToLower(s), "_reg")
}
