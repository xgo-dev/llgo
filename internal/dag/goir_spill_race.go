//go:build race

package dag

// goirSpillRaceEnabled reports whether the Go race detector is active. Under
// -race, spilling and re-decoding GoIR allocates fresh heap graphs with 4x-5x
// TSan shadow memory that GOMEMLIMIT cannot observe, so Driver sessions skip
// automatic spilling while unit tests still exercise goirSpillStore directly.
const goirSpillRaceEnabled = true
