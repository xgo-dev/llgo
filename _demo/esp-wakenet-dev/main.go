// Build-matrix and hardware probe for pkg/esp/wakenet: loads the model
// container from the flash "model"/"srmodels" partition, prints the engine
// contract and feeds one synthetic 16 kHz chunk.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/wakenet"
	"github.com/xgo-dev/llgo/pkg/esp/wakenet/wakewordpcm"
)

func main() {
	println("wakenet: start")
	if err := wakenet.Init(wakenet.Config{
		Model:          wakenet.ModelNihaoXiaozhi,
		ThresholdMilli: 500,
	}); err != nil {
		println("wakenet: init failed:", err.Error())
		println("wakenet: DONE")
		return
	}
	println("wakenet: model=", wakenet.ModelName(), "chunk=", wakenet.ChunkSamples(), "rate=", wakenet.SampleRate())
	n := int(wakenet.ChunkSamples())
	if n <= 0 {
		n = 512
	}
	// Feed the embedded 16 kHz mono "你好小智。小智小智。" utterance in
	// engine-sized chunks.  Decode one chunk at a time so the probe does not
	// keep a second copy of the whole clip on the heap.
	total := len(wakewordpcm.Raw) / 2
	pcm := make([]int16, n)
	detected := false
	for off := 0; off < total; off += n {
		cnt := n
		if off+cnt > total {
			cnt = total - off
		}
		for i := 0; i < cnt; i++ {
			j := 2 * (off + i)
			pcm[i] = int16(uint16(wakewordpcm.Raw[j]) | uint16(wakewordpcm.Raw[j+1])<<8)
		}
		for i := cnt; i < n; i++ {
			pcm[i] = 0
		}
		st, err := wakenet.Detect(pcm)
		if err != nil {
			println("wakenet: detect failed:", err.Error())
			break
		}
		if st == wakenet.StateDetected {
			detected = true
			println("wakenet: DETECTED at chunk", off/n, "state=", st)
			break
		}
	}
	if !detected {
		println("wakenet: no detect")
	}
	if err := wakenet.Close(); err != nil {
		println("wakenet: close failed:", err.Error())
	}
	println("wakenet: DONE")
}
