package directive

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/diag"
)

func parseLLGoDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	declByName map[string]ast.Node,
	scope PackageScope,
	add func(Directive),
	bag *diag.Bag,
) {
	body := strings.TrimPrefix(raw, "//llgo:")
	fields := strings.Fields(body)
	if len(fields) == 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "empty //llgo: directive",
		})
		return
	}
	name := fields[0]
	args := fields[1:]

	switch name {
	case "cdecl", "stdcall":
		kind := KindLLGoCdecl
		if name == "stdcall" {
			kind = KindLLGoStdcall
		}
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgo:%s takes no arguments", name),
			})
			return
		}
		d := Directive{
			Kind:   kind,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		if isAttached && !inBody && att.tok == token.TYPE {
			if ts, ok := att.node.(*ast.TypeSpec); ok {
				d.Target = ts
				d.LocalName = ts.Name.Name
				if !att.standalone {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0102",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, pos),
						Message:  fmt.Sprintf("//llgo:%s is valid only on standalone `type Name func(...)` declarations (not inside a parenthesized type group)", name),
					})
				}
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("//llgo:%s is valid only on standalone `type Name func(...)` or exported top-level function declarations", name),
				})
			}
		} else if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			if fn.Recv != nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("//llgo:%s cannot be applied to a method", name),
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgo:%s must immediately precede a standalone `type Name func(...)` or exported top-level function declaration", name),
			})
		}
		add(d)

	case "link":
		if inBody {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:link is only allowed at package top level",
			})
			return
		}
		if len(args) != 2 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:link requires exactly two arguments: `//llgo:link local target`",
			})
			return
		}
		d := Directive{
			Kind:      KindLLGoLink,
			prefix:    PrefixLLGo,
			Pos:       pos,
			Raw:       raw,
			LocalName: args[0],
			Target:    declByName[args[0]],
		}
		parseLinkTarget(fset, pos, args[1], scope, &d, bag)
		add(d)

	case "nonblocking":
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:nonblocking takes no arguments",
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoNonBlocking,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:nonblocking must immediately precede a function or method declaration",
			})
		}
		add(d)

	case "section":
		if len(args) != 1 || !isValidSectionName(args[0]) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:section requires exactly one valid section name argument: `//llgo:section <name>`",
			})
			return
		}
		d := Directive{
			Kind:    KindLLGoSection,
			prefix:  PrefixLLGo,
			Pos:     pos,
			Raw:     raw,
			Section: args[0],
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
		} else if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok && len(vs.Names) == 1 {
				d.Target = vs
				d.LocalName = vs.Names[0].Name
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//llgo:section must apply to a single package-level variable or function declaration",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:section must immediately precede a function or package-level var declaration",
			})
		}
		add(d)

	case "align":
		if len(args) != 1 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:align requires exactly one power-of-two byte alignment argument: `//llgo:align <N>`",
			})
			return
		}
		n, err := strconv.ParseInt(args[0], 10, 32)
		if err != nil || n < 1 || n > 65536 || n&(n-1) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("invalid //llgo:align value %q: must be a power of two between 1 and 65536", args[0]),
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoAlign,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
			Align:  int32(n),
		}
		if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok && len(vs.Names) == 1 {
				d.Target = vs
				d.LocalName = vs.Names[0].Name
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//llgo:align must apply to a single package-level variable declaration",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:align is only allowed on package-level var declarations",
			})
		}
		add(d)

	case "tls", "gls":
		// Disjoint namespace rule: tls and gls belong exclusively to //llgointernal:*.
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("//llgo:%s is invalid: %q belongs exclusively to the restricted //llgointernal:%s namespace (runtime and standard-library packages only)", name, name, name),
			FixHint:  fmt.Sprintf("use //llgointernal:%s inside a runtime or standard-library package", name),
		})

	case "export":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:export", "use `//export <name>`, `//go:wasmexport <name>`, or `//go:linkname <fn> C.<sym>` on a function with a body", add, bag)
	case "skip":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:skip", "use standard Go `//go:build` constraints", add, bag)
	case "skipall":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:skipall", "use standard Go `//go:build` constraints", add, bag)
	case "env":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:env", "use `//llgo:cdecl` / `//llgo:stdcall` or standard Go build configuration", add, bag)
	case "type":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:type", "use `//llgo:cdecl` or `//llgo:stdcall` on standalone named function types (`type T func(...)`)", add, bag)

	default:
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("unknown directive //llgo:%s", name),
		})
	}
}

