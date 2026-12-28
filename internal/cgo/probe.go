package cgo

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const preambleProbeSentinel = "__llgo_cgo_preamble_begin__"

// HeaderProbeRequest describes a request to resolve system or local C headers.
type HeaderProbeRequest struct {
	Target   *target.Spec
	Includes []string
	Preamble string
	CFLAGS   []string
	CPPFLAGS []string
	Symbols  []string
}

// HeaderProbeResult supplies C declarations discovered from headers.
type HeaderProbeResult struct {
	PreprocessedSource string
	Decls              *PreambleDecls
}

// HeaderProbe abstracts C header preprocessing (e.g. via clang -E) so unit
// tests can provide mock declarations without external subprocesses.
type HeaderProbe interface {
	Probe(ctx context.Context, req HeaderProbeRequest) (*HeaderProbeResult, error)
}

// ClangHeaderProbe invokes `clang -E -P -dD` for target system headers.
type ClangHeaderProbe struct {
	Native *toolchain.NativeToolchain
	Runner CommandRunner
	Dir    string
}

func (p *ClangHeaderProbe) Probe(ctx context.Context, req HeaderProbeRequest) (*HeaderProbeResult, error) {
	clangBin := "clang"
	var sdkPath, dir string
	var runner CommandRunner = ExecCommandRunner{}
	if p != nil {
		if p.Native != nil {
			if p.Native.Clang != "" {
				clangBin = p.Native.Clang
			}
			sdkPath = p.Native.SDKPath
		}
		if p.Runner != nil {
			runner = p.Runner
		}
		dir = p.Dir
	}

	args := []string{"-E", "-P", "-dD", "-x", "c"}
	if req.Target != nil && req.Target.Triple != "" {
		args = append(args, "--target="+req.Target.Triple)
	}
	if sdkPath != "" {
		args = append(args, "-isysroot", sdkPath)
	}
	args = append(append(append(args, req.CPPFLAGS...), req.CFLAGS...), "-")

	if _, isExec := runner.(ExecCommandRunner); isExec {
		var src strings.Builder
		for _, inc := range req.Includes {
			fmt.Fprintf(&src, "#include %s\n", inc)
		}
		if req.Preamble != "" {
			fmt.Fprintf(&src, "typedef int %s;\n", preambleProbeSentinel)
			src.WriteString(req.Preamble)
			src.WriteString("\n")
		}
		f, err := os.CreateTemp("", "llgo-cgo-probe-*.c")
		if err != nil {
			return nil, fmt.Errorf("clang header probe temp file: %w", err)
		}
		tmpPath := f.Name()
		defer os.Remove(tmpPath)
		if _, err := f.WriteString(src.String()); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		args[len(args)-1] = tmpPath
	}

	stdout, stderr, err := runner.Run(ctx, dir, nil, clangBin, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("clang header probe failed: %s", msg)
	}
	return &HeaderProbeResult{PreprocessedSource: string(stdout)}, nil
}

// splitPreprocessedPreamble separates probed header declarations from the
// preprocessed user preamble emitted after preambleProbeSentinel.
func splitPreprocessedPreamble(src string) (headers, preamble string, ok bool) {
	idx := strings.LastIndex(src, preambleProbeSentinel)
	if idx < 0 {
		return src, "", false
	}
	semi := strings.IndexByte(src[idx:], ';')
	if semi < 0 {
		return src, "", false
	}
	return src[:idx], src[idx+semi+1:], true
}

// parseProbedPreprocessed parses preprocessed header output returned by a
// HeaderProbe without polluting RawPreamble, HasNonTrivialCode, or Includes.
// Function bodies (such as static inline definitions in system headers) are
// skipped during lexing, and declarations are filtered to wanted symbols plus
// their transitive types.
func parseProbedPreprocessed(src string, wanted []string) *PreambleDecls {
	all := newPreambleDecls()
	cleaned := stripCCommentsAndJoinLines(src)
	var declLines []string
	for _, line := range strings.Split(cleaned, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") {
			parsePreprocessorLine(trimmed, all)
		} else {
			declLines = append(declLines, line)
		}
	}
	p := &cDeclParser{toks: lexProbedTokens(strings.Join(declLines, "\n")), out: all}
	p.parseAll()
	return filterProbedDecls(all, wanted)
}

