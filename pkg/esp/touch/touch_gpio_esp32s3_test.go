//go:build esp32s3

package touch

// wantGPIOMap is the S3 channel -> GPIO table: package channel n is hardware
// channel n+1 = GPIO n+1.
var wantGPIOMap = [14]int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
