package main

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/_demo/embed/cwrap"
)

//
//go:linkname strlen C.strlen
func strlen(str *c.Char) c.SizeT

//go:linkname strcpy C.strcpy
func strcpy(dest, src *c.Char) *c.Char

//go:linkname strncpy C.strncpy
func strncpy(dest, src *c.Char, n c.SizeT) *c.Char

//go:linkname strcat C.strcat
func strcat(dest, src *c.Char) *c.Char

//go:linkname strncat C.strncat
func strncat(dest, src *c.Char, n c.SizeT) *c.Char

//go:linkname strcmp C.strcmp
func strcmp(s1, s2 *c.Char) c.Int

//go:linkname strncmp C.strncmp
func strncmp(s1, s2 *c.Char, n c.SizeT) c.Int

//go:linkname strchr C.strchr
func strchr(s *c.Char, c c.Int) *c.Char

//go:linkname strrchr C.strrchr
func strrchr(s *c.Char, c c.Int) *c.Char

//go:linkname strstr C.strstr
func strstr(haystack, needle *c.Char) *c.Char

//go:linkname strtok C.strtok
func strtok(str, delim *c.Char) *c.Char

//go:linkname strtok_r C.strtok_r
func strtok_r(str, delim *c.Char, saveptr **c.Char) *c.Char

//go:linkname strspn C.strspn
func strspn(s, accept *c.Char) c.SizeT

//go:linkname strcspn C.strcspn
func strcspn(s, reject *c.Char) c.SizeT

//go:linkname strdup C.strdup
func strdup(s *c.Char) *c.Char

//go:linkname strndup C.strndup
func strndup(s *c.Char, n c.SizeT) *c.Char

//go:linkname memcpy C.memcpy
func memcpy(dest, src unsafe.Pointer, n c.SizeT) unsafe.Pointer

//go:linkname memmove C.memmove
func memmove(dest, src unsafe.Pointer, n c.SizeT) unsafe.Pointer

//go:linkname memset C.memset
func memset(s unsafe.Pointer, c c.Int, n c.SizeT) unsafe.Pointer

//go:linkname memcmp C.memcmp
func memcmp(s1, s2 unsafe.Pointer, n c.SizeT) c.Int

//go:linkname memchr C.memchr
func memchr(s unsafe.Pointer, c c.Int, n c.SizeT) unsafe.Pointer

//go:linkname memrchr C.memrchr
func memrchr(s unsafe.Pointer, c c.Int, n c.SizeT) unsafe.Pointer

//go:linkname bcmp C.bcmp
func bcmp(s1, s2 unsafe.Pointer, n c.SizeT) c.Int

//go:linkname bcopy C.bcopy
func bcopy(src, dest unsafe.Pointer, n c.SizeT)

//go:linkname bzero C.bzero
func bzero(s unsafe.Pointer, n c.SizeT)

//go:linkname explicit_bzero C.explicit_bzero
func explicit_bzero(s unsafe.Pointer, n c.SizeT)

//go:linkname ffs C.ffs
func ffs(i c.Int) c.Int

//go:linkname ffsl C.ffsl
func ffsl(i c.Long) c.Int

//go:linkname ffsll C.ffsll
func ffsll(i c.LongLong) c.Int

//go:linkname fls C.fls
func fls(i c.Int) c.Int

//go:linkname flsl C.flsl
func flsl(i c.Long) c.Int

//go:linkname flsll C.flsll
func flsll(i c.LongLong) c.Int

//go:linkname index C.index
func index(s *c.Char, c c.Int) *c.Char

//go:linkname rindex C.rindex
func rindex(s *c.Char, c c.Int) *c.Char

//go:linkname strcasecmp C.strcasecmp
func strcasecmp(s1, s2 *c.Char) c.Int

//go:linkname strncasecmp C.strncasecmp
func strncasecmp(s1, s2 *c.Char, n c.SizeT) c.Int

//go:linkname strlcat C.strlcat
func strlcat(dst, src *c.Char, size c.SizeT) c.SizeT

//go:linkname strlcpy C.strlcpy
func strlcpy(dst, src *c.Char, size c.SizeT) c.SizeT

//go:linkname strsep C.strsep
func strsep(stringp **c.Char, delim *c.Char) *c.Char

