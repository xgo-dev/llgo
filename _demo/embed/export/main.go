package main

import "github.com/xgo-dev/llgo/_demo/embed/cwrap"

// This demo shows how to use //export with custom C symbol names on embedded targets.
// This is useful for hardware interrupt handlers that require specific names.

// Standard Go export - same name
//
//export HelloWorld
func HelloWorld() {
	cwrap.Printf(cwrap.Str("Hello from \x00"))
	cwrap.Printf(cwrap.Str("HelloWorld\n\x00"))
}

// Custom C symbol export:
// Go function name: interruptLPSPI2
// Exported C symbol: LPSPI2_IRQHandler
//
//export LPSPI2_IRQHandler
func interruptLPSPI2() {
	cwrap.Printf(cwrap.Str("LPSPI2 interrupt \x00"))
	cwrap.Printf(cwrap.Str("handler called\n\x00"))
}

// Custom C symbol export:
// Go function name: systemTickHandler
// Exported C symbol: SysTick_Handler
//
//export SysTick_Handler
func systemTickHandler() {
	cwrap.Printf(cwrap.Str("SysTick \x00"))
	cwrap.Printf(cwrap.Str("handler called\n\x00"))
}

// Custom C symbol export:
// Go function name: Add
// Exported C symbol: AddFunc
//
//export AddFunc
func Add(a, b int) int {
	result := a + b
	cwrap.Printf(cwrap.Str("AddFunc(%d, %d) = %d\n\x00"), a, b, result)
	return result
}

func main() {
	cwrap.Printf(cwrap.Str("=== Export Demo ===\n\n\x00"))

	// Call exported functions directly from Go
	cwrap.Printf(cwrap.Str("Calling HelloWorld:\n\x00"))
	HelloWorld()

	cwrap.Printf(cwrap.Str("\nSimulating hardware interrupts:\n\x00"))
	interruptLPSPI2()
	systemTickHandler()

	cwrap.Printf(cwrap.Str("\nTesting function with return value:\n\x00"))
	result := Add(10, 20)
	cwrap.Printf(cwrap.Str("Result: %d\n\x00"), result)

	cwrap.Printf(cwrap.Str("\n=== Demo Complete ===\n\x00"))
}