func emitDeprecated(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	legacy string,
	replacement string,
	add func(Directive),
	bag *diag.Bag,
) {
	d := Directive{
		Kind:   KindDeprecated,
		prefix: PrefixLLGo,
		Pos:    pos,
		Raw:    raw,
	}
	if isAttached {
		d.Target = att.node
	}
	add(d)
	bag.Add(diag.Diagnostic{
		Code:     "LLGO0105",
		Severity: diag.SeverityError,
		Span:     spanFromPos(fset, pos),
		Message:  fmt.Sprintf("legacy directive %s is retired in LLGo NewGen (#3337): %s", legacy, replacement),
		FixHint:  replacement,
	})
}

func parseLLGoInternalDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	scope PackageScope,
	add func(Directive),
	bag *diag.Bag,
) {
	body := strings.TrimPrefix(raw, "//llgointernal:")
	fields := strings.Fields(body)
	if len(fields) == 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "empty //llgointernal: directive",
		})
		return
	}
	name := fields[0]
	args := fields[1:]

	switch name {
	case "tls", "gls":
		kind := KindLLGoInternalTLS
		if name == "gls" {
			kind = KindLLGoInternalGLS
		}
		d := Directive{
			Kind:   kind,
			prefix: PrefixLLGoInternal,
			Pos:    pos,
			Raw:    raw,
		}
		if !d.AllowedIn(scope) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is restricted to runtime and standard-library packages and is forbidden in user packages", name),
			})
		}
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s takes no arguments", name),
			})
			add(d)
			return
		}
		if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok {
				d.Target = vs
				if len(vs.Names) == 1 {
					d.LocalName = vs.Names[0].Name
				} else {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0102",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, pos),
						Message:  fmt.Sprintf("//llgointernal:%s must apply to a single package-level variable declaration", name),
					})
				}
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("//llgointernal:%s must immediately precede a package-level var declaration", name),
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is only allowed on package-level var declarations", name),
			})
		}
		add(d)

	case "cdecl", "stdcall", "link", "nonblocking", "section", "align":
		// Disjoint namespace rule: public directives must never use //llgointernal:*.
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("//llgointernal:%s is invalid: %q belongs exclusively to the public //llgo:%s namespace", name, name, name),
			FixHint:  fmt.Sprintf("use //llgo:%s instead", name),
		})

	default:
		if !scope.AllowsInternal() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is forbidden in user packages", name),
			})
		}
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("unknown directive //llgointernal:%s", name),
		})
	}
}

func parseExportDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	add func(Directive),
	bag *diag.Bag,
) {
	rest := strings.TrimSpace(strings.TrimPrefix(raw, "//export"))
	fields := strings.Fields(rest)
	if len(fields) != 1 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "//export requires exactly one symbol name: `//export <name>`",
		})
		return
	}
	d := Directive{
		Kind:       KindGoExport,
		prefix:     PrefixGo,
		Pos:        pos,
		Raw:        raw,
		LinkOrigin: LinkOriginC,
		LinkTarget: fields[0],
	}
	if isAttached && !inBody && att.isFunc {
		fn := att.node.(*ast.FuncDecl)
		d.Target = fn
		if fn.Name != nil {
			d.LocalName = fn.Name.Name
		}
		if fn.Recv != nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//export is only allowed on top-level functions (not methods)",
			})
		}
	} else {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0102",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "//export must immediately precede a top-level function declaration",
		})
	}
	add(d)
}

func parseLinkTarget(
	fset *token.FileSet,
	pos token.Pos,
	target string,
	scope PackageScope,
	d *Directive,
	bag *diag.Bag,
) {
	switch {
	case strings.HasPrefix(target, "C."):
		sym := strings.TrimPrefix(target, "C.")
		d.LinkOrigin = LinkOriginC
		d.LinkTarget = sym
		if sym == "" {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "empty C symbol name in link target `C.`",
			})
		}

	case strings.HasPrefix(target, "stdcall."):
		sym := strings.TrimPrefix(target, "stdcall.")
		d.LinkOrigin = LinkOriginStdcall
		d.LinkTarget = sym
		if sym == "" {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "empty stdcall symbol name in link target `stdcall.`",
			})
		}

	case strings.HasPrefix(target, "py."):
		d.LinkOrigin = LinkOriginPy
		d.LinkTarget = target
		rest := strings.TrimPrefix(target, "py.")
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || dot == len(rest)-1 || strings.Contains(rest, "..") {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("invalid Python link target %q: expected `py.<module>.<sym>`", target),
			})
		}

	case strings.HasPrefix(target, "llvm."):
		d.LinkOrigin = LinkOriginLLVM
		d.LinkTarget = target
		spec, err := parseLLVMIntrinsic(target)
		if err != nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  err.Error(),
			})
			return
		}
		d.LLVMIntrinsic = spec

	case strings.HasPrefix(target, "llgo."):
		d.LinkOrigin = LinkOriginLLGo
		d.LinkTarget = target
		op := strings.TrimPrefix(target, "llgo.")
		switch op {
		case "asm":
			d.Builtin = BuiltinAsm
		case "syscall":
			d.Builtin = BuiltinSyscall
		case "funcAddr", "funcPCABI0":
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0104",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("builtin %q belongs exclusively to the restricted `llgointernal.` namespace (disjoint from `llgo.`)", op),
				FixHint:  fmt.Sprintf("use `llgointernal.%s` inside a runtime or standard-library package", op),
			})
		default:
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("unknown public builtin link target %q (supported: llgo.asm, llgo.syscall)", target),
			})
		}

	case strings.HasPrefix(target, "llgointernal."):
		d.LinkOrigin = LinkOriginLLGoInternal
		d.LinkTarget = target
		op := strings.TrimPrefix(target, "llgointernal.")
		switch op {
		case "funcAddr":
			d.Builtin = BuiltinFuncAddr
		case "funcPCABI0":
			d.Builtin = BuiltinFuncPCABI0
		case "asm", "syscall":
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0104",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("builtin %q belongs exclusively to the public `llgo.` namespace (disjoint from `llgointernal.`)", op),
				FixHint:  fmt.Sprintf("use `llgo.%s` instead", op),
			})
		default:
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("unknown internal builtin link target %q (supported: llgointernal.funcAddr, llgointernal.funcPCABI0)", target),
			})
		}
		if !d.AllowedIn(scope) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("internal link target %q is restricted to runtime and standard-library packages and is forbidden in user packages", target),
			})
		}

	default:
		d.LinkOrigin = LinkOriginGo
		d.LinkTarget = target
	}
}

