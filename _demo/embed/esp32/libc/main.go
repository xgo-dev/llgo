package main

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/_demo/embed/cwrap"
	"github.com/xgo-dev/llgo/_demo/embed/esp32/watchdog"
)

func testStringFunctions() {
	println("Testing string functions...")

	// Test strlen
	s := c.Str("Hello, World!")
	// FIXME: defer
	// defer c.Free(unsafe.Pointer(s))
	if strlen(s) != 13 {
		println("FAIL: strlen")
	} else {
		println("PASS: strlen")
	}

	// Test strcpy
	dest := make([]byte, 20)
	strcpy((*c.Char)(unsafe.Pointer(&dest[0])), s)
	if c.GoString((*c.Char)(unsafe.Pointer(&dest[0]))) != "Hello, World!" {
		println("FAIL: strcpy")
	} else {
		println("PASS: strcpy")
	}

	// Test strcmp
	s1 := c.Str("abc")
	s2 := c.Str("abc")
	s3 := c.Str("abd")
	// defer c.Free(unsafe.Pointer(s1))
	// defer c.Free(unsafe.Pointer(s2))
	// defer c.Free(unsafe.Pointer(s3))
	if strcmp(s1, s2) != 0 {
		println("FAIL: strcmp (equal)")
	} else if strcmp(s1, s3) >= 0 {
		println("FAIL: strcmp (less than)")
	} else {
		println("PASS: strcmp")
	}
}

func testMemoryFunctions() {
	println("Testing memory functions...")

	// Test malloc/free
	ptr := malloc(100)
	if ptr == nil {
		println("FAIL: malloc")
	} else {
		println("PASS: malloc")
		free(ptr)
	}

	// Test memcpy
	src := []byte("Hello")
	dest := make([]byte, 10)
	memcpy(unsafe.Pointer(&dest[0]), unsafe.Pointer(&src[0]), 5)
	if string(dest[:5]) != "Hello" {
		println("FAIL: memcpy")
	} else {
		println("PASS: memcpy")
	}

	// Test memset
	memset(unsafe.Pointer(&dest[0]), 'A', 5)
	if string(dest[:5]) != "AAAAA" {
		println("FAIL: memset")
	} else {
		println("PASS: memset")
	}
}

// func testMathFunctions() {
// 	println("Testing math functions...")

// 	// Test abs
// 	if c.ab(-5) != 5 || abs(5) != 5 {
// 		println("FAIL: abs")
// 	} else {
// 		println("PASS: abs")
// 	}

// 	// Test atoi
// 	s := c.Str("12345")
// 	defer c.Free(unsafe.Pointer(s))
// 	if c.Atoi(s) != 12345 {
// 		println("FAIL: atoi")
// 	} else {
// 		println("PASS: atoi")
// 	}

// }

func testIOFunctions() {
	println("Testing I/O functions...")

	// Test fopen/fclose
	filename := c.Str("test.txt")
	// defer c.Free(unsafe.Pointer(filename))
	mode := c.Str("w")
	// defer c.Free(unsafe.Pointer(mode))
	file := fopen(filename, mode)
	if file == nil {
		println("FAIL: fopen")
	} else {
		println("PASS: fopen")
		if fclose(file) != 0 {
			println("FAIL: fclose")
		} else {
			println("PASS: fclose")
		}
	}

	// Test printf
	format := c.Str("Test: %d\n")
	// defer c.Free(unsafe.Pointer(format))
	if printf(format, 42) < 0 {
		println("FAIL: printf")
	} else {
		println("PASS: printf")
	}
}

// func testTimeFunctions() {
// 	println("Testing time functions...")

// 	// Test time
// 	t := time(nil)
// 	if t == 0 {
// 		println("FAIL: time")
// 	} else {
// 		println("PASS: time")
// 	}

// 	// Test localtime
// 	tm := localtime(&t)
// 	if tm == nil {
// 		println("FAIL: localtime")
// 	} else {
// 		println("PASS: localtime")
// 	}
// }

// func testProcessFunctions() {
// 	println("Testing process functions...")

// 	// Test getpid
// 	pid := getpid()
// 	if pid <= 0 {
// 		println("FAIL: getpid")
// 	} else {
// 		println("PASS: getpid")
// 	}

// 	// Test getenv
// 	env := c.Str("PATH")
// 	defer c.Free(unsafe.Pointer(env))
// 	path := getenv(env)
// 	if path == nil {
// 		println("FAIL: getenv")
// 	} else {
// 		println("PASS: getenv")
// 	}
// }

// func testDirectoryFunctions() {
// 	println("Testing directory functions...")

// 	// Test opendir/closedir
// 	dirname := c.Str(".")
// 	defer c.Free(unsafe.Pointer(dirname))
// 	dir := opendir(dirname)
// 	if dir == nil {
// 		println("FAIL: opendir")
// 	} else {
// 		println("PASS: opendir")
// 		if closedir(dir) != 0 {
// 			println("FAIL: closedir")
// 		} else {
// 			println("PASS: closedir")
// 		}
// 	}
// }

// func testFileFunctions() {
// 	println("Testing file functions...")

// 	// Test open/close
// 	filename := c.Str("testfile.txt")
// 	defer c.Free(unsafe.Pointer(filename))
// 	fd := open(filename, C.O_CREAT|C.O_WRONLY, 0644)
// 	if fd < 0 {
// 		println("FAIL: open")
// 	} else {
// 		println("PASS: open")
// 		if close(fd) != 0 {
// 			println("FAIL: close")
// 		} else {
// 			println("PASS: close")
// 		}
// 	}
// }

// func testSignalFunctions() {
// 	println("Testing signal functions...")

// 	// Test signal
// 	handler := signal(c.Int(syscall.SIGINT), unsafe.Pointer(syscall.SIG_IGN))
// 	if handler == nil {
// 		println("FAIL: signal")
// 	} else {
// 		println("PASS: signal")
// 	}

// 	// Test raise
// 	if raise(C.SIGINT) != 0 {
// 		println("FAIL: raise")
// 	} else {
// 		println("PASS: raise")
// 	}
// }

func main() {
	watchdog.Disable()
	println("Starting libc tests...")
	testStringFunctions()
	testMemoryFunctions()
	// testMathFunctions()
	testIOFunctions()
	// testTimeFunctions()
	// testProcessFunctions()
	// testDirectoryFunctions()
	// testFileFunctions()
	// testSignalFunctions()
	println("All tests completed!")
}
