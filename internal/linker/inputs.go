package linker

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// ResolvedInput identifies one actual external input file consumed by a link
// Plan in exact linker command-line order, along with its SHA-256 content
// digest when readable on disk.
type ResolvedInput struct {
	Arg      string   // Original path or library token from the link Plan
	Path     string   // Resolved filesystem path (joined with WorkDir when relative)
	Digest   [32]byte // SHA-256 content digest of Path when Readable is true
	Readable bool     // True when Path resolved to an existing regular file and was hashed
	Explicit bool     // True when referenced as an explicit file path (not a -l / LIBPATH search)
}

// ResolveExternalInputs extracts ordered external file inputs referenced by p
// outside cfg.Inputs (such as -Wl,-force_load,<path>, -force_load <path>,
// -Wl,--whole-archive,<path>, /WHOLEARCHIVE:<path>, bare archive/object paths,
// and -l<name> / <name>.lib libraries resolved in explicit -L / /LIBPATH:
// directories) and computes their on-disk SHA-256 content digests.
func (p *Plan) ResolveExternalInputs() []ResolvedInput {
	if p == nil {
		return nil
	}
	args := p.DirectArgs
	if len(args) == 0 {
		args = p.Args
	}
	if len(args) == 0 {
		return nil
	}
	canonical := canonicalizeArgs(p, args)
	plat := effectivePlanPlatform(p, canonical)
	tokens := flattenLinkTokens(canonical, plat)

	explicitRem := make(map[string]int, len(p.explicitInputs))
	for _, ep := range p.explicitInputs {
		explicitRem[ep]++
	}
	consumeExplicit := func(tok string) bool {
		if n := explicitRem[tok]; n > 0 {
			explicitRem[tok] = n - 1
			return true
		}
		return false
	}

	searchDirs := collectSearchDirs(tokens, p.workDir, plat)
	isAr := isArchiverTool(p.Tool)

	var out []ResolvedInput
	addExplicitFile := func(arg string) {
		arg = strings.TrimSpace(arg)
		if arg == "" || arg == "\x00output" || arg == darwinNonGlobalStripPlaceholder || consumeExplicit(arg) {
			return
		}
		resolved := resolvePlanPath(p.workDir, arg)
		sum, ok := hashRegularFile(resolved)
		out = append(out, ResolvedInput{
			Arg:      arg,
			Path:     resolved,
			Digest:   sum,
			Readable: ok,
			Explicit: true,
		})
	}
	addFileList := func(arg string) {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			return
		}
		resolved := resolvePlanPath(p.workDir, arg)
		sum, ok := hashRegularFile(resolved)
		out = append(out, ResolvedInput{
			Arg:      arg,
			Path:     resolved,
			Digest:   sum,
			Readable: ok,
			Explicit: true,
		})
		if !ok {
			return
		}
		f, err := os.Open(resolved)
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			addExplicitFile(line)
		}
	}
	addSearchedLib := func(arg, name string, staticOnly bool) {
		if name == "" {
			return
		}
		if resolved, sum, ok := resolveLibraryInDirs(searchDirs, name, plat, staticOnly); ok {
			out = append(out, ResolvedInput{
				Arg:      arg,
				Path:     resolved,
				Digest:   sum,
				Readable: true,
				Explicit: false,
			})
		}
	}

	staticOnly := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "" || tok == "\x00output" {
			continue
		}
		if isAr && tok == "rcs" {
			continue
		}

		if plat == platformWindows {
			low := strings.ToLower(tok)
			switch {
			case strings.HasPrefix(low, "/wholearchive:") && len(tok) > len("/wholearchive:"):
				addExplicitFile(tok[len("/wholearchive:"):])
				continue
			case strings.HasPrefix(low, "-wholearchive:") && len(tok) > len("-wholearchive:"):
				addExplicitFile(tok[len("-wholearchive:"):])
				continue
			case strings.HasPrefix(low, "/def:") && len(tok) > len("/def:"):
				addExplicitFile(tok[len("/def:"):])
				continue
			case strings.HasPrefix(low, "-def:") && len(tok) > len("-def:"):
				addExplicitFile(tok[len("-def:"):])
				continue
			case strings.HasPrefix(low, "/defaultlib:") && len(tok) > len("/defaultlib:"):
				lib := tok[len("/defaultlib:"):]
				addWindowsLibToken(&out, p.workDir, searchDirs, tok, lib)
				continue
			case strings.HasPrefix(low, "-defaultlib:") && len(tok) > len("-defaultlib:"):
				lib := tok[len("-defaultlib:"):]
				addWindowsLibToken(&out, p.workDir, searchDirs, tok, lib)
				continue
			case strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "-"):
				continue
			default:
				if consumeExplicit(tok) {
					continue
				}
				addWindowsLibToken(&out, p.workDir, searchDirs, tok, tok)
				continue
			}
		}

		// Unix / Darwin / Wasm / Embedded linker tokens.
		switch tok {
		case "-Bstatic", "--static", "-dn", "-non_shared", "-static":
			staticOnly = true
			continue
		case "-Bdynamic", "--dynamic", "-dy", "-call_shared":
			staticOnly = false
			continue
		case "-sectcreate":
			if i+3 < len(tokens) {
				addExplicitFile(tokens[i+3])
				i += 3
			}
			continue
		case "-filelist":
			if i+1 < len(tokens) {
				i++
				addFileList(tokens[i])
			}
			continue
		case "-force_load", "-load_hidden",
			"-needed_library", "-weak_library", "-reexport_library",
			"-upward_library", "-lazy_library",
			"-exported_symbols_list", "-unexported_symbols_list",
			"-non_global_symbols_strip_list", "-non_global_symbols_no_strip_list",
			"--version-script", "--dynamic-list",
			"--retain-symbols-file", "--just-symbols":
			if i+1 < len(tokens) {
				i++
				addExplicitFile(tokens[i])
			}
			continue
		case "-l":
			if i+1 < len(tokens) {
				i++
				addSearchedLib("-l"+tokens[i], tokens[i], staticOnly)
			}
			continue
		}

		if skip := nonInputFlagArity(tok); skip > 0 {
			i += skip
			continue
		}

		if rest, ok := cutAnyPrefix(tok,
			"--version-script=", "--dynamic-list=",
			"--retain-symbols-file=", "--just-symbols=",
		); ok {
			addExplicitFile(rest)
			continue
		}

		if strings.HasPrefix(tok, "-l") && len(tok) > 2 {
			addSearchedLib(tok, tok[2:], staticOnly)
			continue
		}

		if strings.HasPrefix(tok, "-") {
			continue
		}

		addExplicitFile(tok)
	}
	return out
}

