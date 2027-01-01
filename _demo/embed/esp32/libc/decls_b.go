package main

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/_demo/embed/cwrap"
)

// //go:linkname fdim C.fdim
// func fdim(x, y c.Double) c.Double

// //go:linkname fmax C.fmax
// func fmax(x, y c.Double) c.Double

// //go:linkname fmin C.fmin
// func fmin(x, y c.Double) c.Double

// //go:linkname fma C.fma
// func fma(x, y, z c.Double) c.Double

// // float32 variants
// //
// //go:linkname acosf C.acosf
// func acosf(x c.Float) c.Float

// //go:linkname asinf C.asinf
// func asinf(x c.Float) c.Float

// //go:linkname atanf C.atanf
// func atanf(x c.Float) c.Float

// //go:linkname atan2f C.atan2f
// func atan2f(y, x c.Float) c.Float

// //go:linkname cosf C.cosf
// func cosf(x c.Float) c.Float

// //go:linkname sinf C.sinf
// func sinf(x c.Float) c.Float

// //go:linkname tanf C.tanf
// func tanf(x c.Float) c.Float

// //go:linkname coshf C.coshf
// func coshf(x c.Float) c.Float

// //go:linkname sinhf C.sinhf
// func sinhf(x c.Float) c.Float

// //go:linkname tanhf C.tanhf
// func tanhf(x c.Float) c.Float

// //go:linkname expf C.expf
// func expf(x c.Float) c.Float

// //go:linkname frexpf C.frexpf
// func frexpf(value c.Float, exp *c.Int) c.Float

// //go:linkname ldexpf C.ldexpf
// func ldexpf(x c.Float, exp c.Int) c.Float

// //go:linkname logf C.logf
// func logf(x c.Float) c.Float

// //go:linkname log10f C.log10f
// func log10f(x c.Float) c.Float

// //go:linkname modff C.modff
// func modff(value c.Float, iptr *c.Float) c.Float

// //go:linkname powf C.powf
// func powf(x, y c.Float) c.Float

// //go:linkname sqrtf C.sqrtf
// func sqrtf(x c.Float) c.Float

// //go:linkname ceilf C.ceilf
// func ceilf(x c.Float) c.Float

// //go:linkname fabsf C.fabsf
// func fabsf(x c.Float) c.Float

// //go:linkname floorf C.floorf
// func floorf(x c.Float) c.Float

// //go:linkname fmodf C.fmodf
// func fmodf(x, y c.Float) c.Float

// //go:linkname erff C.erff
// func erff(x c.Float) c.Float

// //go:linkname erfcf C.erfcf
// func erfcf(x c.Float) c.Float

// //go:linkname gammaf C.gammaf
// func gammaf(x c.Float) c.Float

// //go:linkname hypotf C.hypotf
// func hypotf(x, y c.Float) c.Float

// //go:linkname isnanf C.isnanf
// func isnanf(x c.Float) c.Int

// //go:linkname isinff C.isinff
// func isinff(x c.Float) c.Int

// //go:linkname j0f C.j0f
// func j0f(x c.Float) c.Float

// //go:linkname j1f C.j1f
// func j1f(x c.Float) c.Float

// //go:linkname jnf C.jnf
// func jnf(n c.Int, x c.Float) c.Float

// //go:linkname lgammaf C.lgammaf
// func lgammaf(x c.Float) c.Float

// //go:linkname y0f C.y0f
// func y0f(x c.Float) c.Float

// //go:linkname y1f C.y1f
// func y1f(x c.Float) c.Float

// //go:linkname ynf C.ynf
// func ynf(n c.Int, x c.Float) c.Float

// //go:linkname acoshf C.acoshf
// func acoshf(x c.Float) c.Float

// //go:linkname asinhf C.asinhf
// func asinhf(x c.Float) c.Float

// //go:linkname atanhf C.atanhf
// func atanhf(x c.Float) c.Float

// //go:linkname cbrtf C.cbrtf
// func cbrtf(x c.Float) c.Float

// //go:linkname expm1f C.expm1f
// func expm1f(x c.Float) c.Float

// //go:linkname ilogbf C.ilogbf
// func ilogbf(x c.Float) c.Int

// //go:linkname log1pf C.log1pf
// func log1pf(x c.Float) c.Float