//go:linkname strcoll C.strcoll
func strcoll(s1, s2 *c.Char) c.Int

//go:linkname strxfrm C.strxfrm
func strxfrm(dest, src *c.Char, n c.SizeT) c.SizeT

//go:linkname strerror C.strerror
func strerror(errnum c.Int) *c.Char

//go:linkname strerror_r C.strerror_r
func strerror_r(errnum c.Int, buf *c.Char, buflen c.SizeT) c.Int

//go:linkname strverscmp C.strverscmp
func strverscmp(s1, s2 *c.Char) c.Int

//
//go:linkname malloc C.malloc
func malloc(size c.SizeT) unsafe.Pointer

//go:linkname calloc C.calloc
func calloc(nmemb, size c.SizeT) unsafe.Pointer

//go:linkname realloc C.realloc
func realloc(ptr unsafe.Pointer, size c.SizeT) unsafe.Pointer

//go:linkname reallocarray C.reallocarray
func reallocarray(ptr unsafe.Pointer, nmemb, size c.SizeT) unsafe.Pointer

//go:linkname reallocf C.reallocf
func reallocf(ptr unsafe.Pointer, size c.SizeT) unsafe.Pointer

//go:linkname valloc C.valloc
func valloc(size c.SizeT) unsafe.Pointer

//go:linkname pvalloc C.pvalloc
func pvalloc(size c.SizeT) unsafe.Pointer

//go:linkname memalign C.memalign
func memalign(alignment, size c.SizeT) unsafe.Pointer

//go:linkname aligned_alloc C.aligned_alloc
func aligned_alloc(alignment, size c.SizeT) unsafe.Pointer

//go:linkname posix_memalign C.posix_memalign
func posix_memalign(memptr *unsafe.Pointer, alignment, size c.SizeT) c.Int

//go:linkname free C.free
func free(ptr unsafe.Pointer)

//go:linkname malloc_size C.malloc_size
func malloc_size(ptr unsafe.Pointer) c.SizeT

//go:linkname malloc_usable_size C.malloc_usable_size
func malloc_usable_size(ptr unsafe.Pointer) c.SizeT

//go:linkname malloc_stats C.malloc_stats
func malloc_stats()

//go:linkname malloc_info C.malloc_info
func malloc_info(options c.Int, stream c.FilePtr) c.Int

//go:linkname mallopt C.mallopt
func mallopt(param, value c.Int) c.Int

//
//go:linkname fopen C.fopen
func fopen(pathname, mode *c.Char) c.FilePtr

//go:linkname fdopen C.fdopen
func fdopen(fd c.Int, mode *c.Char) c.FilePtr

//go:linkname freopen C.freopen
func freopen(pathname, mode *c.Char, stream c.FilePtr) c.FilePtr

//go:linkname fclose C.fclose
func fclose(stream c.FilePtr) c.Int

//go:linkname fflush C.fflush
func fflush(stream c.FilePtr) c.Int

//go:linkname fseek C.fseek
func fseek(stream c.FilePtr, offset c.Long, whence c.Int) c.Int

//go:linkname ftell C.ftell
func ftell(stream c.FilePtr) c.Long

// //go:linkname fseeko C.fseeko
// func fseeko(stream c.FilePtr, offset C.off_t, whence c.Int) c.Int

// //go:linkname ftello C.ftello
// func ftello(stream c.FilePtr) C.off_t

//go:linkname rewind C.rewind
func rewind(stream c.FilePtr)

// //go:linkname fgetpos C.fgetpos
// func fgetpos(stream c.FilePtr, pos *C.fpos_t) c.Int

// //go:linkname fsetpos C.fsetpos
// func fsetpos(stream c.FilePtr, pos *C.fpos_t) c.Int

//go:linkname fread C.fread
func fread(ptr unsafe.Pointer, size, nmemb c.SizeT, stream c.FilePtr) c.SizeT

//go:linkname fwrite C.fwrite
func fwrite(ptr unsafe.Pointer, size, nmemb c.SizeT, stream c.FilePtr) c.SizeT

//go:linkname fgetc C.fgetc
func fgetc(stream c.FilePtr) c.Int

//go:linkname getc C.getc
func getc(stream c.FilePtr) c.Int

