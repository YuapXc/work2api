package app

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
)

// bufferedRequestBody is shared by Request.WithContext clones. Closing it
// drops the raw JSON buffer and returns its reservation exactly once.
type bufferedRequestBody struct {
	mu       sync.Mutex
	reader   *bytes.Reader
	raw      []byte
	budget   *bodyBudget
	reserved int64
}

func (b *bufferedRequestBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil {
		return 0, io.EOF
	}
	return b.reader.Read(p)
}

func (b *bufferedRequestBody) Close() error {
	b.mu.Lock()
	b.reader = nil
	b.raw = nil
	reserved := b.reserved
	b.reserved = 0
	b.mu.Unlock()
	if reserved > 0 {
		b.budget.release(reserved)
	}
	return nil
}

func isModelRoute(r *http.Request) bool {
	return r.Method == "POST" && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/responses" || r.URL.Path == "/v1/systemone" || r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits" || r.URL.Path == "/v1/videos" || r.URL.Path == "/v1/audio/transcriptions" || r.URL.Path == "/v1/audio/speech")
}

func isRefresh(r *http.Request) bool {
	return r.Method == "POST" && (strings.HasSuffix(r.URL.Path, "/refresh") || r.URL.Path == "/admin/models")
}

func isHeavyAdmin(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/admin/") && (isRefresh(r) || strings.HasSuffix(r.URL.Path, "/checkin") || strings.HasSuffix(r.URL.Path, "/upload") || strings.HasSuffix(r.URL.Path, "/export") || strings.Contains(r.URL.Path, "/oauth/") || strings.HasSuffix(r.URL.Path, "/config") && r.Method == "POST")
}

func (s *Server) writeOverload(w http.ResponseWriter, code string) {
	s.modelsAdmission.mu.Lock()
	s.modelsAdmission.rejected[code]++
	s.modelsAdmission.mu.Unlock()
	w.Header().Set("Retry-After", "2")
	writeAPIErr(w, localOverload(code))
}

type bodyBudget struct {
	mu          sync.Mutex
	limit, used int64
}

func (b *bodyBudget) reserve(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}
func (b *bodyBudget) release(n int64) { b.mu.Lock(); b.used -= n; b.mu.Unlock() }
func (b *bodyBudget) usage() int64    { b.mu.Lock(); defer b.mu.Unlock(); return b.used }

const bodyBlockSize = 64 << 10

var bodyBlocks = sync.Pool{New: func() any { return new([bodyBlockSize]byte) }}

// Wait for a quarter of a large declared body before committing to its full
// size. Keep both allocations charged while joining, including on cancellation.
func (b *bodyBudget) readLarge(r io.Reader, length int64) ([]byte, int64, error) {
	target := length / 4
	if b.limit > 0 {
		// A configured budget may fit exactly one complete body.
		target = min(target, b.limit-length)
	}
	// When the budget fits the request exactly, use only the same scratch
	// allowance as the small reader until the first 32 KiB has arrived.
	var prefix []byte
	if target < bodyBlockSize {
		if target < 0 {
			return nil, 0, localOverload("body_budget_exhausted")
		}
		prefix = make([]byte, 32<<10)
		if _, err := io.ReadFull(r, prefix); err != nil {
			return nil, 0, err
		}
	}
	var blocks []*[bodyBlockSize]byte
	var reserved int64
	releaseBlocks := func() {
		for _, block := range blocks {
			bodyBlocks.Put(block)
		}
		b.release(reserved)
		blocks, reserved = nil, 0
	}
	defer func() {
		if blocks != nil {
			releaseBlocks()
		}
	}()
	for reserved+bodyBlockSize <= target {
		if !b.reserve(bodyBlockSize) {
			return nil, 0, localOverload("body_budget_exhausted")
		}
		reserved += bodyBlockSize
		block := bodyBlocks.Get().(*[bodyBlockSize]byte)
		blocks = append(blocks, block)
		if _, err := io.ReadFull(r, block[:]); err != nil {
			return nil, 0, err
		}
	}
	if !b.reserve(length) {
		return nil, 0, localOverload("body_budget_exhausted")
	}
	defer func() {
		if v := recover(); v != nil {
			b.release(length)
			panic(v)
		}
	}()
	body := make([]byte, length)
	offset := copy(body, prefix)
	for _, block := range blocks {
		offset += copy(body[offset:], block[:])
	}
	releaseBlocks()
	if _, err := io.ReadFull(r, body[offset:]); err != nil {
		return nil, length, err
	}
	// Let MaxBytesReader and transport errors surface even on the last byte.
	var extra [1]byte
	if n, err := r.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("request exceeds declared length")
		}
		return nil, length, err
	}
	return body, length, nil
}

