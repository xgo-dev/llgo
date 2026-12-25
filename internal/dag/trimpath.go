package dag

import (
	"crypto/sha256"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
)

func buildNodeTrimPath(trimPath bool, node *packages.GraphNode, goTC *toolchain.GoToolchain) string {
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
		if evalDir, err := filepath.EvalSymlinks(node.Dir); err == nil && evalDir != "" && evalDir != node.Dir {
			addRule(evalDir, repl)
		}
	}
	if goTC != nil && goTC.GOROOT != "" {
		srcDir := filepath.Join(goTC.GOROOT, "src")
		addRule(srcDir, "")
		if evalSrc, err := filepath.EvalSymlinks(srcDir); err == nil && evalSrc != "" && evalSrc != srcDir {
			addRule(evalSrc, "")
		}
	}
	return strings.Join(rules, ";")
}

func computeL2CacheKey(
	srcDigest [32]byte,
	depHashes [][32]byte,
	trimPath bool,
	nodePkgPath, nodeDir string,
) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-l2-v4")
	writeLenStr(h, driverConfigRevision)
	h.Write(srcDigest[:])
	h.Write([]byte{boolByte(trimPath)})
	if trimPath {
		writeLenStr(h, nodePkgPath)
	} else {
		writeLenStr(h, filepath.Clean(nodeDir))
	}
	writeU64(h, uint64(len(depHashes)))
	for _, dh := range depHashes {
		h.Write(dh[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
