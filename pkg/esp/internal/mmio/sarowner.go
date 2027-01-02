package mmio

// SAR ownership tokens. The C3 APB_SARADC block is shared by the ADC units,
// the temperature sensor, the radio and the pre-RF entropy window.
const (
	SAROwnerADC     uint32 = 1 << 0
	SAROwnerTSens   uint32 = 1 << 1
	SAROwnerRF      uint32 = 1 << 2
	SAROwnerEntropy uint32 = 1 << 3
)
