package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func resetChipDB() {
	dbMu.Lock()
	dbCache = map[string]*chipDB{}
	dbMu.Unlock()
}

func TestSplitTokens(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"mem_size", []string{"mem", "size"}},
		{"rmtRxMemSizeSh", []string{"rmt", "rx", "mem", "size", "sh"}},
		{"CH0CONF0", []string{"ch0", "conf0"}},
		{"I2S0RxBck", []string{"i2", "s0", "rx", "bck"}},
		{"RMT_MEM_SIZE_CH0", []string{"rmt", "mem", "size", "ch0"}},
		{"__", nil},
		{"", nil},
	} {
		got := splitTokens(tc.in)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("splitTokens(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTokenHelpers(t *testing.T) {
	if canon("clk") != "clock" || canon("cfg") != "config" || canon("zzz") != "zzz" {
		t.Fatal("canon synonym lookup")
	}
	if got := goTokens("rmtRxMemSizeMsk"); strings.Join(got, "|") != "rmt|rx|mem|size" {
		t.Fatalf("goTokens = %v", got)
	}
	if got := goTokens("fooS31ClkEn"); strings.Join(got, "|") != "foo|clock|enable" {
		t.Fatalf("goTokens with chip token = %v", got)
	}
	f := field{name: "RMT_MEM_SIZE_CH0"}
	if got := fieldTokens(f); strings.Join(got, "|") != "rmt|mem|size" {
		t.Fatalf("fieldTokens = %v", got)
	}
	if got := fieldTokens(field{name: "spi_chn_miso_i"}); strings.Join(got, "|") != "spi|miso" {
		t.Fatalf("fieldTokens noise = %v", got)
	}
}

func TestChannelToken(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"ch0", true}, {"ch12", true}, {"ch", false}, {"chm", false}, {"chx", false}, {"xch0", false},
	} {
		if got := channelToken(tc.in); got != tc.want {
			t.Errorf("channelToken(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMatchTokAndCandidateScore(t *testing.T) {
	if n := overlap([]string{"a", "b"}, []string{"b", "c"}); n != 1 {
		t.Fatalf("overlap = %d", n)
	}
	if n := matchTok([]string{"in", "dscr", "burst"}, []string{"indscr", "burst", "enable"}); n != 2 {
		t.Fatalf("matchTok concat = %d, want 2", n)
	}
	if !contains([]string{"a", "b"}, "b") || contains([]string{"a"}, "b") {
		t.Fatal("contains")
	}
	for _, tc := range []struct {
		goToks, candToks []string
		matched          int
		ok               bool
	}{
		{[]string{"mem", "size"}, []string{"mem", "size"}, 2, true},
		{[]string{"mem", "size"}, []string{"mem"}, 0, false}, // single-token candidate is too generic
		{[]string{"mem", "size"}, nil, 0, false},
		{[]string{"a", "b"}, []string{"x", "y"}, 0, false},
		{[]string{"a", "b", "c"}, []string{"a", "b", "c", "d"}, 3, true},  // >= half covered
		{[]string{"a", "b"}, []string{"a", "b", "c", "d", "e"}, 2, false}, // below half
		{[]string{"a", "b"}, []string{"a", "x", "y"}, 1, false},           // one of three
	} {
		m, ok := candidateScore(tc.goToks, tc.candToks)
		if m != tc.matched || ok != tc.ok {
			t.Errorf("candidateScore(%v, %v) = (%d, %v), want (%d, %v)", tc.goToks, tc.candToks, m, ok, tc.matched, tc.ok)
		}
	}
}

func TestIsContiguousMask(t *testing.T) {
	for _, tc := range []struct {
		v      uint64
		lo, hi int
		ok     bool
	}{
		{0, 0, 0, false},
		{0x7 << 23, 23, 25, true},
		{1, 0, 0, true},
		{0x5, 0, 0, false},
		{0xFF << 14, 14, 21, true},
	} {
		lo, hi, ok := isContiguousMask(tc.v)
		if lo != tc.lo || hi != tc.hi || ok != tc.ok {
			t.Errorf("isContiguousMask(%#x) = (%d, %d, %v), want (%d, %d, %v)", tc.v, lo, hi, ok, tc.lo, tc.hi, tc.ok)
		}
	}
}

func TestEvalConst(t *testing.T) {
	src := `package p

const (
	base = 0x10
	three = 3
	a = 1 << 5
	b = 0x7 << 23
	c = base + 4
	d = uint32(b)
	e = (1 | 2) &^ 1
	f = -1
	g = ^0
	h = +3
	i = 8 >> 1
	j = 2 * 3
	k = 9 / 3
	l = 5 - 2
	m = 1 << three
	n = 1 << 64
	o = 8 >> 64
	p = 1 / 0
	q = unknown + 1
	r = 1.5
	s = int(3) + foo(2)
	t = 1.5 + 2
	u = uint32(1, 2)
	v = uint64(0x10)
	w = 0x1_0
	x = "s"
	y = base
)
`
	path := filepath.Join(t.TempDir(), "foo_regs_esp32c3.go")
	writeTestFile(t, path, src)
	tbl, err := parseGoTable(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]constFact{}
	for _, c := range tbl.consts {
		got[c.name] = c
	}
	for name, want := range map[string]struct {
		v  uint64
		ok bool
	}{
		"a": {1 << 5, true}, "b": {0x7 << 23, true}, "c": {0x14, true}, "d": {0x7 << 23, true},
		"f": {^uint64(0), true}, "g": {^uint64(0), true}, "h": {3, true}, "i": {4, true},
		"j": {6, true}, "k": {3, true}, "l": {3, true}, "m": {8, true},
		"n": {0, false}, "o": {0, false}, "p": {0, false}, "q": {0, false},
		"r": {0, false}, "s": {0, false}, "t": {0, false}, "u": {0, false},
		"v": {0x10, true}, "w": {0x10, true}, "x": {0, false}, "y": {0x10, true},
	} {
		c, ok := got[name]
		if !ok {
			t.Errorf("const %s missing", name)
			continue
		}
		if c.ok != want.ok || (want.ok && c.val != want.v) {
			t.Errorf("const %s = (%#x, %v), want (%#x, %v)", name, c.val, c.ok, want.v, want.ok)
		}
	}
	// e uses &^ which the evaluator does not implement.
	if got["e"].ok {
		t.Errorf("const e evaluated unexpectedly: %#x", got["e"].val)
	}
}

func TestParseGoTableShapes(t *testing.T) {
	dir := t.TempDir()
	// A non-chip file is ignored.
	plain := filepath.Join(dir, "gpio_regs.go")
	writeTestFile(t, plain, "package p\n\nconst x = 1\n")
	if tbl, err := parseGoTable(plain); err != nil || tbl != nil {
		t.Fatalf("plain file: tbl=%v err=%v", tbl, err)
	}
	if _, err := parseGoTable(filepath.Join(dir, "missing_regs_esp32c3.go")); err == nil {
		t.Fatal("missing file should error")
	}
	bad := filepath.Join(dir, "bad_regs_esp32c3.go")
	writeTestFile(t, bad, "package p\n\nconst (\n")
	if _, err := parseGoTable(bad); err == nil {
		t.Fatal("syntax error should error")
	}
	if chipOfFile("/x/y/foo_regs_esp32s31.go") != "esp32s31" || chipOfFile("foo.go") != "" {
		t.Fatal("chipOfFile")
	}

	// Doc comments, line comments, blank names and multi-name specs.
	src := `package p

// Register facts from register/soc/foo_reg.h and soc/bar.h.
const (
	// doc line
	foo uint32 = 1 << 3 // line comment
	_, bar uint32 = 0, 2
	baz
)
`
	path := filepath.Join(dir, "foo_regs_esp32s31.go")
	writeTestFile(t, path, src)
	tbl, err := parseGoTable(path)
	if err != nil {
		t.Fatal(err)
	}
	if tbl.chip != "esp32s31" || len(tbl.consts) != 3 {
		t.Fatalf("table: chip=%q consts=%d", tbl.chip, len(tbl.consts))
	}
	if tbl.consts[0].name != "foo" || tbl.consts[0].val != 8 || !strings.Contains(tbl.consts[0].comment, "doc line") {
		t.Fatalf("const[0] = %+v", tbl.consts[0])
	}
	if tbl.consts[1].name != "bar" || !tbl.consts[1].ok || tbl.consts[1].val != 2 {
		t.Fatalf("const[1] = %+v", tbl.consts[1])
	}
	if tbl.consts[2].name != "baz" || tbl.consts[2].ok {
		t.Fatalf("const[2] = %+v", tbl.consts[2])
	}
	if len(tbl.cites) != 2 || tbl.cites[0] != "register/soc/foo_reg.h" || tbl.cites[1] != "soc/bar.h" {
		t.Fatalf("cites = %v", tbl.cites)
	}
}

// fixtureIDF writes a minimal ESP-IDF tree with a C3-style chip (reg comment
// fields, _V/_S macros, plain bitfield struct) and an S31-style chip
// (bitpos comments in the struct header).
func fixtureIDF(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	c3 := filepath.Join(root, "components", "soc", "esp32c3")
	writeTestFile(t, filepath.Join(c3, "register", "soc", "foo_reg.h"), `#define FOO_CONF_REG (DR_REG_FOO_BASE + 0x10)
#define FOO_RX_CONF0_REG (DR_REG_FOO_BASE + 0x20)
#define FOO_ALT_REG (DR_REG_FOO_BASE + 0x20)
#define FOO_OTHER_REG (DR_REG_FOO_BASE + 0x24)
#define FOO_OTHER2_REG (DR_REG_FOO_BASE + 0x28)
#define FOO_OTHER3_REG (DR_REG_FOO_BASE + 0x2C)
/* FOO_MEM_SIZE : R/W ;bitpos:[25:23] ;default: 1 ; */
#define FOO_MEM_SIZE_V 0x7
#define FOO_MEM_SIZE_S 23
/* FOO_TX_MEM_SIZE : R/W ;bitpos:[18:16] ;default: 1 ; */
#define FOO_TX_MEM_SIZE 0x7
/* FOO_EN : R/W ;bitpos:[0] ;default: 0 ; */
#define FOO_EN_V 0x1
#define FOO_EN_S 0
#define FOO_GATE_V 0x3
#define FOO_GATE_S 5
`)
	writeTestFile(t, filepath.Join(c3, "register", "soc", "foo_struct.h"), `typedef union {
    struct {
        uint32_t en:1;
        uint32_t reserved0:2;
        uint32_t mode:2;
        uint32_t reserved1:27;
    };
    uint32_t val;
} foo_conf_reg_t;
`)
	writeTestFile(t, filepath.Join(c3, "include", "soc", "reg_base.h"), `#define DR_REG_FOO_BASE 0x60000000
#define DR_REG_TINY_BASE 0x100
`)
	s31 := filepath.Join(root, "components", "soc", "esp32s31")
	writeTestFile(t, filepath.Join(s31, "register", "soc", "foo_struct.h"), `typedef union {
    struct {
        /** mem_size : R/W; bitpos: [25:23]; default: 1; */
        uint32_t mem_size:3;
        /** en : R/W; bitpos: [0]; default: 0; */
        uint32_t en:1;
    };
    uint32_t val;
} foo_rx_conf0_reg_t;
`)
	return root
}

func TestParseChipDB(t *testing.T) {
	root := fixtureIDF(t)
	db, err := parseChipDB(root, "esp32c3")
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string, lo, hi int) bool {
		for _, f := range db.fields {
			if f.name == name && f.lo == lo && f.hi == hi {
				return true
			}
		}
		return false
	}
	for _, want := range []struct {
		name   string
		lo, hi int
	}{
		{"foo_mem_size", 23, 25}, // from the comment and from the _V/_S pair
		{"foo_tx_mem_size", 16, 18},
		{"foo_en", 0, 0},
		{"foo_gate", 5, 6}, // _V/_S only
		{"en", 0, 0},       // bitfield struct
		{"mode", 3, 4},
	} {
		if !has(want.name, want.lo, want.hi) {
			t.Errorf("field %s [%d:%d] missing (fields=%v)", want.name, want.hi, want.lo, db.fields)
		}
	}
	for _, f := range db.fields {
		if strings.HasPrefix(f.name, "reserved") {
			t.Errorf("reserved bitfield leaked: %+v", f)
		}
	}
	if r, ok := db.regs["FOO_CONF_REG"]; !ok || r.off != 0x10 || r.file != "foo_reg.h" {
		t.Errorf("FOO_CONF_REG = %+v", r)
	}
	if db.bases["DR_REG_FOO_BASE"] != 0x60000000 {
		t.Errorf("base = %#x", db.bases["DR_REG_FOO_BASE"])
	}
	if _, ok := db.bases["DR_REG_TINY_BASE"]; ok {
		t.Error("tiny base should be ignored")
	}
	if len(db.baseVals[0x60000000]) != 1 {
		t.Errorf("baseVals = %v", db.baseVals)
	}

	// S31 style: bitpos comments in the struct header.
	db31, err := parseChipDB(root, "esp32s31")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range db31.fields {
		if f.name == "mem_size" && f.lo == 23 && f.hi == 25 {
			found = true
		}
	}
	if !found {
		t.Fatalf("s31 struct fields = %v", db31.fields)
	}

	if _, err := parseChipDB(root, "esp32h9"); err == nil {
		t.Error("unknown chip should error")
	}
	empty := filepath.Join(t.TempDir(), "components", "soc", "esp32s3")
	if err := os.MkdirAll(filepath.Join(empty, "register", "soc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := parseChipDB(filepath.Dir(filepath.Dir(filepath.Dir(empty))), "esp32s3"); err == nil {
		t.Error("chip without headers should error")
	}
}

func TestResolveHeaderAndPool(t *testing.T) {
	root := fixtureIDF(t)
	db, err := parseChipDB(root, "esp32c3")
	if err != nil {
		t.Fatal(err)
	}
	for _, cite := range []string{
		"register/soc/foo_reg.h",
		"components/soc/esp32c3/register/soc/foo_reg.h",
		"foo_reg.h",
	} {
		p := db.resolveHeader(root, cite)
		if filepath.Base(p) != "foo_reg.h" {
			t.Errorf("resolveHeader(%q) = %q", cite, p)
		}
	}
	if p := db.resolveHeader(root, "soc/nope.h"); p != "" {
		t.Errorf("resolveHeader(nope) = %q", p)
	}

	fields, regs := db.poolFor([]string{filepath.Join(root, "components", "soc", "esp32c3", "register", "soc", "foo_reg.h")})
	if len(fields) == 0 || len(regs) == 0 {
		t.Fatalf("poolFor(foo_reg.h) = %d fields, %d regs", len(fields), len(regs))
	}
	for _, f := range fields {
		if f.file != "foo_reg.h" {
			t.Errorf("pool leaked %s from %s", f.name, f.file)
		}
	}
	// No citations: the whole chip.
	allFields, allRegs := db.poolFor(nil)
	if len(allFields) != len(db.fields) || len(allRegs) != len(db.regs) {
		t.Error("poolFor(nil) should return the whole chip")
	}
	// Citations that resolve to nothing in this DB also fall back.
	fields, regs = db.poolFor([]string{"/nowhere/bar.h"})
	if len(fields) != len(db.fields) || len(regs) != len(db.regs) {
		t.Error("poolFor(unmatched cite) should fall back to the whole chip")
	}
	// A field declared twice (bitpos comment and _V/_S pair) is pooled once.
	fields, _ = db.poolFor([]string{filepath.Join(root, "components", "soc", "esp32c3", "register", "soc", "foo_reg.h")})
	seen := map[string]bool{}
	for _, f := range fields {
		k := f.name + "/" + strconv.Itoa(f.lo) + "/" + strconv.Itoa(f.hi)
		if seen[k] {
			t.Errorf("duplicate pooled field %s", f.name)
		}
		seen[k] = true
	}
}

func testDB() *chipDB {
	return &chipDB{
		chip:     "esp32c3",
		bases:    map[string]uint64{"DR_REG_FOO_BASE": 0x60000000},
		baseVals: map[uint64][]string{0x60000000: {"DR_REG_FOO_BASE"}},
	}
}

func TestMatchRegister(t *testing.T) {
	db := testDB()
	regs := map[string]regDef{
		"FOO_CONF_REG":     {name: "FOO_CONF_REG", off: 0x10, file: "foo_reg.h"},
		"FOO_RX_CONF0_REG": {name: "FOO_RX_CONF0_REG", off: 0x20, file: "foo_reg.h"},
		"FOO_OTHER_REG":    {name: "FOO_OTHER_REG", off: 0x24, file: "foo_reg.h"},
		"FOO_MODE_REG":     {name: "FOO_MODE_REG", off: 0x30, file: "foo_reg.h"},
		"FOO_CFG_REG":      {name: "FOO_CFG_REG", off: 0x40, file: "foo_reg.h"},
	}
	cases := []struct {
		name string
		val  uint64
		want matchStatus
		sub  string
	}{
		{"fooConfReg", 0x10, statusOK, ""},
		{"fooConfReg", 0x60000010, statusOK, ""}, // absolute address
		{"fooRxConf0Reg", 0x20, statusOK, ""},
		{"fooOtherReg", 0x99, statusMismatch, "header FOO_OTHER_REG = 0x24"},
		{"fooOtherReg", 0x60000024, statusOK, ""},
		{"fooConfReg", 0x14, statusUnmatched, "no exact register match"}, // FOO_CFG_REG ties on tokens
		{"fooModeReg", 0x10, statusUnmatched, "aliases FOO_CONF_REG"},
		{"fooUnknownReg", 0x99, statusUnmatched, ""}, // no candidate at all
	}
	for _, tc := range cases {
		msg, st := matchRegister(constFact{name: tc.name, val: tc.val, ok: true}, goTokens(tc.name), regs, db)
		if st != tc.want {
			t.Errorf("matchRegister(%s=%#x) = %v (%s), want %v", tc.name, tc.val, st, msg, tc.want)
			continue
		}
		if tc.sub != "" && !strings.Contains(msg, tc.sub) {
			t.Errorf("matchRegister(%s=%#x) = %q, want substring %q", tc.name, tc.val, msg, tc.sub)
		}
	}
	// No regs at all: unmatched.
	if _, st := matchRegister(constFact{name: "fooConfReg", val: 0x10, ok: true}, []string{"foo", "config"}, nil, db); st != statusUnmatched {
		t.Error("empty regs should be unmatched")
	}
}

func TestMatchFieldPos(t *testing.T) {
	fields := []field{
		{name: "mem_size", lo: 23, hi: 25, file: "foo_reg.h"},
		{name: "mem_size", lo: 16, hi: 18, file: "foo_reg.h"},
		{name: "en", lo: 0, hi: 0, file: "foo_reg.h"},
		{name: "mode", lo: 3, hi: 4, file: "foo_struct.h"},
		{name: "xpd_sar_force", lo: 27, hi: 28, file: "foo_reg.h"},
		{name: "foo_only", lo: 1, hi: 2, file: "foo_reg.h"},
	}
	toks := func(n string) []string { return goTokens(n) }
	check := func(c constFact, lo, hi int, want matchStatus, sub string) {
		t.Helper()
		msg, st := matchFieldPos(c, toks(c.name), fields, lo, hi)
		if st != want {
			t.Errorf("matchFieldPos(%s, %d, %d) = %v (%s), want %v", c.name, lo, hi, st, msg, want)
			return
		}
		if sub != "" && !strings.Contains(msg, sub) {
			t.Errorf("matchFieldPos(%s) = %q, want %q", c.name, msg, sub)
		}
	}
	// Shift and mask of a field that exists at two positions: one is compatible.
	check(constFact{name: "fooRxMemSizeSh", val: 23, ok: true}, 23, -1, statusOK, "")
	check(constFact{name: "fooRxMemSizeMsk", val: 0x7 << 23, ok: true}, 23, 25, statusOK, "")
	// Width mask starting at bit 0 compares widths only.
	check(constFact{name: "fooRxMemSizeMsk", val: 0x7, ok: true}, 0, 2, statusOK, "")
	// Single bit inside the field.
	check(constFact{name: "fooRxMemSizeBit", val: 1 << 24, ok: true}, 24, 24, statusOK, "")
	// Single bit outside any candidate: report both header positions.
	check(constFact{name: "fooRxMemSizeBit", val: 1 << 20, ok: true}, 20, 20, statusMismatch, "mem_size [25:23]")
	// Shift mismatch.
	check(constFact{name: "fooRxMemSizeSh", val: 24, ok: true}, 24, -1, statusMismatch, "header has mem_size")
	// Exact mask mismatch.
	check(constFact{name: "fooRxMemSizeMsk", val: 0x3 << 24, ok: true}, 24, 25, statusMismatch, "mem_size [18:16]")
	// Partial token match is left to manual review.
	check(constFact{name: "anaI2cSarForcePD", val: 1 << 18, ok: true}, 18, 18, statusUnmatched, "partial header match")
	// No candidate at all.
	check(constFact{name: "zzzUnknown", val: 1, ok: true}, 0, 0, statusUnmatched, "")
	// Single-token header field is never a candidate.
	check(constFact{name: "fooEn", val: 1, ok: true}, 0, 0, statusUnmatched, "")

	// More than four full matches: the list is truncated.
	var many []field
	for _, b := range []int{0, 8, 16, 24, 30} {
		many = append(many, field{name: "tick_sel", lo: b, hi: b, file: "foo_reg.h"})
	}
	msg, st := matchFieldPos(constFact{name: "fooTickSel", val: 1 << 5, ok: true}, []string{"foo", "tick", "select"}, many, 5, 5)
	if st != statusMismatch || !strings.Contains(msg, "more") {
		t.Errorf("truncated list: %v %q", st, msg)
	}
}

func TestMatchConst(t *testing.T) {
	db := testDB()
	regs := map[string]regDef{
		"FOO_CONF_REG": {name: "FOO_CONF_REG", off: 0x10, file: "foo_reg.h"},
	}
	fields := []field{
		{name: "mem_size", lo: 23, hi: 25, file: "foo_reg.h"},
		{name: "en", lo: 0, hi: 0, file: "foo_reg.h"},
		{name: "ck8m_wait", lo: 6, hi: 13, file: "foo_reg.h"},
		{name: "uart_clk_en", lo: 21, hi: 21, file: "foo_reg.h"},
	}
	cases := []struct {
		name string
		val  uint64
		want matchStatus
		sub  string
	}{
		{"fooConfReg", 0x10, statusOK, ""},
		{"fooConfReg", 0x18, statusMismatch, "FOO_CONF_REG = 0x10"},
		{"fooBase", 0x60000000, statusOK, ""},                    // block base address
		{"fooMemSizeSh", 23, statusOK, ""},                       // shift
		{"fooMemSizeSh", 40, statusMismatch, "mem_size"},         // shift outside the field
		{"fooMemSizeSh", 70, statusUnmatched, "value"},           // shift >= 64 is not a position
		{"fooMemSizeMsk", 0x7 << 23, statusOK, ""},               // mask
		{"fooMemSizeMsk", 0x5 << 23, statusUnmatched, "bit set"}, // non-contiguous
		{"fooMemSizeMsk", 0, statusOK, ""},                       // zero mask
		{"fooMemSizeBit", 1 << 24, statusOK, ""},                 // single bit
		{"fooMemSizeBit", 1 << 20, statusMismatch, "mem_size"},   // single bit outside
		{"fooMemSize", 0x7, statusUnmatched, "value"},            // plain value
		{"fooMemSizeBase", 1 << 23, statusUnmatched, "value"},    // "base" is not a flag
		{"fooOff", 0x18, statusUnmatched, "address"},             // address constant
		{"fooAddr", 0x18, statusUnmatched, "address"},
		{"fooOffset", 0x18, statusUnmatched, "address"},
		{"fooClkEn", 1 << 7, statusUnmatched, "clock gate"},    // ambiguous clk_en
		{"slC3Ck8mWaitSlpCycles", 4, statusUnmatched, "value"}, // value word
		{"fooUnknownBit", 1 << 3, statusUnmatched, ""},         // no candidate
	}
	for _, tc := range cases {
		c := constFact{name: tc.name, val: tc.val, ok: true}
		msg, st := matchConst(c, fields, regs, db)
		if st != tc.want {
			t.Errorf("matchConst(%s=%#x) = %v (%s), want %v", tc.name, tc.val, st, msg, tc.want)
			continue
		}
		if tc.sub != "" && !strings.Contains(msg, tc.sub) {
			t.Errorf("matchConst(%s=%#x) = %q, want substring %q", tc.name, tc.val, msg, tc.sub)
		}
	}
}

func TestCheckTableEndToEnd(t *testing.T) {
	root := fixtureIDF(t)
	resetChipDB()
	defer resetChipDB()

	dir := t.TempDir()
	// A table with one correct value, one wrong value, one alias and one
	// unevaluable constant.
	src := `package foo

// Sources: register/soc/foo_reg.h, register/soc/foo_struct.h,
// include/soc/reg_base.h.
const (
	fooConfReg    uintptr = 0x10
	fooMemSizeMsk uint32  = 0x7 << 23
	fooMemSizeSh  uint   = 24 // wrong: header is [25:23]
	fooRxConf0Reg uintptr = 0x20 // aliases FOO_ALT_REG
	fooModeMsk    uint32  = 0x3 << 3
	fooModeSh     uint   = 3
	fooGateMsk    uint32  = 0x3 << 5
	fooEn         uint32  = 1 << 0
	fooBadExpr    uint32  = fooConfReg + barBaz
	fooBase       uintptr = 0x60000000
)
`
	path := filepath.Join(dir, "foo_regs_esp32c3.go")
	writeTestFile(t, path, src)

	res := checkFiles(root, []string{path})
	if len(res) != 1 {
		t.Fatalf("results = %d", len(res))
	}
	r := res[0]
	if r.Mismatches != 1 {
		t.Errorf("mismatches = %d, details=%v", r.Mismatches, r.Details)
	}
	if len(r.Details) != 1 || !strings.Contains(r.Details[0], "fooMemSizeSh") {
		t.Errorf("details = %v", r.Details)
	}
	if r.Constants != 10 {
		t.Errorf("constants = %d", r.Constants)
	}
	if len(r.Unmatched) == 0 {
		t.Error("expected unmatched entries")
	}
	sum := r.Summary()
	if !strings.Contains(sum, "MISMATCH") || !strings.Contains(sum, "mismatches=1") {
		t.Errorf("summary = %q", sum)
	}
	if !strings.Contains(strings.Join(r.Headers, " "), "foo_reg.h") {
		t.Errorf("headers = %v", r.Headers)
	}

	// A non-chip file and a broken file go through checkFiles' error path.
	plain := filepath.Join(dir, "plain.go")
	writeTestFile(t, plain, "package foo\n")
	bad := filepath.Join(dir, "bad_regs_esp32c3.go")
	writeTestFile(t, bad, "package foo\n\nconst (\n")
	res = checkFiles(root, []string{plain, bad})
	if len(res) != 1 || res[0].Mismatches != 1 || !strings.Contains(res[0].Details[0], "parse error") {
		t.Fatalf("broken file results = %+v", res)
	}
	// Unknown chip directory surfaces as an idf error mismatch.
	other := filepath.Join(dir, "other_regs_esp32s3.go")
	writeTestFile(t, other, "package foo\n\nconst x = 1\n")
	res = checkFiles(root, []string{other})
	if len(res) != 1 || res[0].Mismatches != 1 || !strings.Contains(res[0].Details[0], "idf:") {
		t.Fatalf("missing chip results = %+v", res)
	}
}

func TestFindAndRun(t *testing.T) {
	root := fixtureIDF(t)
	resetChipDB()
	defer resetChipDB()

	repo := t.TempDir()
	writeTestFile(t, filepath.Join(repo, "pkg", "esp", "check.sh"), "#!/bin/sh\n")
	regs := filepath.Join(repo, "pkg", "esp", "foo", "foo_regs_esp32c3.go")
	writeTestFile(t, regs, `package foo

// register/soc/foo_reg.h
const (
	fooMemSizeMsk uint32 = 0x7 << 23
)
`)
	writeTestFile(t, filepath.Join(repo, "pkg", "esp", "foo", "foo_regs_esp32c3_test.go"), "package foo\n")
	writeTestFile(t, filepath.Join(repo, "pkg", "esp", "foo", "plain.go"), "package foo\n")

	got, err := findRegsFiles(filepath.Join(repo, "pkg", "esp"))
	if err != nil || len(got) != 1 || got[0] != regs {
		t.Fatalf("findRegsFiles = %v, %v", got, err)
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"foo_regs_esp32c3.go", true},
		{"foo_regs.go", true},
		{"foo_regs_esp32c3_test.go", false},
		{"plain.go", false},
	} {
		if isRegsFile(tc.name) != tc.want {
			t.Errorf("isRegsFile(%q) = %v, want %v", tc.name, !tc.want, tc.want)
		}
	}

	// findRepoRoot walks up from a subdirectory.
	oldWD, _ := os.Getwd()
	if err := os.Chdir(filepath.Join(repo, "pkg", "esp", "foo")); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWD)
	wantRoot, _ := filepath.EvalSymlinks(repo)
	if got, _ := filepath.EvalSymlinks(findRepoRoot()); got != wantRoot {
		t.Errorf("findRepoRoot = %q, want %q", got, wantRoot)
	}

	// findIDF prefers $ESP_IDF_DIR.
	t.Setenv("ESP_IDF_DIR", root)
	if got := findIDF(); got != root {
		t.Errorf("findIDF = %q, want %q", got, root)
	}
	t.Setenv("ESP_IDF_DIR", filepath.Join(root, "missing"))
	t.Setenv("IDF_PATH", "")
	t.Setenv("HOME", t.TempDir())
	if got := findIDF(); got != "" {
		t.Errorf("findIDF with no tree = %q", got)
	}

	// No IDF tree: skip with 0, or fail with -require.
	if code := run([]string{"-root", repo}); code != 0 {
		t.Errorf("run without IDF = %d, want 0", code)
	}
	if code := run([]string{"-root", repo, "-require"}); code != 1 {
		t.Errorf("run -require without IDF = %d, want 1", code)
	}
	// Bad flag.
	if code := run([]string{"-no-such-flag"}); code != 2 {
		t.Errorf("run bad flag = %d, want 2", code)
	}

	// Clean run over the repo table.
	if code := run([]string{"-root", repo, "-idf", root, "-v"}); code != 0 {
		t.Errorf("run clean = %d, want 0", code)
	}
	// A mismatching table exits 1.
	badTable := filepath.Join(t.TempDir(), "foo_regs_esp32c3.go")
	writeTestFile(t, badTable, "package foo\n\n// register/soc/foo_reg.h\nconst fooMemSizeMsk uint32 = 0x3 << 24\n")
	if code := run([]string{"-root", repo, "-idf", root, badTable}); code != 1 {
		t.Errorf("run mismatch = %d, want 1", code)
	}
	// findRegsFiles error: a missing directory.
	if _, err := findRegsFiles(filepath.Join(repo, "nope")); err == nil {
		t.Error("findRegsFiles on a missing dir should error")
	}
}

func TestRunRepoRootMissing(t *testing.T) {
	oldWD, _ := os.Getwd()
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWD)
	if code := run(nil); code != 2 {
		t.Errorf("run outside the repo = %d, want 2", code)
	}
}

func TestLoadChipDBCache(t *testing.T) {
	root := fixtureIDF(t)
	resetChipDB()
	defer resetChipDB()
	db1, err := loadChipDB(root, "esp32c3")
	if err != nil {
		t.Fatal(err)
	}
	db2, err := loadChipDB(root, "esp32c3")
	if err != nil {
		t.Fatal(err)
	}
	if db1 != db2 {
		t.Error("loadChipDB should return the cached DB")
	}
	if _, err := loadChipDB(root, "esp32h9"); err == nil {
		t.Error("loadChipDB on an unknown chip should error")
	}
}
