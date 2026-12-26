package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestGoEmbedVarSymPatternsAndErrors(t *testing.T) {
	// 1. Pattern matching (single file, missing file, directory expansion, all: prefix
	//    with dot/underscore entries, ../ traversal rejection) and blob-symbol uniqueness.
	const src = `package p

import "embed"

//go:embed data/a.txt
var textStr string

//go:embed data/a.txt
var textBytes []byte

//go:embed missing.txt
var missingStr string

//go:embed data
var dirFS embed.FS

//go:embed all:data
var allFS embed.FS

//go:embed ../escape.txt
var badPatFS embed.FS

func Keep() (string, []byte, string, embed.FS, embed.FS, embed.FS) {
	return textStr, textBytes, missingStr, dirFS, allFS, badPatFS
}
`
	files := map[string][]byte{
		"data/a.txt":        []byte("hello"),
		"data/.hidden.txt":  []byte("secret"),
		"data/_ignored.txt": []byte("under"),
		"data/sub/b.txt":    []byte("nested"),
		"escape.txt":        []byte("nope"),
	}
	pkg := buildGoIRPkg(t, "example.com/emb", src, files)

	var dirFiles, allFiles, badPatFiles []string
	var sawTextStr, sawTextBytes, sawMissingStr bool
	seenBlobSyms := make(map[string]bool)
	for i := range pkg.NumEmbeds() {
		eb := pkg.Embed(i)
		if eb.Sym == eb.VarSym {
			t.Fatalf("embed blob %q collides with VarSym %q", eb.Sym, eb.VarSym)
		}
		if seenBlobSyms[eb.Sym] {
			t.Fatalf("duplicate embed blob sym %q", eb.Sym)
		}
		seenBlobSyms[eb.Sym] = true
		switch eb.VarSym {
		case "example.com/emb.textStr":
			sawTextStr = true
			if eb.Name != "data/a.txt" || string(eb.DataCopy()) != "hello" {
				t.Fatalf("textStr embed = (%q, %q), want (data/a.txt, hello)", eb.Name, string(eb.DataCopy()))
			}
		case "example.com/emb.textBytes":
			sawTextBytes = true
			if eb.Name != "data/a.txt" || string(eb.DataCopy()) != "hello" {
				t.Fatalf("textBytes embed = (%q, %q), want (data/a.txt, hello)", eb.Name, string(eb.DataCopy()))
			}
		case "example.com/emb.missingStr":
			sawMissingStr = true
			if eb.Name != "missing.txt" || eb.DataLen() != 0 {
				t.Fatalf("missingStr embed = (%q, len=%d), want (missing.txt, len=0)", eb.Name, eb.DataLen())
			}
		case "example.com/emb.dirFS":
			dirFiles = append(dirFiles, eb.Name)
		case "example.com/emb.allFS":
			allFiles = append(allFiles, eb.Name)
		case "example.com/emb.badPatFS":
			badPatFiles = append(badPatFiles, eb.Name)
		}
	}
	if !sawTextStr || !sawTextBytes || !sawMissingStr {
		t.Fatalf("missing scalar embed blobs: textStr=%v textBytes=%v missingStr=%v", sawTextStr, sawTextBytes, sawMissingStr)
	}
	if strings.Join(dirFiles, ",") != "data/a.txt,data/sub/b.txt" {
		t.Fatalf("dirFS matched = %v, want [data/a.txt data/sub/b.txt]", dirFiles)
	}
	if strings.Join(allFiles, ",") != "data/.hidden.txt,data/_ignored.txt,data/a.txt,data/sub/b.txt" {
		t.Fatalf("allFS matched = %v, want all 4 files", allFiles)
	}
	if len(badPatFiles) != 0 {
		t.Fatalf("badPatFS (../escape.txt) must not match any files, got %v", badPatFiles)
	}

	// 2. Invalid //go:embed directives (multi-file into string/[]byte, unsupported var type).
	spec64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	multiFiles := map[string][]byte{
		"data/a.txt": []byte("a"),
		"data/b.txt": []byte("b"),
	}
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{
			name: "multi_string",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/*.txt\nvar s string\n",
			want: "multiple files",
		},
		{
			name: "multi_bytes",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/*.txt\nvar b []byte\n",
			want: "multiple files",
		},
		{
			name: "unsupported_type",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/a.txt\nvar n int\n",
			want: "cannot apply",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildRegressionPkg(t, spec64, "example.com/bad/"+tc.name, "go1.27", tc.src, multiFiles)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BuildPackage(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}
