//go:build !esp32s3

// The S31 channel -> GPIO table (and the host default), transcribed from
// esp_hal_touch_sens/esp32s31/include/hal/touch_sensor_channel.h
// (TOUCH_PAD_NUMx_GPIO_NUM): package channels 0..13 map onto GPIO 6..19.
package touch

var gpioMap = [14]int32{6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19}
