// 参照 magpie-community/plugins 的 wavPcm、monoOf（MIT），按发送块转换。
package runtime

import (
	"encoding/binary"
	"math"
)

const liveRate = 16000
const liveSamples = liveRate / 5

type liveWAV struct {
	data                                   []byte
	rate, channels, width, frames, samples int
	floating                               bool
}

func parseLiveWAV(b []byte) (liveWAV, error) {
	invalid := func(msg string) (liveWAV, error) { return liveWAV{}, errBody(400, msg, "invalid_request_error") }
	const bad = "国际版转写需要有效的 WAV 文件（PCM 或 32 位浮点）"
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return invalid(bad)
	}
	var w liveWAV
	le := binary.LittleEndian
	for b = b[12:]; len(b) >= 8; {
		id, size := string(b[:4]), le.Uint32(b[4:])
		b = b[8:]
		if id == "data" && (size == 0 || size == math.MaxUint32) {
			size = uint32(len(b))
		}
		if uint64(size) > uint64(len(b)) {
			return invalid(bad)
		}
		part := b[:size]
		switch id {
		case "fmt ":
			if len(part) < 16 {
				return invalid(bad)
			}
			tag := le.Uint16(part)
			if tag == 0xfffe && len(part) >= 26 {
				tag = le.Uint16(part[24:])
			}
			bits := le.Uint16(part[14:])
			if !(tag == 1 && (bits == 8 || bits == 16 || bits == 24 || bits == 32) || tag == 3 && bits == 32) {
				return invalid(bad)
			}
			w.floating = tag == 3
			w.channels = int(le.Uint16(part[2:]))
			w.rate = int(le.Uint32(part[4:]))
			w.width = int(bits) / 8
			if w.rate < 4000 {
				return invalid("WAV 采样率须至少为 4 kHz")
			}
			if w.channels == 0 || int(le.Uint16(part[12:])) != w.channels*w.width {
				return invalid(bad)
			}
		case "data":
			stride := w.width * w.channels
			if stride == 0 || len(part)%stride != 0 {
				return invalid(bad)
			}
			w.data = part
			w.frames = len(part) / stride
			if int64(w.frames) > int64(w.rate)*7200 {
				return invalid("录音超过 2 小时，请分段上传")
			}
			n := int64(w.frames) * liveRate
			if w.rate < liveRate {
				n += int64(w.rate) / 2
			}
			w.samples = int(n / int64(w.rate))
			if w.samples == 0 {
				return invalid("录音没有有效音频帧")
			}
			return w, nil
		}
		b = b[size:]
		if size%2 != 0 && len(b) > 0 {
			b = b[1:]
		}
	}
	return invalid(bad)
}

func (w *liveWAV) mono(from, to int) float64 {
	stride := w.channels * w.width
	p := w.data[from*stride : to*stride]
	var sum float64
	for len(p) > 0 {
		switch w.width {
		case 1:
			sum += float64(int(p[0])-128) * 256
		case 2:
			sum += float64(int16(binary.LittleEndian.Uint16(p)))
		case 3:
			sum += float64(int32(p[0])<<8|int32(p[1])<<16|int32(p[2])<<24) / 65536
		case 4:
			v := binary.LittleEndian.Uint32(p)
			if w.floating {
				sum += float64(math.Float32frombits(v)) * 32768
			} else {
				sum += float64(int32(v)) / 65536
			}
		}
		p = p[w.width:]
	}
	if math.IsNaN(sum) {
		return 0
	}
	return max(-32768, min(32767, math.Floor(sum/float64((to-from)*w.channels)+.5)))
}

func (w *liveWAV) chunk(start int, buf []byte) []byte {
	end := min(w.samples, start+liveSamples)
	if w.rate == liveRate && w.width == 2 && w.channels == 1 {
		return w.data[start*2 : end*2]
	}
	for i := start; i < end; i++ {
		pos := int64(i) * int64(w.rate)
		j := int(pos / liveRate)
		var v float64
		if w.rate >= liveRate {
			v = w.mono(j, int((pos+int64(w.rate))/liveRate))
		} else {
			a := w.mono(j, j+1)
			next := min(j+1, w.frames-1)
			v = math.Floor(a + (w.mono(next, next+1)-a)*float64(pos%liveRate)/liveRate + .5)
		}
		binary.LittleEndian.PutUint16(buf[(i-start)*2:], uint16(int16(v)))
	}
	return buf[:(end-start)*2]
}