func filterProbedDecls(all *PreambleDecls, wanted []string) *PreambleDecls {
	out := newPreambleDecls()
	if all == nil {
		return out
	}
	want := make(map[string]bool, len(wanted)*2)
	for _, s := range wanted {
		want[s] = true
		for _, pfx := range []string{"sizeof_", "struct_", "union_", "enum_"} {
			if rest, ok := strings.CutPrefix(s, pfx); ok {
				want[rest] = true
				for _, pfx2 := range []string{"struct_", "union_", "enum_"} {
					if rest2, ok2 := strings.CutPrefix(rest, pfx2); ok2 {
						want[rest2] = true
					}
				}
			}
		}
	}

	// Keep transitive type dependencies of any retained symbol.
	seenType := make(map[string]bool)
	var keepType func(ct CType)
	keepType = func(ct CType) {
		switch {
		case ct.IsStruct && ct.Tag != "":
			key := "struct:" + ct.Tag
			if seenType[key] {
				return
			}
			seenType[key] = true
			if sd, ok := all.Structs[ct.Tag]; ok {
				cp := *sd
				cp.Fields = slices.Clone(sd.Fields)
				out.Structs[ct.Tag] = &cp
				for _, f := range sd.Fields {
					keepType(f.Type)
				}
			}
		case ct.IsUnion && ct.Tag != "":
			key := "union:" + ct.Tag
			if seenType[key] {
				return
			}
			seenType[key] = true
			if ud, ok := all.Unions[ct.Tag]; ok {
				cp := *ud
				cp.Fields = slices.Clone(ud.Fields)
				out.Unions[ct.Tag] = &cp
				for _, f := range ud.Fields {
					keepType(f.Type)
				}
			}
		case ct.IsEnum && ct.Tag != "":
			if ed, ok := all.Enums[ct.Tag]; ok {
				cp := *ed
				cp.Order = slices.Clone(ed.Order)
				cp.Values = make(map[string]int64, len(ed.Values))
				for ek, ev := range ed.Values {
					cp.Values[ek] = ev
				}
				out.Enums[ct.Tag] = &cp
			}
		default:
			if ct.Base != "" && !seenType["td:"+ct.Base] {
				if td, ok := all.Typedefs[ct.Base]; ok {
					seenType["td:"+ct.Base] = true
					out.Typedefs[ct.Base] = td
					keepType(td)
				}
			}
		}
	}

	for name, fn := range all.Funcs {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *fn
		cp.Params = slices.Clone(fn.Params)
		// Probed declarations come from external headers and never synthesize
		// companion static wrappers in _llgo_cgo_preamble.c.
		cp.HasBody = false
		cp.IsStatic = false
		out.Funcs[name] = &cp
		if !cp.IsVoid {
			keepType(cp.Return)
		}
		for _, param := range cp.Params {
			keepType(param.Type)
		}
	}
	for name, v := range all.Vars {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *v
		out.Vars[name] = &cp
		keepType(cp.Type)
	}
	for name, c := range all.Consts {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *c
		out.Consts[name] = &cp
	}
	for name := range all.Typedefs {
		if len(want) == 0 || want[name] {
			keepType(CType{Base: name})
		}
	}
	for name := range all.Structs {
		if len(want) == 0 || want[name] {
			keepType(CType{IsStruct: true, Tag: name})
		}
	}
	for name := range all.Unions {
		if len(want) == 0 || want[name] {
			keepType(CType{IsUnion: true, Tag: name})
		}
	}
	for name := range all.Enums {
		if len(want) == 0 || want[name] {
			keepType(CType{IsEnum: true, Tag: name})
		}
	}
	return out
}

// lexProbedTokens tokenizes preprocessed header declarations while skipping
// function-body `{ ... }` blocks directly over raw bytes so huge static inline
// system headers do not allocate tokens for body statements.
func lexProbedTokens(src string) []string {
	var toks []string
	lastTok := ""
	expectTagBody := false
	for i := 0; i < len(src); {
		ch := src[i]
		if strings.IndexByte(" \t\r\n", ch) >= 0 {
			i++
			continue
		}
		if ch == '{' && lastTok == ")" && !expectTagBody {
			// Skip function body without tokenizing its statements.
			depth := 1
			var quote byte
			for i++; i < len(src) && depth > 0; i++ {
				c := src[i]
				if quote != 0 {
					if c == '\\' && i+1 < len(src) {
						i++
						continue
					}
					if c == quote {
						quote = 0
					}
					continue
				}
				switch c {
				case '"', '\'':
					quote = c
				case '{':
					depth++
				case '}':
					depth--
				}
			}
			toks = append(toks, "{", "}")
			lastTok = "}"
			continue
		}
		if ch == '"' || ch == '\'' {
			start := i
			for i++; i < len(src); i++ {
				if src[i] == '\\' && i+1 < len(src) {
					i++
					continue
				}
				if src[i] == ch {
					i++
					break
				}
			}
			t := src[start:i]
			toks = append(toks, t)
			lastTok = t
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, "...")
			lastTok = "..."
			i += 3
			continue
		}
		if isCIdentStart(ch) || (ch >= '0' && ch <= '9') {
			start := i
			for i++; i < len(src) && (isCIdentPart(src[i]) || (ch >= '0' && ch <= '9' && src[i] == '.')); i++ {
			}
			t := src[start:i]
			if t == "struct" || t == "union" || t == "enum" {
				expectTagBody = true
			}
			toks = append(toks, t)
			lastTok = t
			continue
		}
		t := string(ch)
		if t == "{" || t == ";" || t == "(" {
			if t != "(" || lastTok != "__attribute__" && lastTok != "__attribute" && lastTok != "__declspec" {
				if t == "{" || t == ";" {
					expectTagBody = false
				}
			}
		}
		toks = append(toks, t)
		lastTok = t
		i++
	}
	return toks
}
