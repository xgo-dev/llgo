package goir

import (
	"fmt"
	gotypes "go/types"
	"path"
	"slices"
	"strings"
)

func isEmbedFSType(t gotypes.Type) bool {
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok || named == nil || named.Obj() == nil {
		return false
	}
	pkg := named.Obj().Pkg()
	return pkg != nil && pkg.Path() == "embed" && named.Obj().Name() == "FS"
}

func isEmbedStringType(t gotypes.Type) bool {
	b, ok := gotypes.Unalias(t).Underlying().(*gotypes.Basic)
	return ok && b.Kind() == gotypes.String
}

func isEmbedBytesType(t gotypes.Type) bool {
	sl, ok := gotypes.Unalias(t).Underlying().(*gotypes.Slice)
	if !ok {
		return false
	}
	b, ok := gotypes.Unalias(sl.Elem()).Underlying().(*gotypes.Basic)
	return ok && b.Kind() == gotypes.Uint8
}

func hasHiddenRelComponent(rel string) bool {
	for seg := range strings.SplitSeq(rel, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

// matchOneEmbedPattern reports whether expanded relative slash path filePath
// belongs to a //go:embed pattern following Go's embed rules (direct glob match
// or recursive walk under a matched directory, filtering dot/underscore entries
// strictly beneath the matched directory unless the pattern starts with "all:").
func matchOneEmbedPattern(pat, filePath string) bool {
	all := false
	if strings.HasPrefix(pat, "all:") {
		all = true
		pat = strings.TrimPrefix(pat, "all:")
	}
	cleaned := path.Clean(pat)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	if ok, err := path.Match(cleaned, filePath); err == nil && ok {
		return true
	}
	// Check every ancestor directory of filePath against cleaned.
	for i := 0; i < len(filePath); i++ {
		if filePath[i] != '/' {
			continue
		}
		dir := filePath[:i]
		if ok, err := path.Match(cleaned, dir); err == nil && ok {
			if all || !hasHiddenRelComponent(filePath[i+1:]) {
				return true
			}
		}
	}
	return false
}

func matchEmbedPatterns(pats []string, embedFiles map[string][]byte) []string {
	if len(pats) == 0 || len(embedFiles) == 0 {
		return nil
	}
	keys := make([]string, 0, len(embedFiles))
	for k := range embedFiles {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var matched []string
	seen := make(map[string]bool)
	for _, pat := range pats {
		for _, k := range keys {
			if seen[k] {
				continue
			}
			if matchOneEmbedPattern(pat, k) {
				seen[k] = true
				matched = append(matched, k)
			}
		}
	}
	slices.Sort(matched)
	return matched
}

func (b *pkgBuilder) populateEmbedGlobal(v *gotypes.Var, g *Global, pats []string) error {
	if len(pats) == 0 {
		return nil
	}
	matched := matchEmbedPatterns(pats, b.cfg.EmbedFiles)
	switch {
	case isEmbedFSType(v.Type()):
		for i, relPath := range matched {
			eb := EmbedBlob{
				Sym:    fmt.Sprintf("%s$embed$%d", g.Sym, i),
				Name:   relPath,
				VarSym: g.Sym,
			}
			eb.SetData(b.cfg.EmbedFiles[relPath])
			b.pkg.AddEmbed(eb)
		}
		return nil
	case isEmbedStringType(v.Type()), isEmbedBytesType(v.Type()):
		if len(matched) > 1 {
			return fmt.Errorf("invalid go:embed: multiple files for type %s (%s)", v.Type(), v.Name())
		}
		if len(matched) == 1 {
			data := b.cfg.EmbedFiles[matched[0]]
			g.SetData(data)
			eb := EmbedBlob{
				Sym:    g.Sym + "$embed$0",
				Name:   matched[0],
				VarSym: g.Sym,
			}
			eb.SetData(data)
			b.pkg.AddEmbed(eb)
			return nil
		}
		for i, pat := range pats {
			eb := EmbedBlob{
				Sym:    fmt.Sprintf("%s$embed$%d", g.Sym, i),
				Name:   pat,
				VarSym: g.Sym,
			}
			if data, ok := b.cfg.EmbedFiles[pat]; ok {
				g.SetData(data)
				eb.SetData(data)
			}
			b.pkg.AddEmbed(eb)
		}
		return nil
	default:
		return fmt.Errorf("invalid go:embed: cannot apply to var %s of type %s", v.Name(), v.Type())
	}
}
