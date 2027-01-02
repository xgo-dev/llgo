//go:build !esp32s3

package touch

// wantGPIOMap is the S31 channel -> GPIO table (TOUCH_PAD_NUMx_GPIO_NUM).
var wantGPIOMap = [14]int32{6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19}