// Charge allocated capacity, including both buffers during growth, apart from the 32 KiB read scratch.
func (b *bodyBudget) read(r io.Reader, length int64) ([]byte, int64, error) {
	if length >= 4*bodyBlockSize {
		return b.readLarge(r, length)
	}
	var body []byte
	var reserved int64
	defer func() {
		if v := recover(); v != nil {
			b.release(reserved)
			panic(v)
		}
	}()
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if len(body)+n > cap(body) {
				size := max(cap(body)*2, len(body)+n)
				if length > 0 && int64(size) < length {
					size = int(length)
				}
				if !b.reserve(int64(size)) {
					return nil, reserved, localOverload("body_budget_exhausted")
				}
				next := make([]byte, len(body), size)
				copy(next, body)
				b.release(reserved)
				reserved = int64(size)
				body = next
			}
			body = append(body, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return body, reserved, nil
			}
			return nil, reserved, err
		}
	}
}

type refreshFlight struct {
	done    chan struct{}
	waiters int
	header  http.Header
	code    int
	body    []byte
}
type refreshRecorder struct {
	header   http.Header
	code     int
	body     bytes.Buffer
	overflow bool
}

func (r *refreshRecorder) Header() http.Header { return r.header }
func (r *refreshRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}
func (r *refreshRecorder) Write(p []byte) (int, error) {
	if r.body.Len()+len(p) > 4<<20 {
		r.overflow = true
		return 0, errors.New("refresh response too large")
	}
	r.WriteHeader(200)
	return r.body.Write(p)
}

func (s *Server) serveRefresh(w http.ResponseWriter, r *http.Request, next http.Handler) {
	key := r.URL.Path
	if key == "/admin/models" {
		key = "/admin/models/refresh"
	}
	if key == "/admin/models/refresh" {
		if selected := r.URL.Query().Get("provider"); selected != "" {
			key += "?provider=" + selected
		}
	}
	s.refreshMu.Lock()
	if f := s.refreshes[key]; f != nil {
		f.waiters++
		s.refreshMu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-f.done:
		}
		for k, v := range f.header {
			w.Header()[k] = v
		}
		w.WriteHeader(f.code)
		_, _ = w.Write(f.body)
		return
	}
	select {
	case s.heavySlots <- struct{}{}:
	default:
		s.refreshMu.Unlock()
		s.writeOverload(w, "heavy_admin_capacity")
		return
	}
	f := &refreshFlight{done: make(chan struct{})}
	s.refreshes[key] = f
	s.refreshMu.Unlock()
	rec := &refreshRecorder{header: make(http.Header)}
	defer func() {
		// Always wake followers, including when net/http recovers a handler panic.
		if f.code == 0 {
			f.code = 500
			f.body = []byte(`{"error":{"message":"刷新失败","type":"server_error"}}`)
		}
		s.refreshMu.Lock()
		delete(s.refreshes, key)
		close(f.done)
		s.refreshMu.Unlock()
		<-s.heavySlots
	}()
	next.ServeHTTP(rec, r)
	if rec.overflow {
		rec.code = 502
		rec.body.Reset()
		rec.body.WriteString(`{"error":{"message":"刷新响应超过限制","type":"response_too_large"}}`)
	}
	f.header = rec.header.Clone()
	f.code = rec.code
	if f.code == 0 {
		f.code = 200
	}
	f.body = rec.body.Bytes()
	for k, v := range f.header {
		w.Header()[k] = v
	}
	w.WriteHeader(f.code)
	_, _ = w.Write(f.body)
}

// A linear scan bounds JSON allocation amplification before Decode builds maps
// and slices. JSON syntax remains the decoder's job. Multipart is not scanned.
func jsonWithinComplexity(body []byte, itemsLimit, depthLimit int) bool {
	if itemsLimit <= 0 && depthLimit <= 0 {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' && trimmed[0] != '[' {
		return true
	}
	depth, items := 0, 0
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case '"':
			for start := i + 1; ; start = i + 1 {
				offset := bytes.IndexByte(trimmed[start:], '"')
				if offset < 0 {
					return true // the decoder reports an unterminated string
				}
				i = start + offset
				backslashes := 0
				for at := i - 1; at >= start && trimmed[at] == '\\'; at-- {
					backslashes++
				}
				if backslashes%2 == 0 {
					break
				}
			}
		case '{', '[':
			depth++
			items++
		case '}', ']':
			depth--
		case ',', ':':
			items++
		}
		if depthLimit > 0 && depth > depthLimit || itemsLimit > 0 && items > itemsLimit {
			return false
		}
	}
	return true
}
