package directive

import (
	"go/version"
	"runtime"
	"strings"
)

// hasLLGoOnEveryClause reports whether conds is non-empty and every OR-clause
// contains a positive `llgo` term (never `!llgo`).
func hasLLGoOnEveryClause(conds []string) bool {
	if len(conds) == 0 {
		return false
	}
	for _, clause := range conds {
		found := false
		for _, term := range strings.Split(clause, ",") {
			if term == "llgo" {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func matchCgoConstraints(conds []string, goos, goarch string) bool {
	if len(conds) == 0 {
		return true
	}
	for _, clause := range conds {
		if matchCgoClause(clause, goos, goarch) {
			return true
		}
	}
	return false
}

func matchCgoClause(clause, goos, goarch string) bool {
	for _, term := range strings.Split(clause, ",") {
		if term == "" {
			continue
		}
		neg := false
		if strings.HasPrefix(term, "!") {
			neg = true
			term = term[1:]
		}
		matched := matchTag(term, goos, goarch)
		if neg {
			matched = !matched
		}
		if !matched {
			return false
		}
	}
	return true
}

func hostGoLangVersion() string {
	v := runtime.Version()
	if strings.HasPrefix(v, "devel ") {
		if rest, ok := strings.CutPrefix(v, "devel "); ok {
			if idx := strings.IndexAny(rest, "- "); idx > 0 {
				v = rest[:idx]
			} else {
				v = rest
			}
		}
	}
	if lang := version.Lang(v); lang != "" {
		return lang
	}
	return "go1.27"
}

func matchTag(tag, goos, goarch string) bool {
	switch tag {
	case "llgo", "cgo":
		return true
	case "unix":
		return isUnixGOOS(goos)
	}
	if goos != "" && tag == goos {
		return true
	}
	if goarch != "" && tag == goarch {
		return true
	}
	if strings.HasPrefix(tag, "go1.") {
		minorStr := tag[4:]
		if len(minorStr) == 0 {
			return false
		}
		for i := range len(minorStr) {
			if minorStr[i] < '0' || minorStr[i] > '9' {
				return false
			}
		}
		if minorStr == "0" {
			return false
		}
		return version.IsValid(tag) && version.Compare(hostGoLangVersion(), tag) >= 0
	}
	return false
}

func isUnixGOOS(goos string) bool {
	switch goos {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd",
		"illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	}
	return false
}

// extractDarwinFramework extracts `<Name>` from a Darwin framework library path
// such as `/System/Library/Frameworks/Security.framework/Versions/A/Security`.
func extractDarwinFramework(libPath string) (string, bool) {
	const prefix = "/System/Library/Frameworks/"
	idx := strings.Index(libPath, prefix)
	if idx < 0 {
		return "", false
	}
	rest := libPath[idx+len(prefix):]
	fwEnd := strings.Index(rest, ".framework")
	if fwEnd <= 0 {
		return "", false
	}
	name := rest[:fwEnd]
	if strings.ContainsRune(name, '/') {
		return "", false
	}
	return name, true
}