// //go:linkname logbf C.logbf
// func logbf(x c.Float) c.Float

// //go:linkname nextafterf C.nextafterf
// func nextafterf(x, y c.Float) c.Float

// //go:linkname remainderf C.remainderf
// func remainderf(x, y c.Float) c.Float

// //go:linkname scalbnf C.scalbnf
// func scalbnf(x c.Float, n c.Int) c.Float

// //go:linkname scalblnf C.scalblnf
// func scalblnf(x c.Float, n c.Long) c.Float

// //go:linkname nearbyintf C.nearbyintf
// func nearbyintf(x c.Float) c.Float

// //go:linkname rintf C.rintf
// func rintf(x c.Float) c.Float

// //go:linkname lrintf C.lrintf
// func lrintf(x c.Float) c.Long

// //go:linkname llrintf C.llrintf
// func llrintf(x c.Float) c.LongLong

// //go:linkname roundf C.roundf
// func roundf(x c.Float) c.Float

// //go:linkname lroundf C.lroundf
// func lroundf(x c.Float) c.Long

// //go:linkname llroundf C.llroundf
// func llroundf(x c.Float) c.LongLong

// //go:linkname truncf C.truncf
// func truncf(x c.Float) c.Float

// //go:linkname fdimf C.fdimf
// func fdimf(x, y c.Float) c.Float

// //go:linkname fmaxf C.fmaxf
// func fmaxf(x, y c.Float) c.Float

// //go:linkname fminf C.fminf
// func fminf(x, y c.Float) c.Float

// //go:linkname fmaf C.fmaf
// func fmaf(x, y, z c.Float) c.Float

//
// //go:linkname time C.time
// func time(t *c.ti) C.time_t

// //go:linkname localtime C.localtime
// func localtime(t *C.time_t) *C.tm

// //go:linkname gmtime C.gmtime
// func gmtime(t *C.time_t) *C.tm

// //go:linkname mktime C.mktime
// func mktime(t *C.tm) C.time_t

// //go:linkname strftime C.strftime
// func strftime(s *c.Char, max c.SizeT, format *c.Char, tm *C.tm) c.SizeT

// //go:linkname clock C.clock
// func clock() C.clock_t

// //go:linkname difftime C.difftime
// func difftime(time1, time0 C.time_t) c.Double

// //go:linkname asctime C.asctime
// func asctime(tm *C.tm) *c.Char

// //go:linkname ctime C.ctime
// func ctime(t *C.time_t) *c.Char

//
//go:linkname exit C.exit
func exit(status c.Int)

//go:linkname abort C.abort
func abort()

//go:linkname system C.system
func system(command *c.Char) c.Int

//go:linkname getenv C.getenv
func getenv(name *c.Char) *c.Char

//go:linkname setenv C.setenv
func setenv(name, value *c.Char, overwrite c.Int) c.Int

//go:linkname unsetenv C.unsetenv
func unsetenv(name *c.Char) c.Int

//go:linkname putenv C.putenv
func putenv(string *c.Char) c.Int

//go:linkname clearenv C.clearenv
func clearenv() c.Int

// //go:linkname getpid C.getpid
// func getpid() C.pid_t

// //go:linkname getppid C.getppid
// func getppid() C.pid_t

// //go:linkname fork C.fork
// func fork() C.pid_t

// //go:linkname vfork C.vfork
// func vfork() C.pid_t

//go:linkname execve C.execve
func execve(path *c.Char, argv **c.Char, envp **c.Char) c.Int

//go:linkname execv C.execv
func execv(path *c.Char, argv **c.Char) c.Int

//go:linkname execvp C.execvp
func execvp(file *c.Char, argv **c.Char) c.Int

//go:linkname execl C.execl
func execl(path *c.Char, arg0 *c.Char, __llgo_va_list ...any) c.Int

//go:linkname execlp C.execlp
func execlp(file *c.Char, arg0 *c.Char, __llgo_va_list ...any) c.Int

//go:linkname execle C.execle
func execle(path *c.Char, arg0 *c.Char, __llgo_va_list ...any) c.Int

// //go:linkname wait C.wait
// func wait(status *c.Int) C.piI_t

