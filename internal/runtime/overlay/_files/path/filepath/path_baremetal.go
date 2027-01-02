//go:build llgo && baremetal

package filepath

import (
	"os"
	"strings"
)

func HasPrefix(p, prefix string) bool { return strings.HasPrefix(p, prefix) }

func splitList(path string) []string {
	if path == "" {
		return []string{}
	}
	return strings.Split(path, string(ListSeparator))
}

func abs(path string) (string, error) { return unixAbs(path) }

func join(elem []string) string {
	for i, e := range elem {
		if e != "" {
			return Clean(strings.Join(elem[i:], string(Separator)))
		}
	}
	return ""
}

func sameWord(a, b string) bool { return a == b }

var _ = os.ErrNotExist
