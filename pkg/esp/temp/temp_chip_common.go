//go:build esp32c3 || esp32s3

package temp

// halDegree is the hal's raw conversion
// (temperature_sensor_hal.c:33-37): degree = (4386*out - 278800*offset -
// 205200) / 10000, C integer division throughout (Go truncates the same
// way).
func halDegree(offset, out int32) int32 {
	return (tsensAdcFactor*out - tsensDacFactor*offset - tsensOffsetFactor) / tsensDenominator
}

// chooseRange mirrors temperature_sensor_hal_get_degree's branch chain
// (temperature_sensor_hal.c:62-74): the indices for a degree outside the
// recorded range.
func chooseRange(degree int32) int {
	switch {
	case degree >= tsensAttributes[1].rMax:
		return 0
	case degree >= tsensAttributes[2].rMax && degree < tsensAttributes[1].rMax:
		return 1
	case degree <= tsensAttributes[2].rMin && degree > tsensAttributes[3].rMin:
		return 3
	case degree <= tsensAttributes[3].rMin:
		return 4
	}
	return 2
}

// sortRangeOrder is the install-time selection order: stable sort by
// error_max (accuracy_compare, temperature_sensor.c:46-48) over the
// header-ordered table - the middles-accuracy-first permutation.
func sortRangeOrder() [5]int {
	idx := [5]int{0, 1, 2, 3, 4}
	// insertion sort, stable, by error asc
	for i := 1; i < 5; i++ {
		for j := i; j > 0 && tsensAttributes[idx[j]].error < tsensAttributes[idx[j-1]].error; j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
	return idx
}

// parseDeltaT decodes the eFuse trim from the whole RD_SYS_PART1_DATA4
// word (temperature_sensor_ll_load_calib_param,
// temperature_sensor_ll.h:166-181): blk_version_major 0 means the system
// block carries no calibration and the trim is 0; otherwise the 9-bit
// temp_calib field is signed-magnitude with BIT(8) the sign and an 8-bit
// magnitude (the LL decodes -(uint8_t)field), tenths of a degree.
func parseDeltaT(word uint32) int32 {
	if word&efuseBlkVerMajMsk == 0 {
		return 0
	}
	raw := (word >> efuseTempCalSh) & efuseTempCalMsk
	if raw&efuseTempCalSign != 0 {
		return -int32(raw & efuseTempCalMagM)
	}
	return int32(raw & efuseTempCalMagM)
}
