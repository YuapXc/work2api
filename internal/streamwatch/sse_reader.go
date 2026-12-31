package streamwatch

import (
	"bytes"
	"io"
)

// SSEReader drops only a complete heartbeat inserted at a read boundary
// inside a data line. A colon alone may be part of the JSON.
func SSEReader(r io.Reader) io.Reader {
	if _, ok := r.(*sseReader); ok {
		return r
	}
	return &sseReader{src: r}
}

type sseReader struct {
	src   io.Reader
	start [5]byte
	used  int
}

func (r *sseReader) Read(p []byte) (int, error) {
	for {
		n, err := r.src.Read(p)
		if n == 0 {
			return n, err
		}
		data := p[:n]
		if r.used == 5 && string(r.start[:]) == "data:" {
			for len(data) > 0 && data[0] == ':' {
				tail, ok := bytes.CutPrefix(data, []byte(": keepalive"))
				if !ok {
					break
				}
				tail, ok = lineEnd(tail)
				if !ok {
					break
				}
				data = tail
				if rest, blank := lineEnd(tail); blank {
					if _, end := lineEnd(rest); !end {
						data = rest
					}
				}
			}
		}
		if len(data) == 0 && err == nil {
			continue
		}
		line := data
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			r.used = 0
			line = data[i+1:]
		}
		r.used += copy(r.start[r.used:], line)
		if len(data) != n {
			n = copy(p, data)
		}
		return n, err
	}
}

func lineEnd(p []byte) ([]byte, bool) {
	if tail, ok := bytes.CutPrefix(p, []byte("\n")); ok {
		return tail, true
	}
	return bytes.CutPrefix(p, []byte("\r\n"))
}
