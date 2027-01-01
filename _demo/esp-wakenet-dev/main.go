// Build-matrix and hardware probe for pkg/esp/wakenet: loads the model
// container from the flash "model"/"srmodels" partition, prints the engine
// contract and feeds one synthetic 16 kHz chunk.
package main

import "github.com/xgo-dev/llgo/pkg/esp/wakenet"

func main() {
	println("wakenet: start")
	if err := wakenet.Init(wakenet.Config{}); err != nil {
		println("wakenet: init failed:", err.Error())
		println("wakenet: DONE")
		return
	}
	println("wakenet: model=", wakenet.ModelName(), "chunk=", wakenet.ChunkSamples(), "rate=", wakenet.SampleRate())
	n := int(wakenet.ChunkSamples())
	if n <= 0 {
		n = 512
	}
	pcm := make([]int16, n)
	for i := range pcm {
		// A small 440 Hz triangle tone; the engine extracts its own features.
		p := (i * 440 * 65536 / 16000) & 0xffff
		v := p
		if v > 32767 {
			v = 65535 - v
		}
		pcm[i] = int16((v - 16384) * 4000 / 16384)
	}
	st, err := wakenet.Detect(pcm)
	if err != nil {
		println("wakenet: detect failed:", err.Error())
	} else {
		println("wakenet: detect state=", st)
	}
	if err := wakenet.Close(); err != nil {
		println("wakenet: close failed:", err.Error())
	}
	println("wakenet: DONE")
}