func addWindowsLibToken(out *[]ResolvedInput, workDir string, searchDirs []string, rawArg, target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	resolved := resolvePlanPath(workDir, target)
	if sum, ok := hashRegularFile(resolved); ok {
		*out = append(*out, ResolvedInput{
			Arg:      rawArg,
			Path:     resolved,
			Digest:   sum,
			Readable: true,
			Explicit: true,
		})
		return
	}
	if !strings.ContainsAny(target, `/\`) {
		names := []string{target}
		if !strings.HasSuffix(strings.ToLower(target), ".lib") {
			names = append(names, target+".lib")
		}
		for _, dir := range searchDirs {
			for _, name := range names {
				cand := filepath.Join(dir, name)
				if sum, ok := hashRegularFile(cand); ok {
					*out = append(*out, ResolvedInput{
						Arg:      rawArg,
						Path:     cand,
						Digest:   sum,
						Readable: true,
						Explicit: false,
					})
					return
				}
			}
		}
		// Standard system import libs (e.g. kernel32.lib, bcrypt.lib) resolved
		// via MSVC LIB env are not in explicit /LIBPATH: dirs.
		return
	}
	*out = append(*out, ResolvedInput{
		Arg:      rawArg,
		Path:     resolved,
		Readable: false,
		Explicit: true,
	})
}

func effectivePlanPlatform(p *Plan, args []string) platformFamily {
	if p.platform != platformLinux {
		return p.platform
	}
	lowTool := strings.ToLower(toolBaseName(p.Tool))
	if strings.Contains(lowTool, "lld-link") || strings.Contains(lowTool, "link.exe") {
		return platformWindows
	}
	for _, a := range args {
		if len(a) >= 5 && strings.EqualFold(a[:5], "/OUT:") {
			return platformWindows
		}
		if a == "-platform_version" || a == "-syslibroot" || a == "-framework" {
			return platformDarwin
		}
	}
	return p.platform
}

func flattenLinkTokens(args []string, plat platformFamily) []string {
	if plat == platformWindows {
		return args
	}
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "" || arg == "-Xlinker" {
			continue
		}
		if rest, ok := strings.CutPrefix(arg, "-Wl,"); ok {
			for _, part := range strings.Split(rest, ",") {
				if part != "" {
					out = append(out, part)
				}
			}
			continue
		}
		out = append(out, arg)
	}
	return out
}

func collectSearchDirs(tokens []string, workDir string, plat platformFamily) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = resolvePlanPath(workDir, d)
		if _, dup := seen[d]; dup {
			return
		}
		seen[d] = struct{}{}
		dirs = append(dirs, d)
	}
	if plat == platformWindows {
		for _, tok := range tokens {
			low := strings.ToLower(tok)
			if strings.HasPrefix(low, "/libpath:") && len(tok) > len("/libpath:") {
				add(tok[len("/libpath:"):])
			} else if strings.HasPrefix(low, "-libpath:") && len(tok) > len("-libpath:") {
				add(tok[len("-libpath:"):])
			}
		}
		return dirs
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case (tok == "-L" || tok == "--library-path") && i+1 < len(tokens):
			i++
			add(tokens[i])
		case strings.HasPrefix(tok, "-L") && len(tok) > 2:
			add(tok[2:])
		case strings.HasPrefix(tok, "--library-path="):
			add(strings.TrimPrefix(tok, "--library-path="))
		}
	}
	return dirs
}

func resolveLibraryInDirs(dirs []string, name string, plat platformFamily, staticOnly bool) (string, [32]byte, bool) {
	if len(dirs) == 0 || name == "" {
		return "", [32]byte{}, false
	}
	var candidates []string
	if exact, ok := strings.CutPrefix(name, ":"); ok {
		if exact == "" {
			return "", [32]byte{}, false
		}
		candidates = []string{exact}
	} else {
		switch plat {
		case platformDarwin:
			if strings.Contains(name, ".") {
				candidates = append(candidates, name)
			}
			if staticOnly {
				candidates = append(candidates, "lib"+name+".a")
			} else {
				candidates = append(candidates, "lib"+name+".dylib", "lib"+name+".tbd", "lib"+name+".a")
			}
		case platformWasm, platformEmbedded:
			candidates = []string{"lib" + name + ".a"}
		default:
			if staticOnly {
				candidates = []string{"lib" + name + ".a"}
			} else {
				candidates = []string{"lib" + name + ".so", "lib" + name + ".a"}
			}
		}
	}
	for _, dir := range dirs {
		for _, cand := range candidates {
			full := filepath.Join(dir, cand)
			if sum, ok := hashRegularFile(full); ok {
				return full, sum, true
			}
		}
	}
	return "", [32]byte{}, false
}

func nonInputFlagArity(tok string) int {
	switch tok {
	case "-platform_version":
		return 3
	case "-alias", "-segaddr", "-segprot":
		return 2
	case "-o", "-arch",
		"-syslibroot", "-isysroot", "--sysroot",
		"-install_name", "-soname", "--soname", "-h",
		"-rpath", "--rpath", "-R",
		"-u", "--undefined",
		"-e", "-entry", "--entry",
		"-m",
		"-T", "--script", "-dT", "--default-script",
		"-L", "--library-path", "-F", "-iframework",
		"-framework", "-weak_framework", "-reexport_framework",
		"-upward_framework", "-needed_framework", "-lazy_framework",
		"-cache_path_lto", "--thinlto-cache-dir",
		"-z", "-Map", "--Map",
		"-compatibility_version", "-current_version",
		"-target", "--target",
		"-exported_symbol", "-unexported_symbol", "-U",
		"-init", "-fini", "-bundle_loader",
		"-seg1addr", "-pagezero_size", "-stack_size",
		"-max_default_common_align", "-lto_library", "-object_path_lto", "-dependency_info",
		"-sdk_version", "-macos_version_min", "-ios_version_min",
		"-macosx_version_min", "-iphoneos_version_min", "-simulator_version_min",
		"-B", "-fuse-ld", "--ld-path":
		return 1
	default:
		return 0
	}
}

func cutAnyPrefix(s string, prefixes ...string) (string, bool) {
	for _, p := range prefixes {
		if rest, ok := strings.CutPrefix(s, p); ok {
			return rest, true
		}
	}
	return "", false
}

func resolvePlanPath(workDir, p string) string {
	if filepath.IsAbs(p) || workDir == "" {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(workDir, p))
}

func hashRegularFile(path string) ([32]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return [32]byte{}, false
	}
	sum, _, err := hashFile(path)
	if err != nil {
		return [32]byte{}, false
	}
	return sum, true
}
