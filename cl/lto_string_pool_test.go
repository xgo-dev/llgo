package cl_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Keep the IR driver independent of the Go LLVM bindings so the pass can also
// be tested directly: LLGO_LTO_PLUGIN=... go test cl/lto_string_pool_test.go.
func TestLTOPluginStringPool(t *testing.T) {
	plugin := os.Getenv("LLGO_LTO_PLUGIN")
	if plugin == "" {
		t.Skip("LLGO_LTO_PLUGIN is not set")
	}
	opt := "opt"
	if config := os.Getenv("LLVM_CONFIG"); config != "" {
		out, err := exec.Command(config, "--bindir").Output()
		if err != nil {
			t.Fatalf("find opt: %v", err)
		}
		opt = filepath.Join(strings.TrimSpace(string(out)), "opt")
	}

	runPass := func(t *testing.T, ir string) string {
		t.Helper()
		cmd := exec.Command(opt, "-load-pass-plugin="+plugin,
			"-passes=llgo-string-pool", "-verify-each", "-S", "-o", "-")
		cmd.Stdin = strings.NewReader(ir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run llgo-string-pool: %v\n%s\ninput:\n%s", err, out, ir)
		}
		return string(out)
	}

	t.Run("substring_exact_nul_align_funcinfo", func(t *testing.T) {
		ir := `
@.str.long = private unnamed_addr constant [13 x i8] c"hello-world!\00", align 16
@.str.suf = private unnamed_addr constant [7 x i8] c"world!\00", align 1
@.str.nul_prefix = private unnamed_addr constant [6 x i8] c"hello\00", align 1
@go.dup1 = private unnamed_addr constant [5 x i8] c"hello", align 1
@go.dup2 = private unnamed_addr constant [5 x i8] c"hello", align 1
@go.mid = private unnamed_addr constant [5 x i8] c"o-wor", align 1
@go.one = private unnamed_addr constant [1 x i8] c"w", align 1
@my_funcinfo_label = private unnamed_addr constant [4 x i8] c"ello", align 1
@"__llgo_funcinfo_strings$data" = private unnamed_addr constant [6 x i8] c"\00keep\00", align 1
@aligned_mid = private unnamed_addr constant [5 x i8] c"lo-wo", align 4

define ptr @use_all(i32 %k) {
entry:
  switch i32 %k, label %d [
    i32 0, label %l0
    i32 1, label %l1
    i32 2, label %l2
    i32 3, label %l3
    i32 4, label %l4
    i32 5, label %l5
    i32 6, label %l6
    i32 7, label %l7
    i32 8, label %l8
  ]
l0:
  ret ptr @.str.long
l1:
  ret ptr @.str.suf
l2:
  ret ptr @go.dup1
l3:
  ret ptr @go.dup2
l4:
  ret ptr @go.mid
l5:
  ret ptr @go.one
l6:
  ret ptr @"__llgo_funcinfo_strings$data"
l7:
  ret ptr @.str.nul_prefix
l8:
  ret ptr @my_funcinfo_label
d:
  %v = load i32, ptr @aligned_mid, align 4
  %p = inttoptr i32 %v to ptr
  ret ptr %p
}
`
		got := runPass(t, ir)
		for _, kept := range []string{
			"@.str.long =",
			"@.str.nul_prefix =",
			`@"__llgo_funcinfo_strings$data" =`,
			"@aligned_mid =",
		} {
			if !strings.Contains(got, kept) {
				t.Fatalf("expected global %q to survive:\n%s", kept, got)
			}
		}
		for _, absorbed := range []string{
			"@.str.suf =",
			"@go.dup1 =",
			"@go.dup2 =",
			"@go.mid =",
			"@go.one =",
			"@my_funcinfo_label =",
		} {
			if strings.Contains(got, absorbed) {
				t.Fatalf("expected global %q to be absorbed:\n%s", absorbed, got)
			}
		}
		if !strings.Contains(got, "ptr @.str.long, i64 6)") &&
			!strings.Contains(got, "ptr @.str.long, i64 0, i64 6)") {
			t.Fatalf("expected @.str.suf to rewrite to offset 6 of @.str.long:\n%s", got)
		}
	})

	t.Run("transitive_alignment_no_dangling_root", func(t *testing.T) {
		// @mid (align 4) is only read via a non-escaping align-1 load, so its
		// required alignment is 1 and it is absorbed into @root at offset 1.
		// @leaf (align 4, load align 4) matches @mid at offset 0, but offset 1
		// in @root is not 4-byte aligned, so @leaf MUST stay its own surviving
		// root rather than referencing the erased @mid.
		ir := `
@root = private unnamed_addr constant [5 x i8] c"Xabcd", align 16
@mid = private unnamed_addr constant [4 x i8] c"abcd", align 4
@leaf = private unnamed_addr constant [2 x i8] c"ab", align 4

define i16 @use_chain(ptr %out) {
  store ptr @root, ptr %out
  %b = load i8, ptr @mid, align 1
  %b16 = zext i8 %b to i16
  %v = load i16, ptr @leaf, align 4
  %r = add i16 %b16, %v
  ret i16 %r
}
`
		got := runPass(t, ir)
		if !strings.Contains(got, "@root =") {
			t.Fatalf("expected @root to survive:\n%s", got)
		}
		if strings.Contains(got, "@mid =") {
			t.Fatalf("expected non-escaping align-1 @mid to be absorbed into @root:\n%s", got)
		}
		if !strings.Contains(got, "@leaf =") {
			t.Fatalf("expected aligned @leaf to survive instead of dangling on erased @mid:\n%s", got)
		}
	})

	t.Run("escaping_aligned_global_preserved", func(t *testing.T) {
		// Globals with declared align > 1 whose pointer escapes (store, ret,
		// constant initializer, call arg) must preserve their declared alignment.
		ir := `
@host = private unnamed_addr constant [12 x i8] c"Xabcdefg1234", align 16
@esc_store = private unnamed_addr constant [4 x i8] c"abcd", align 4
@esc_ret = private unnamed_addr constant [4 x i8] c"bcde", align 4
@esc_init = private unnamed_addr constant [4 x i8] c"cdef", align 4
@esc_aligned_ok = private unnamed_addr constant [4 x i8] c"defg", align 4
@hdr = global { ptr, i64 } { ptr @esc_init, i64 4 }

define ptr @use_escaping(i1 %c, ptr %out) {
  store ptr @host, ptr %out
  store ptr @esc_store, ptr %out
  store ptr @esc_aligned_ok, ptr %out
  %p = select i1 %c, ptr @esc_ret, ptr @host
  ret ptr %p
}
`
		got := runPass(t, ir)
		for _, kept := range []string{"@host =", "@esc_store =", "@esc_ret =", "@esc_init ="} {
			if !strings.Contains(got, kept) {
				t.Fatalf("expected escaping aligned global %q to survive:\n%s", kept, got)
			}
		}
		if strings.Contains(got, "@esc_aligned_ok =") {
			t.Fatalf("expected escaping aligned global at 4-byte aligned offset 4 to be absorbed:\n%s", got)
		}
	})

	t.Run("alignment_via_select_phi_memcpy_param", func(t *testing.T) {
		ir := `
@host = private unnamed_addr constant [12 x i8] c"Xabcdefg1234", align 16
@via_select = private unnamed_addr constant [4 x i8] c"abcd", align 1
@via_phi = private unnamed_addr constant [4 x i8] c"efg1", align 1
@via_param = private unnamed_addr constant [4 x i8] c"bcde", align 1
@via_memcpy = private unnamed_addr constant [4 x i8] c"cdef", align 1
@aligned_ok = private unnamed_addr constant [4 x i8] c"defg", align 4

declare void @take_aligned(ptr align 4)
declare void @llvm.memcpy.p0.p0.i64(ptr, ptr, i64, i1)

define i32 @check_align(i1 %c, ptr %dst) {
entry:
  br i1 %c, label %left, label %right
left:
  br label %join
right:
  br label %join
join:
  %phi = phi ptr [ @via_phi, %left ], [ @host, %right ]
  %vp = load i32, ptr %phi, align 4
  %p = select i1 %c, ptr @via_select, ptr @host
  %v = load i32, ptr %p, align 4
  call void @take_aligned(ptr align 4 @via_param)
  call void @llvm.memcpy.p0.p0.i64(ptr align 4 %dst, ptr align 4 @via_memcpy, i64 4, i1 false)
  %v2 = load i32, ptr @aligned_ok, align 4
  %r0 = add i32 %v, %vp
  %r = add i32 %r0, %v2
  ret i32 %r
}
`
		got := runPass(t, ir)
		// Offsets in @host: via_select=1, via_param=2, via_memcpy=3, via_phi=5 (all unaligned for align 4).
		// aligned_ok ("defg") is at offset 4 in @host (align 16) and MUST be absorbed.
		for _, kept := range []string{"@host =", "@via_select =", "@via_phi =", "@via_param =", "@via_memcpy ="} {
			if !strings.Contains(got, kept) {
				t.Fatalf("expected %q to stay unabsorbed due to align 4 requirement:\n%s", kept, got)
			}
		}
		if strings.Contains(got, "@aligned_ok =") {
			t.Fatalf("expected @aligned_ok at 4-byte aligned offset 4 to be absorbed:\n%s", got)
		}
	})

	t.Run("exclusions_sections_addrspace_used_linkage", func(t *testing.T) {
		ir := `
@host = private unnamed_addr constant [10 x i8] c"abcdefghij", align 1
@no_unnamed = private constant [3 x i8] c"abc", align 1
@ext_const = linkonce_odr unnamed_addr constant [3 x i8] c"bcd", align 1
@mut_global = private unnamed_addr global [3 x i8] c"cde", align 1
@ext_init = private unnamed_addr externally_initialized constant [3 x i8] c"def", align 1
@used_str = private unnamed_addr constant [3 x i8] c"efg", align 1
@other_sec = private unnamed_addr constant [3 x i8] c"fgh", section ".rodata.custom", align 1
@as1_str = private unnamed_addr addrspace(1) constant [3 x i8] c"ghi", align 1
@llvm.compiler.used = appending global [1 x ptr] [ptr @used_str], section "llvm.metadata"

define ptr @use_excluded(i32 %k) {
  switch i32 %k, label %d [
    i32 0, label %l0
    i32 1, label %l1
    i32 2, label %l2
    i32 3, label %l3
    i32 4, label %l4
    i32 5, label %l5
    i32 6, label %l6
  ]
l0: ret ptr @host
l1: ret ptr @no_unnamed
l2: ret ptr @ext_const
l3: ret ptr @mut_global
l4: ret ptr @ext_init
l5: ret ptr @used_str
l6: ret ptr @other_sec
d:
  %p = addrspacecast ptr addrspace(1) @as1_str to ptr
  ret ptr %p
}
`
		got := runPass(t, ir)
		for _, kept := range []string{
			"@host =",
			"@no_unnamed =",
			"@ext_const =",
			"@mut_global =",
			"@ext_init =",
			"@used_str =",
			"@other_sec =",
			"@as1_str =",
		} {
			if !strings.Contains(got, kept) {
				t.Fatalf("expected excluded global %q to remain untouched:\n%s", kept, got)
			}
		}
	})

	t.Run("repetitive_large_buffers", func(t *testing.T) {
		ir := fmt.Sprintf(`
@big_zeros = private unnamed_addr constant [8192 x i8] zeroinitializer, align 1
@small_zeros = private unnamed_addr constant [16 x i8] zeroinitializer, align 1
@big_a = private unnamed_addr constant [4096 x i8] c"%s", align 1
@small_a = private unnamed_addr constant [8 x i8] c"aaaaaaaa", align 1

define ptr @use_rep(i32 %%k) {
  switch i32 %%k, label %%l3 [
    i32 0, label %%l0
    i32 1, label %%l1
    i32 2, label %%l2
  ]
l0: ret ptr @big_zeros
l1: ret ptr @small_zeros
l2: ret ptr @big_a
l3: ret ptr @small_a
}
`, strings.Repeat("a", 4096))
		got := runPass(t, ir)
		for _, kept := range []string{"@big_zeros =", "@big_a ="} {
			if !strings.Contains(got, kept) {
				t.Fatalf("expected root buffer %q to survive:\n%s", kept, got)
			}
		}
		if strings.Contains(got, "@small_zeros =") || strings.Contains(got, "@small_a =") {
			t.Fatalf("expected repetitive substrings to be absorbed:\n%s", got)
		}
	})
}