var knownLLVMImmArgs = map[string][]int{
	"llvm.ctlz":          {1},
	"llvm.cttz":          {1},
	"llvm.abs":           {1},
	"llvm.memcpy":        {3},
	"llvm.memcpy.inline": {3},
	"llvm.memmove":       {3},
	"llvm.memset":        {3},
	"llvm.memset.inline": {3},
	"llvm.prefetch":      {1, 2, 3},
}

func parseLLVMIntrinsic(fullName string) (*LLVMIntrinsicSpec, error) {
	if !strings.HasPrefix(fullName, "llvm.") || len(fullName) <= len("llvm.") {
		return nil, fmt.Errorf("invalid LLVM intrinsic name %q", fullName)
	}
	segs := strings.Split(fullName, ".")
	for _, seg := range segs {
		if seg == "" {
			return nil, fmt.Errorf("invalid LLVM intrinsic name %q: empty segment", fullName)
		}
		for i := range len(seg) {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return nil, fmt.Errorf("invalid character %q in LLVM intrinsic name %q", c, fullName)
			}
		}
	}

	end := len(segs)
	for end > 2 && isLLVMTypeOverloadSuffix(segs[end-1]) {
		end--
	}
	baseName := strings.Join(segs[:end], ".")
	return &LLVMIntrinsicSpec{
		FullName:  fullName,
		BaseName:  baseName,
		ImmArgIdx: slices.Clone(knownLLVMImmArgs[baseName]),
	}, nil
}

func isLLVMTypeOverloadSuffix(seg string) bool {
	if seg == "" {
		return false
	}
	switch seg {
	case "f16", "bf16", "f32", "f64", "f80", "f128", "ppcf128", "isVoid", "metadata", "token":
		return true
	}
	// Integer overload: i1, i8, i16, i32, i64, i128, ...
	if seg[0] == 'i' && len(seg) > 1 && isAllDigits(seg[1:]) {
		return true
	}
	// Pointer overload: p0, p0i8, p1, ...
	if seg[0] == 'p' && len(seg) > 1 && seg[1] >= '0' && seg[1] <= '9' {
		j := 1
		for j < len(seg) && seg[j] >= '0' && seg[j] <= '9' {
			j++
		}
		return j == len(seg) || isLLVMTypeOverloadSuffix(seg[j:])
	}
	// Vector overload: v4i32, v2f64, nxv4i32, ...
	s := seg
	if strings.HasPrefix(s, "nx") {
		s = s[2:]
	}
	if len(s) > 2 && (s[0] == 'v' || s[0] == 'a') && s[1] >= '0' && s[1] <= '9' {
		j := 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		return j < len(s) && isLLVMTypeOverloadSuffix(s[j:])
	}
	// Literal struct overload: sl_...s
	if strings.HasPrefix(seg, "sl_") && strings.HasSuffix(seg, "s") {
		return true
	}
	return false
}

func isValidSectionName(sec string) bool {
	if sec == "" {
		return false
	}
	for i := range len(sec) {
		c := sec[i]
		if c <= 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseEmbedPatterns parses Go //go:embed arguments supporting unquoted tokens,
// double-quoted Go strings, and raw backtick strings.