// //go:linkname waitpid C.waitpid
// func waitpid(pid C.pid_t, status *c.Int, options c.Int) C.piI_t

//
//go:linkname signal C.signal
func signal(sig c.Int, handler unsafe.Pointer) unsafe.Pointer

//go:linkname raise C.raise
func raise(sig c.Int) c.Int

// //go:linkname kill C.kill
// func kill(pid C.pid_t, sig c.Int) c.Int

// //go:linkname alarm C.alarm
// func alarm(seconds C.uint) C.uint

//go:linkname pause C.pause
func pause() c.Int

//
// //go:linkname opendir C.opendir
// func opendir(name *c.Char) *C.DIR

// //go:linkname readdir C.readdir
// func readdir(dirp *C.DIR) *C.dirent

// //go:linkname closedir C.closedir
// func closedir(dirp *C.DIR) c.Int

// //go:linkname rewinddir C.rewinddir
// func rewinddir(dirp *C.DIR)

// //go:linkname seekdir C.seekdir
// func seekdir(dirp *C.DIR, loc c.Long)

// //go:linkname telldir C.telldir
// func telldir(dirp *C.DIR) c.Long

//
//go:linkname open C.open
func open(path *c.Char, oflag c.Int, mode c.Int) c.Int

//go:linkname creat C.creat
func creat(path *c.Char, mode c.Int) c.Int

//go:linkname close C.close
func close(fd c.Int) c.Int

//go:linkname read C.read
func read(fd c.Int, buf unsafe.Pointer, count c.SizeT) c.SsizeT

//go:linkname write C.write
func write(fd c.Int, buf unsafe.Pointer, count c.SizeT) c.SsizeT

// //go:linkname lseek C.lseek
// func lseek(fd c.Int, offset C.off_t, whence c.Int) C.ofI_t

//go:linkname fsync C.fsync
func fsync(fd c.Int) c.Int

//go:linkname fdatasync C.fdatasync
func fdatasync(fd c.Int) c.Int

// //go:linkname ftruncate C.ftruncate
// func ftruncate(fd c.Int, length C.off_t) c.Int

//go:linkname dup C.dup
func dup(fd c.Int) c.Int

//go:linkname dup2 C.dup2
func dup2(oldfd, newfd c.Int) c.Int

//go:linkname pipe C.pipe
func pipe(fildes *[2]c.Int) c.Int

//go:linkname chdir C.chdir
func chdir(path *c.Char) c.Int

//go:linkname fchdir C.fchdir
func fchdir(fd c.Int) c.Int

//go:linkname getcwd C.getcwd
func getcwd(buf *c.Char, size c.SizeT) *c.Char

//go:linkname chmod C.chmod
func chmod(path *c.Char, mode c.Int) c.Int

//go:linkname fchmod C.fchmod
func fchmod(fd c.Int, mode c.Int) c.Int

// //go:linkname chown C.chown
// func chown(path *c.Char, owner C.uid_t, group C.gid_t) c.Int

// //go:linkname fchown C.fchown
// func fchown(fd c.Int, owner C.uid_t, group C.gid_t) c.Int

// //go:linkname lchown C.lchown
// func lchown(path *c.Char, owner C.uid_t, group C.gid_t) c.Int

//go:linkname link C.link
func link(oldpath, newpath *c.Char) c.Int

//go:linkname unlink C.unlink
func unlink(path *c.Char) c.Int

//go:linkname symlink C.symlink
func symlink(oldpath, newpath *c.Char) c.Int

//go:linkname readlink C.readlink
func readlink(path *c.Char, buf *c.Char, bufsiz c.SizeT) c.SsizeT

//go:linkname mkdir C.mkdir
func mkdir(path *c.Char, mode c.Int) c.Int

//go:linkname rmdir C.rmdir
func rmdir(path *c.Char) c.Int

// //go:linkname stat C.stat
// func stat(path *c.Char, buf *C.struct_stat) c.Int

// //go:linkname fstat C.fstat
// func fstat(fd c.Int, buf *C.struct_stat) c.Int

// //go:linkname lstat C.lstat
// func lstat(path *c.Char, buf *C.struct_stat) c.Int

//go:linkname access C.access
func access(path *c.Char, mode c.Int) c.Int

//go:linkname umask C.umask
func umask(mask c.Int) c.Int
