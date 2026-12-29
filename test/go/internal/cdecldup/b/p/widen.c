//go:build llgo && cgo

#include <stdint.h>

int32_t llgo_test_widen_s8(signed char x) {
	return (int32_t)x;
}

int32_t llgo_test_widen_s16(int16_t x) {
	return (int32_t)x;
}

uint32_t llgo_test_widen_u8(unsigned char x) {
	return (uint32_t)x;
}

float llgo_test_add_f32(float a, float b) {
	return a + b;
}

double llgo_test_add_f64(double a, double b) {
	return a + b;
}
