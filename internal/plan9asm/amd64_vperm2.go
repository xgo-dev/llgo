package plan9asm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/p9ir"
)

// parsedUsesAMD64VPerm2X128 reports whether any function in parsed contains an
// AVX/AVX2 VPERM2F128 or VPERM2I128 instruction.
func parsedUsesAMD64VPerm2X128(arch p9ir.Arch, parsed *p9ir.File) bool {
	if arch != p9ir.ArchAMD64 || parsed == nil {
		return false
	}
	for _, fn := range parsed.Funcs {
		for _, ins := range fn.Instrs {
			op := strings.ToUpper(string(ins.Op))
			if op == "VPERM2F128" || op == "VPERM2I128" {
				return true
			}
		}
	}
	return false
}

// fixAMD64VPerm2X128IR repairs a lane-selection mask bug in p9ir@v0.1.3's
// lowerVPerm2X128 (internal/x86/lower_vec.go), which emits
// `<i32 lo, i32 lo+4, i32 hi, i32 hi+4>` instead of selecting consecutive
// 64-bit lane pairs `<i32 2*lo, i32 2*lo+1, i32 2*hi, i32 2*hi+1>` for each
// 128-bit half.
//
// Only `shufflevector <4 x i64>` instructions emitted inside a `; s: VPERM2F128`
// or `; s: VPERM2I128` annotated instruction block are rewritten, leaving
// unrelated instructions with `<k, k+4, ...>` masks (such as VPUNPCKLQDQ and
// VPUNPCKHQDQ) untouched. When keepAnnotations is false, temporary `; s:`
// comments enabled solely for this pass are stripped cleanly.
func fixAMD64VPerm2X128IR(ir string, keepAnnotations bool) string {
	lines := strings.Split(ir, "\n")
	out := make([]string, 0, len(lines))
	inVPerm2 := false
	for _, line := range lines {
		if strings.HasPrefix(line, "  ; s: ") {
			src := strings.TrimSpace(strings.TrimPrefix(line, "  ; s: "))
			inVPerm2 = isVPerm2SourceLine(src)
			if keepAnnotations {
				out = append(out, line)
			}
			continue
		}
		if line == "}" || (!strings.HasPrefix(line, " ") && strings.HasSuffix(line, ":")) {
			inVPerm2 = false
		}
		if inVPerm2 && strings.Contains(line, "shufflevector <4 x i64>") {
			line = rewriteVPerm2ShuffleLine(line)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func isVPerm2SourceLine(src string) bool {
	fields := strings.Fields(src)
	if len(fields) == 0 {
		return false
	}
	op := strings.ToUpper(fields[0])
	return op == "VPERM2F128" || op == "VPERM2I128"
}

func rewriteVPerm2ShuffleLine(line string) string {
	const needle = "<4 x i32> <"
	idx := strings.Index(line, needle)
	if idx < 0 {
		return line
	}
	maskStart := idx + len(needle)
	maskEndRel := strings.IndexByte(line[maskStart:], '>')
	if maskEndRel < 0 {
		return line
	}
	maskEnd := maskStart + maskEndRel
	parts := strings.Split(line[maskStart:maskEnd], ",")
	if len(parts) != 4 {
		return line
	}
	var lanes [4]int
	for i, part := range parts {
		f := strings.Fields(strings.TrimSpace(part))
		if len(f) != 2 || f[0] != "i32" {
			return line
		}
		v, err := strconv.Atoi(f[1])
		if err != nil {
			return line
		}
		lanes[i] = v
	}
	// Broken p9ir emits <lo, lo+4, hi, hi+4> with lo, hi in [0..3].
	// Already-fixed p9ir emits <2*lo, 2*lo+1, 2*hi, 2*hi+1>, where lanes[1] != lanes[0]+4.
	lo, hi := lanes[0], lanes[2]
	if lo < 0 || lo > 3 || hi < 0 || hi > 3 || lanes[1] != lo+4 || lanes[3] != hi+4 {
		return line
	}
	fixed := fmt.Sprintf("i32 %d, i32 %d, i32 %d, i32 %d", 2*lo, 2*lo+1, 2*hi, 2*hi+1)
	return line[:maskStart] + fixed + line[maskEnd:]
}
