package dag

import (
	"crypto/sha256"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
)

func evalSymlinksUncached(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return ""
	}
	if evalDir, err := filepath.EvalSymlinks(clean); err == nil && evalDir != "" {
		return filepath.Clean(evalDir)
	}
	return ""
}

func (d *Driver) evalSymlinksCached(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return ""
	}
	if d != nil {
		if v, ok := d.evalCache.Load(clean); ok {
			return v.(string)
		}
	}
	resolved := evalSymlinksUncached(clean)
	if d != nil {
		d.evalCache.Store(clean, resolved)
	}
	return resolved
}

func (d *Driver) buildNodeTrimPath(trimPath bool, node *packages.GraphNode, goTC *toolchain.GoToolchain) string {
	return buildNodeTrimPathWith(trimPath, node, goTC, d.evalSymlinksCached)
}

func buildNodeTrimPath(trimPath bool, node *packages.GraphNode, goTC *toolchain.GoToolchain) string {
	return buildNodeTrimPathWith(trimPath, node, goTC, evalSymlinksUncached)
}

func buildNodeTrimPathWith(
	trimPath bool,
	node *packages.GraphNode,
	goTC *toolchain.GoToolchain,
	evalSymlinks func(string) string,
) string {
	if !trimPath {
		return ""
	}
	var rules []string
	addRule := func(prefix, repl string) {
		prefix = filepath.Clean(strings.TrimSpace(prefix))
		if prefix == "" || prefix == "." {
			return
		}
		rule := prefix + "=>" + repl
		if !slices.Contains(rules, rule) {
			rules = append(rules, rule)
		}
	}
	if node != nil && node.Dir != "" {
		repl := node.PkgPath
		if repl == "command-line-arguments" {
			repl = ""
		}
		addRule(node.Dir, repl)
		if evalDir := evalSymlinks(node.Dir); evalDir != "" && evalDir != filepath.Clean(node.Dir) {
			addRule(evalDir, repl)
		}
	}
	if goTC != nil && goTC.GOROOT != "" {
		srcDir := filepath.Join(goTC.GOROOT, "src")
		addRule(srcDir, "")
		if evalSrc := evalSymlinks(srcDir); evalSrc != "" && evalSrc != filepath.Clean(srcDir) {
			addRule(evalSrc, "")
		}
	}
	return strings.Join(rules, ";")
}

func (d *Driver) clangFilePrefixMapFlags(trimPath bool, pkgPath, workDir string, cachedDirs ...string) []string {
	if !trimPath {
		return nil
	}
	repl := strings.TrimSpace(pkgPath)
	if repl == "" || repl == "command-line-arguments" {
		repl = "."
	}
	var flags []string
	addPrefix := func(dir string) {
		clean := filepath.Clean(strings.TrimSpace(dir))
		if clean == "" || clean == "." {
			return
		}
		flag := "-ffile-prefix-map=" + clean + "=" + repl
		if !slices.Contains(flags, flag) {
			flags = append(flags, flag)
		}
	}
	if strings.TrimSpace(workDir) != "" {
		addPrefix(workDir)
		if resolved := evalSymlinksUncached(workDir); resolved != "" && resolved != filepath.Clean(workDir) {
			addPrefix(resolved)
		}
	}
	for _, dir := range cachedDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		addPrefix(dir)
		if resolved := d.evalSymlinksCached(dir); resolved != "" && resolved != filepath.Clean(dir) {
			addPrefix(resolved)
		}
	}
	return flags
}

func computeL2CacheKey(
	srcDigest [32]byte,
	depHashes [][32]byte,
	trimPath bool,
	nodePkgPath, nodeDir string,
) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-l2-v5")
	writeLenStr(h, driverConfigRevision)
	h.Write(srcDigest[:])
	h.Write([]byte{boolByte(trimPath)})
	writeLenStr(h, nodePkgPath)
	writeLenStr(h, filepath.Clean(nodeDir))
	writeU64(h, uint64(len(depHashes)))
	for _, dh := range depHashes {
		h.Write(dh[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
