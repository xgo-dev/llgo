package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

func isWasmBytealgFile(pkgPath string, spec *target.Spec, funcSyms []string) bool {
	if pkgPath != "internal/bytealg" || spec == nil || !spec.IsWasm() {
		return false
	}
	for _, sym := range funcSyms {
		switch sym {
		case "internal/bytealg.IndexByte",
			"internal/bytealg.IndexByteString",
			"internal/bytealg.Compare",
			"runtime.cmpstring",
			"runtime.memequal":
			return true
		}
	}
	return false
}

// emitWasmBytealgIR emits clean Wasm-compatible LLVM IR for unmodified GOROOT
// internal/bytealg/{indexbyte,compare,equal}_wasm.s whose Plan 9 Wasm assembly
// uses untyped Select across i64/i32 stack slots.
func emitWasmBytealgIR(triple string, funcSyms []string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n", triple)

	for _, sym := range funcSyms {
		switch sym {
		case "internal/bytealg.IndexByte":
			sb.WriteString(`define i64 @"internal/bytealg.IndexByte"({ ptr, i64, i64 } %b, i8 %c) #0 {
entry:
  %p = extractvalue { ptr, i64, i64 } %b, 0
  %n = extractvalue { ptr, i64, i64 } %b, 1
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %notfound, label %body
body:
  %ep = getelementptr i8, ptr %p, i64 %i
  %ch = load i8, ptr %ep, align 1
  %eq = icmp eq i8 %ch, %c
  br i1 %eq, label %found, label %cont
cont:
  %next = add i64 %i, 1
  br label %loop
found:
  ret i64 %i
notfound:
  ret i64 -1
}
`)
		case "internal/bytealg.IndexByteString":
			sb.WriteString(`define i64 @"internal/bytealg.IndexByteString"({ ptr, i64 } %s, i8 %c) #0 {
entry:
  %p = extractvalue { ptr, i64 } %s, 0
  %n = extractvalue { ptr, i64 } %s, 1
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %notfound, label %body
body:
  %ep = getelementptr i8, ptr %p, i64 %i
  %ch = load i8, ptr %ep, align 1
  %eq = icmp eq i8 %ch, %c
  br i1 %eq, label %found, label %cont
cont:
  %next = add i64 %i, 1
  br label %loop
found:
  ret i64 %i
notfound:
  ret i64 -1
}
`)
		case "internal/bytealg.Compare":
			sb.WriteString(`define i64 @"internal/bytealg.Compare"({ ptr, i64, i64 } %a, { ptr, i64, i64 } %b) #0 {
entry:
  %ap = extractvalue { ptr, i64, i64 } %a, 0
  %al = extractvalue { ptr, i64, i64 } %a, 1
  %bp = extractvalue { ptr, i64, i64 } %b, 0
  %bl = extractvalue { ptr, i64, i64 } %b, 1
  %aLess = icmp slt i64 %al, %bl
  %n = select i1 %aLess, i64 %al, i64 %bl
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %cmplen, label %body
body:
  %ae = getelementptr i8, ptr %ap, i64 %i
  %be = getelementptr i8, ptr %bp, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %diff
diff:
  %lt = icmp ult i8 %ac, %bc
  %dres = select i1 %lt, i64 -1, i64 1
  ret i64 %dres
cont:
  %next = add i64 %i, 1
  br label %loop
cmplen:
  %eqLen = icmp eq i64 %al, %bl
  br i1 %eqLen, label %same, label %lenDiff
same:
  ret i64 0
lenDiff:
  %lres = select i1 %aLess, i64 -1, i64 1
  ret i64 %lres
}
`)
		case "runtime.cmpstring":
			sb.WriteString(`define weak i64 @"runtime.cmpstring"({ ptr, i64 } %a, { ptr, i64 } %b) #0 {
entry:
  %ap = extractvalue { ptr, i64 } %a, 0
  %al = extractvalue { ptr, i64 } %a, 1
  %bp = extractvalue { ptr, i64 } %b, 0
  %bl = extractvalue { ptr, i64 } %b, 1
  %aLess = icmp slt i64 %al, %bl
  %n = select i1 %aLess, i64 %al, i64 %bl
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %cmplen, label %body
body:
  %ae = getelementptr i8, ptr %ap, i64 %i
  %be = getelementptr i8, ptr %bp, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %diff
diff:
  %lt = icmp ult i8 %ac, %bc
  %dres = select i1 %lt, i64 -1, i64 1
  ret i64 %dres
cont:
  %next = add i64 %i, 1
  br label %loop
cmplen:
  %eqLen = icmp eq i64 %al, %bl
  br i1 %eqLen, label %same, label %lenDiff
same:
  ret i64 0
lenDiff:
  %lres = select i1 %aLess, i64 -1, i64 1
  ret i64 %lres
}
`)
		case "runtime.memequal":
			sb.WriteString(`define weak i1 @"runtime.memequal"(ptr %a, ptr %b, i64 %n) #0 {
entry:
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp uge i64 %i, %n
  br i1 %done, label %yes, label %body
body:
  %ae = getelementptr i8, ptr %a, i64 %i
  %be = getelementptr i8, ptr %b, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %no
cont:
  %next = add i64 %i, 1
  br label %loop
yes:
  ret i1 true
no:
  ret i1 false
}
`)
		}
	}
	sb.WriteString("attributes #0 = { nounwind }\n")
	return sb.String()
}
