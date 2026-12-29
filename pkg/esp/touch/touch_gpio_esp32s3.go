//go:build esp32s3

// The S3 channel -> GPIO table, transcribed from
// esp_hal_touch_sens/esp32s3/include/hal/touch_sensor_channel.h
// (TOUCH_PAD_NUMx_GPIO_NUM): hardware channels 1..14 map onto GPIO 1..14, and
// the package numbers them 0..13 (hardware channel = package channel + 1).
package touch

var gpioMap = [14]int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
