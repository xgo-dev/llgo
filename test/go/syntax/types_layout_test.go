package syntax_test

import (
	"embed"
	"slices"
	"strings"
	"structs"
	"testing"
	"unsafe"
)

//go:embed testdata/embed.txt
var embeddedText string

//go:embed testdata/embed.txt
var embeddedBytes []byte

//go:embed testdata/embed.txt
var embeddedFS embed.FS

type hostRecord struct {
	_ structs.HostLayout
	a byte
	b int32
	c int64
}

type trailingZero struct {
	x int64
	z struct{}
}

type zeroAlignArray struct {
	a byte
	z [0]int64
	b byte
}

type baseEmbed struct {
	tag int
}

func (b baseEmbed) Tag() int      { return b.tag }
func (b *baseEmbed) Inc(d int)    { b.tag += d }
func (b baseEmbed) Label() string { return "base" }

type derivedEmbed struct {
	baseEmbed
	extra int
}

func (d derivedEmbed) Label() string { return "derived" }

type tagger interface {
	Tag() int
	Label() string
}

func TestTypesLayoutEmbedAndInitOrder(t *testing.T) {
	t.Run("init_order", func(t *testing.T) {
		want := []string{"a1", "a2", "b1"}
		if !slices.Equal(initOrder, want) {
			t.Fatalf("initOrder = %v, want %v", initOrder, want)
		}
	})

	t.Run("embed_directives", func(t *testing.T) {
		want := "llgo-embed-syntax-ok"
		if strings.TrimSpace(embeddedText) != want {
			t.Fatalf("embeddedText = %q, want %q", embeddedText, want)
		}
		if strings.TrimSpace(string(embeddedBytes)) != want {
			t.Fatalf("embeddedBytes = %q, want %q", string(embeddedBytes), want)
		}
		fsData, err := embeddedFS.ReadFile("testdata/embed.txt")
		if err != nil || strings.TrimSpace(string(fsData)) != want {
			t.Fatalf("embeddedFS.ReadFile = (%q, %v)", string(fsData), err)
		}
	})

	t.Run("host_layout_and_zero_size", func(t *testing.T) {
		if unsafe.Sizeof(struct{}{}) != 0 {
			t.Fatalf("sizeof(struct{}) = %d, want 0", unsafe.Sizeof(struct{}{}))
		}
		if unsafe.Sizeof(hostRecord{}) != 16 || unsafe.Alignof(hostRecord{}) != 8 {
			t.Fatalf("hostRecord size/align = (%d,%d), want (16,8)", unsafe.Sizeof(hostRecord{}), unsafe.Alignof(hostRecord{}))
		}
		if unsafe.Offsetof(hostRecord{}.a) != 0 || unsafe.Offsetof(hostRecord{}.b) != 4 || unsafe.Offsetof(hostRecord{}.c) != 8 {
			t.Fatalf("hostRecord offsets = (%d,%d,%d), want (0,4,8)",
				unsafe.Offsetof(hostRecord{}.a), unsafe.Offsetof(hostRecord{}.b), unsafe.Offsetof(hostRecord{}.c))
		}
		// Trailing zero-size field must receive in-object address padding.
		if unsafe.Sizeof(trailingZero{}) <= unsafe.Sizeof(int64(0)) {
			t.Fatalf("trailingZero size = %d, want > 8", unsafe.Sizeof(trailingZero{}))
		}
		if unsafe.Alignof(zeroAlignArray{}) != unsafe.Alignof(int64(0)) {
			t.Fatalf("zeroAlignArray align = %d, want %d", unsafe.Alignof(zeroAlignArray{}), unsafe.Alignof(int64(0)))
		}
	})

	t.Run("embedded_methods_type_switch_and_assertions", func(t *testing.T) {
		d := &derivedEmbed{baseEmbed: baseEmbed{tag: 10}, extra: 5}
		d.Inc(7)
		if d.Tag() != 17 || d.Label() != "derived" || d.baseEmbed.Label() != "base" {
			t.Fatalf("embedded methods = (%d,%s,%s)", d.Tag(), d.Label(), d.baseEmbed.Label())
		}

		var tg tagger = d
		if tg.Tag() != 17 || tg.Label() != "derived" {
			t.Fatalf("interface dispatch = (%d,%s)", tg.Tag(), tg.Label())
		}
		if got, ok := tg.(*derivedEmbed); !ok || got.extra != 5 {
			t.Fatalf("non-empty iface assertion failed: (%v,%v)", got, ok)
		}
		if _, ok := tg.(baseEmbed); ok {
			t.Fatalf("unexpected assertion success for baseEmbed")
		}

		classify := func(v any) string {
			switch x := v.(type) {
			case nil:
				return "nil"
			case int, int64:
				return "int-family"
			case string:
				return "str:" + x
			case tagger:
				return x.Label()
			default:
				return "other"
			}
		}
		if classify(nil) != "nil" || classify(int64(4)) != "int-family" ||
			classify("ok") != "str:ok" || classify(d) != "derived" || classify(3.14) != "other" {
			t.Fatalf("type switch mismatch")
		}
	})

	t.Run("directional_channels_and_3index_slice", func(t *testing.T) {
		raw := make(chan int, 2)
		var sendOnly chan<- int = raw
		var recvOnly <-chan int = raw
		sendOnly <- 41
		sendOnly <- 42
		if a, b := <-recvOnly, <-recvOnly; a != 41 || b != 42 {
			t.Fatalf("directional chan = (%d,%d)", a, b)
		}

		backing := []int{1, 2, 3, 4, 5}
		sub := backing[1:3:3]
		if len(sub) != 2 || cap(sub) != 2 {
			t.Fatalf("3-index slice len/cap = (%d,%d), want (2,2)", len(sub), cap(sub))
		}
		grown := append(sub, 99)
		if backing[3] != 4 || !slices.Equal(grown, []int{2, 3, 99}) {
			t.Fatalf("3-index slice append mutated backing: backing=%v grown=%v", backing, grown)
		}
	})
}
