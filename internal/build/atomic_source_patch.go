package build

import (
	"fmt"
	"go/ast"
	"reflect"
	"regexp"
	"strings"
)

// This is a complete runtime implementation selection, not permission to
// discard native ABI0 result bytes. Unknown/new entry groups fail closed.
func validateAtomicSourcePatchOwners(assembly []byte, declarations, bodies [][]byte, arch string, entries int) error {
	want := make(map[string]bool)
	text := regexp.MustCompile(`^TEXT\s+·([A-Za-z0-9_]+)\(SB\)\s*,`)
	for _, line := range strings.Split(string(assembly), "\n") {
		code := strings.TrimSpace(strings.SplitN(line, "//", 2)[0])
		count := 0
		for _, word := range strings.FieldsFunc(code, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ';'
		}) {
			if word == "TEXT" {
				count++
			}
		}
		match := text.FindStringSubmatch(code)
		if count > 1 || count == 1 && match == nil {
			return fmt.Errorf("unrecognized %s atomic TEXT owner %q", arch, code)
		}
		if match != nil {
			name := match[1]
			if !ast.IsExported(name) || want[name] {
				return fmt.Errorf("private/duplicate %s atomic owner %q", arch, name)
			}
			want[name] = true
		}
	}
	if len(want) != entries {
		return fmt.Errorf("%s atomic source has %d entries, want the reviewed complete %d", arch, len(want), entries)
	}
	original, err := sourcePatchFunctions(declarations)
	if err != nil {
		return err
	}
	replacements, err := sourcePatchFunctions(bodies)
	if err != nil {
		return err
	}
	for name := range want {
		declaration, body := original[name], replacements[name]
		if declaration == nil || declaration.Body != nil || body == nil || body.Body == nil ||
			len(body.Body.List) == 0 || body.Type.TypeParams.NumFields() != 0 {
			return fmt.Errorf("%s atomic %s lacks its original declaration and real replacement body", arch, name)
		}
		before, err := sourcePatchSignature(declaration.Type)
		if err != nil {
			return err
		}
		after, err := sourcePatchSignature(body.Type)
		if err != nil || !reflect.DeepEqual(before, after) {
			return fmt.Errorf("%s atomic %s replacement changed its exact signature", arch, name)
		}
	}
	for name := range replacements {
		if ast.IsExported(name) && !want[name] {
			return fmt.Errorf("unowned public %s atomic replacement %q", arch, name)
		}
	}
	return nil
}