//go:linkname getchar C.getchar
func getchar() c.Int

//go:linkname ungetc C.ungetc
func ungetc(c c.Int, stream c.FilePtr) c.Int

//go:linkname fgets C.fgets
func fgets(s *c.Char, size c.Int, stream c.FilePtr) *c.Char

//go:linkname fputc C.fputc
func fputc(c c.Int, stream c.FilePtr) c.Int

//go:linkname putc C.putc
func putc(c c.Int, stream c.FilePtr) c.Int

//go:linkname putchar C.putchar
func putchar(c c.Int) c.Int

//go:linkname fputs C.fputs
func fputs(s *c.Char, stream c.FilePtr) c.Int

//go:linkname puts C.puts
func puts(s *c.Char) c.Int

//go:linkname printf C.printf
func printf(format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname fprintf C.fprintf
func fprintf(stream c.FilePtr, format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname sprintf C.sprintf
func sprintf(str, format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname snprintf C.snprintf
func snprintf(str *c.Char, size c.SizeT, format *c.Char, __llgo_va_list ...any) c.Int

// //go:linkname vprintf C.vprintf
// func vprintf(format *c.Char, ap C.va_list) c.Int

// //go:linkname vfprintf C.vfprintf
// func vfprintf(stream c.FilePtr, format *c.Char, ap C.va_list) c.Int

// //go:linkname vsprintf C.vsprintf
// func vsprintf(str, format *c.Char, ap C.va_list) c.Int

// //go:linkname vsnprintf C.vsnprintf
// func vsnprintf(str *c.Char, size c.SizeT, format *c.Char, ap C.va_list) c.Int

//go:linkname scanf C.scanf
func scanf(format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname fscanf C.fscanf
func fscanf(stream c.FilePtr, format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname sscanf C.sscanf
func sscanf(str, format *c.Char, __llgo_va_list ...any) c.Int

//go:linkname remove C.remove
func remove(pathname *c.Char) c.Int

//go:linkname rename C.rename
func rename(oldpath, newpath *c.Char) c.Int

//go:linkname tmpfile C.tmpfile
func tmpfile() c.FilePtr

//go:linkname tmpnam C.tmpnam
func tmpnam(s *c.Char) *c.Char

//go:linkname tempnam C.tempnam
func tempnam(dir, pfx *c.Char) *c.Char

//go:linkname fileno C.fileno
func fileno(stream c.FilePtr) c.Int

//go:linkname feof C.feof
func feof(stream c.FilePtr) c.Int

//go:linkname ferror C.ferror
func ferror(stream c.FilePtr) c.Int

//go:linkname clearerr C.clearerr
func clearerr(stream c.FilePtr)

//go:linkname perror C.perror
func perror(s *c.Char)

//go:linkname setvbuf C.setvbuf
func setvbuf(stream c.FilePtr, buf *c.Char, mode c.Int, size c.SizeT) c.Int

//go:linkname setbuf C.setbuf
func setbuf(stream c.FilePtr, buf *c.Char)

//go:linkname setbuffer C.setbuffer
func setbuffer(stream c.FilePtr, buf *c.Char, size c.SizeT)

//go:linkname setlinebuf C.setlinebuf
func setlinebuf(stream c.FilePtr)

//go:linkname fcloseall C.fcloseall
func fcloseall() c.Int

//go:linkname fmemopen C.fmemopen
func fmemopen(buf unsafe.Pointer, size c.SizeT, mode *c.Char) c.FilePtr

//go:linkname open_memstream C.open_memstream
func open_memstream(ptr **c.Char, sizeloc *c.SizeT) c.FilePtr

//go:linkname fpurge C.fpurge
func fpurge(stream c.FilePtr) c.Int

//go:linkname __fpurge C.__fpurge
func __fpurge(stream c.FilePtr) c.Int

//
// //go:linkname acos C.acos
// func acos(x c.Double) c.Double

// //go:linkname asin C.asin
// func asin(x c.Double) c.Double

// //go:linkname atan C.atan
// func atan(x c.Double) c.Double

// //go:linkname atan2 C.atan2
// func atan2(y, x c.Double) c.Double

// //go:linkname cos C.cos
// func cos(x c.Double) c.Double

// //go:linkname sin C.sin
// func sin(x c.Double) c.Double

// //go:linkname tan C.tan
// func tan(x c.Double) c.Double

// //go:linkname cosh C.cosh
// func cosh(x c.Double) c.Double

// //go:linkname sinh C.sinh
// func sinh(x c.Double) c.Double

// //go:linkname tanh C.tanh
// func tanh(x c.Double) c.Double

// //go:linkname exp C.exp
// func exp(x c.Double) c.Double

// //go:linkname frexp C.frexp
// func frexp(value c.Double, exp *c.Int) c.Double

// //go:linkname ldexp C.ldexp
// func ldexp(x c.Double, exp c.Int) c.Double

// //go:linkname log C.log
// func log(x c.Double) c.Double

// //go:linkname log10 C.log10
// func log10(x c.Double) c.Double

// //go:linkname modf C.modf
// func modf(value c.Double, iptr *c.Double) c.Double

// //go:linkname pow C.pow
// func pow(x, y c.Double) c.Double

// //go:linkname sqrt C.sqrt
// func sqrt(x c.Double) c.Double

// //go:linkname ceil C.ceil
// func ceil(x c.Double) c.Double

// //go:linkname fabs C.fabs
// func fabs(x c.Double) c.Double

// //go:linkname floor C.floor
// func floor(x c.Double) c.Double

// //go:linkname fmod C.fmod
// func fmod(x, y c.Double) c.Double

// //go:linkname erf C.erf
// func erf(x c.Double) c.Double

// //go:linkname erfc C.erfc
// func erfc(x c.Double) c.Double

// //go:linkname gamma C.gamma
// func gamma(x c.Double) c.Double

// //go:linkname hypot C.hypot
// func hypot(x, y c.Double) c.Double

// //go:linkname isnan C.isnan
// func isnan(x c.Double) c.Int

// //go:linkname isinf C.isinf
// func isinf(x c.Double) c.Int

// //go:linkname j0 C.j0
// func j0(x c.Double) c.Double

// //go:linkname j1 C.j1
// func j1(x c.Double) c.Double

// //go:linkname jn C.jn
// func jn(n c.Int, x c.Double) c.Double

// //go:linkname lgamma C.lgamma
// func lgamma(x c.Double) c.Double

// //go:linkname y0 C.y0
// func y0(x c.Double) c.Double

// //go:linkname y1 C.y1
// func y1(x c.Double) c.Double

// //go:linkname yn C.yn
// func yn(n c.Int, x c.Double) c.Double

// //go:linkname acosh C.acosh
// func acosh(x c.Double) c.Double

// //go:linkname asinh C.asinh
// func asinh(x c.Double) c.Double

// //go:linkname atanh C.atanh
// func atanh(x c.Double) c.Double

// //go:linkname cbrt C.cbrt
// func cbrt(x c.Double) c.Double

// //go:linkname expm1 C.expm1
// func expm1(x c.Double) c.Double

// //go:linkname ilogb C.ilogb
// func ilogb(x c.Double) c.Int

// //go:linkname log1p C.log1p
// func log1p(x c.Double) c.Double

// //go:linkname logb C.logb
// func logb(x c.Double) c.Double

// //go:linkname nextafter C.nextafter
// func nextafter(x, y c.Double) c.Double

// //go:linkname remainder C.remainder
// func remainder(x, y c.Double) c.Double

// //go:linkname scalbn C.scalbn
// func scalbn(x c.Double, n c.Int) c.Double

// //go:linkname scalbln C.scalbln
// func scalbln(x c.Double, n c.Long) c.Double

// //go:linkname nearbyint C.nearbyint
// func nearbyint(x c.Double) c.Double

// //go:linkname rint C.rint
// func rint(x c.Double) c.Double

// //go:linkname lrint C.lrint
// func lrint(x c.Double) c.Long

// //go:linkname llrint C.llrint
// func llrint(x c.Double) c.LongLong

// //go:linkname round C.round
// func round(x c.Double) c.Double

// //go:linkname lround C.lround
// func lround(x c.Double) c.Long

// //go:linkname llround C.llround
// func llround(x c.Double) c.LongLong

// //go:linkname trunc C.trunc
// func trunc(x c.Double) c.Double
