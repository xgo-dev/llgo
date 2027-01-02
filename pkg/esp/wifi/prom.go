package wifi

// PromiscuousBegin starts promiscuous capture on the given 2.4 GHz channel
// (1..14), resetting the packet counter. Target-specific RF setup stays in the
// C3/S3 and S31 adapters; this is the shared ABI entry point.
func PromiscuousBegin(channel uint8) error {
	return errOf(promBegin(int32(channel)))
}

// PromiscuousEnd stops promiscuous capture.
func PromiscuousEnd() error { return errOf(promEnd()) }

// PromiscuousCycle runs the target's promiscuous ON/OFF restoration cycle.
// On targets that do not need a restoration cycle this is a no-op returning
// success.
func PromiscuousCycle() error { return errOf(promToggle()) }

// PromiscuousCount returns the number of frames accepted by the last capture.
func PromiscuousCount() uint32 { return promCount() }
