// Build-matrix and hardware roundtrip probe for pkg/esp/opus: encodes a
// 16 kHz mono synthetic tone, decodes every packet back to S16 PCM and prints
// the state sizes plus the signal/error energy for an external SNR check.
package main

import "github.com/xgo-dev/llgo/pkg/esp/opus"

const (
	rate      = 16000
	frameMs   = 20
	frameSize = rate * frameMs / 1000
	frames    = 20
)

func main() {
	println("opus: start")
	println("opus: state bytes enc=", opus.EncoderStateBytes(1), "dec=", opus.DecoderStateBytes(1))
	enc, err := opus.NewEncoder(rate, 1, opus.AppVoip)
	if err != nil {
		println("opus: NewEncoder failed:", err.Error())
		return
	}
	defer enc.Close()
	if err := enc.SetBitrate(16000); err != nil {
		println("opus: SetBitrate failed:", err.Error())
		return
	}
	if err := enc.SetComplexity(5); err != nil {
		println("opus: SetComplexity failed:", err.Error())
		return
	}
	if err := enc.SetFrameSizeMs(frameMs); err != nil {
		println("opus: SetFrameSizeMs failed:", err.Error())
		return
	}
	dec, err := opus.NewDecoder(rate, 1)
	if err != nil {
		println("opus: NewDecoder failed:", err.Error())
		return
	}
	defer dec.Close()

	in := make([]int16, frames*frameSize)
	var phase uint32
	for i := range in {
		phase = (phase + uint32(440*65536/rate)) & 0xffff
		v := int32(phase)
		if v > 32767 {
			v = 65535 - v
		}
		// triangle wave, amplitude about 10000
		in[i] = int16((v - 16384) * 10000 / 16384)
	}
	decCap := 3 * frameSize // 60 ms maximum for 20 ms packets
	out := make([]int16, decCap)
	decoded := make([]int16, 0, frames*frameSize+decCap)
	totalBytes := 0
	for f := 0; f < frames; f++ {
		pkt, err := enc.Encode(in[f*frameSize : (f+1)*frameSize])
		if err != nil {
			println("opus: Encode failed:", err.Error())
			return
		}
		totalBytes += len(pkt)
		n, err := dec.Decode(pkt, out)
		if err != nil {
			println("opus: Decode failed:", err.Error())
			return
		}
		decoded = append(decoded, out[:n]...)
	}
	look := enc.Lookahead()
	println("opus: lookahead=", look, "packetBytes=", totalBytes, "decoded=", len(decoded))
	if look < 0 {
		look = 0
	}
	// OPUS_GET_LOOKAHEAD is the nominal algorithmic delay; the fixed-point
	// 16 kHz path can land a sample away from it, so search a small window
	// around the reported value to align the roundtrip comparison.
	alignLag := look
	bestErr := int64(1) << 62
	for lag := look - 8; lag <= look+8; lag++ {
		if lag < 0 || lag >= len(decoded) {
			continue
		}
		m := len(in)
		if len(decoded)-lag < m {
			m = len(decoded) - lag
		}
		var e int64
		for i := 0; i < m; i++ {
			d := int64(in[i]) - int64(decoded[i+lag])
			e += d * d
		}
		if e < bestErr {
			bestErr, alignLag = e, lag
		}
	}
	look = alignLag
	n := len(in)
	if len(decoded)-look < n {
		n = len(decoded) - look
	}
	var sig, errv int64
	for i := 0; i < n; i++ {
		s := int64(in[i])
		d := int64(decoded[i+look])
		sig += s * s
		e := s - d
		errv += e * e
	}
	println("opus: samples=", n, "sig=", sig, "err=", errv)
	if errv*100 < sig {
		println("opus: SNR gate OK (>20 dB)")
	} else {
		println("opus: SNR gate FAIL")
	}
	if err := enc.Close(); err != nil {
		println("opus: enc.Close failed:", err.Error())
	}
	if err := dec.Close(); err != nil {
		println("opus: dec.Close failed:", err.Error())
	}
	println("opus: DONE")
}
