package app

import (
	"bufio"
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math/bits"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"work2api/internal/config"
	"work2api/internal/core/provider"
)

const responseHistoryCaptureLimit = 64 << 20

type responseHistoryKey struct{ scope, id string }
type responseHistoryOrigin struct{ Provider, Account, Model string }
type responseHistoryContextKey struct{}
type responseHistoryReplay struct {
	mu       sync.Mutex
	current  responseHistoryOrigin
	restored []responseHistoryOrigin
	total    int
}

func (h *responseHistoryReplay) dispatched(ref provider.AccountRef, model string) {
	h.mu.Lock()
	h.current = responseHistoryOrigin{ref.Provider, ref.LocalID, model}
	h.mu.Unlock()
}
func (h *responseHistoryReplay) origin() responseHistoryOrigin {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}
func (h *responseHistoryReplay) prepareBody(ref provider.AccountRef, model string, body []byte) ([]byte, error) {
	if len(h.restored) == 0 {
		return body, nil
	}
	target := responseHistoryOrigin{ref.Provider, ref.LocalID, model}
	foreign := false
	for _, origin := range h.restored {
		if origin != target || origin.Provider == "" {
			foreign = true
			break
		}
	}
	if !foreign {
		return body, nil
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return body, nil
	}
	var items []json.RawMessage
	if json.Unmarshal(payload["input"], &items) != nil || len(items) != h.total {
		return body, nil
	}
	next := make([]json.RawMessage, 0, len(items))
	changed := false
	for index, raw := range items {
		if index >= len(h.restored) || h.restored[index] == target && target.Provider != "" {
			next = append(next, raw)
			continue
		}
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			next = append(next, raw)
			continue
		}
		var kind string
		_ = json.Unmarshal(item["type"], &kind)
		if kind == "" {
			var role string
			_ = json.Unmarshal(item["role"], &role)
			if role == "user" || role == "assistant" || role == "system" || role == "developer" {
				kind = "message"
			}
		}
		switch kind {
		case "reasoning":
			var encrypted string
			_ = json.Unmarshal(item["encrypted_content"], &encrypted)
			if encrypted == "" {
				changed = true
				continue
			}
			if _, ok := item["id"]; !ok {
				next = append(next, raw)
				continue
			}
		case "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output":
			if _, ok := item["id"]; !ok {
				next = append(next, raw)
				continue
			}
		default:
			next = append(next, raw)
			continue
		}
		delete(item, "id")
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		next = append(next, encoded)
		changed = true
	}
	if !changed {
		return body, nil
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	payload["input"] = encoded
	return json.Marshal(payload)
}

type responseHistorySegment struct {
	origin responseHistoryOrigin
	items  []json.RawMessage
	bytes  int64
	refs   int
}
type responseHistoryEntry struct {
	key         responseHistoryKey
	asked, mark uint64 // Prefix through the request, then through the reply.
	itemCount   int
	segments    []*responseHistorySegment
	created     time.Time
	bytes       int64
	refs        int
	expiry      *list.Element
}
type responseHistoryCache struct {
	mu          sync.Mutex
	items       map[responseHistoryKey]*list.Element
	seed        maphash.Seed
	prefixes    map[uint64]*responseHistoryEntry
	order       list.List
	expirations list.List
	used        int64
	limit       int64
	ttl         time.Duration
	now         func() time.Time
	timer       *time.Timer
}

func newResponseHistoryCache(limit int64, ttl time.Duration) *responseHistoryCache {
	return &responseHistoryCache{
		items: map[responseHistoryKey]*list.Element{}, seed: maphash.MakeSeed(),
		prefixes: map[uint64]*responseHistoryEntry{}, limit: limit, ttl: ttl, now: time.Now,
	}
}
func (c *responseHistoryCache) enabled() bool { return c != nil && c.limit > 0 && c.ttl > 0 }

// Entry leases keep shared ancestors charged even when their IDs are evicted.
func (c *responseHistoryCache) releaseLocked(e *responseHistoryEntry) {
	e.refs--
	if e.refs != 0 {
		return
	}
	c.used -= e.bytes
	for _, segment := range e.segments {
		segment.refs--
		if segment.refs == 0 {
			c.used -= segment.bytes
		}
	}
}
func (c *responseHistoryCache) drop(element *list.Element) {
	e := element.Value.(*responseHistoryEntry)
	c.order.Remove(element)
	c.expirations.Remove(e.expiry)
	delete(c.items, e.key)
	if c.prefixes[e.asked] == e {
		delete(c.prefixes, e.asked)
	}
	c.releaseLocked(e)
}
func (c *responseHistoryCache) acquire(key responseHistoryKey) *responseHistoryEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	element := c.items[key]
	if element == nil {
		return nil
	}
	e := element.Value.(*responseHistoryEntry)
	if c.now().Sub(e.created) >= c.ttl {
		c.drop(element)
		return nil
	}
	e.refs++
	c.order.MoveToFront(element)
	return e
}
func (c *responseHistoryCache) release(e *responseHistoryEntry) {
	if e == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseLocked(e)
}

// Like Magpie, index the input boundary. A client may reserialize the reply
// differently. Marks only locate candidates; bytes are verified outside the lock.
func (c *responseHistoryCache) nextMark(at uint64, raw json.RawMessage) uint64 {
	hi, lo := bits.Mul64(at^0x9e3779b97f4a7c15, maphash.Bytes(c.seed, raw)^0xd6e8feb86659fd93)
	return hi ^ lo
}

func (c *responseHistoryCache) inputMarks(scope string, parent *responseHistoryEntry, items []json.RawMessage) (uint64, []uint64) {
	if parent != nil {
		mark := parent.mark
		for _, item := range items {
			mark = c.nextMark(mark, item)
		}
		return mark, nil
	}
	mark := maphash.String(c.seed, scope)
	marks := make([]uint64, len(items))
	for i, item := range items {
		mark = c.nextMark(mark, item)
		marks[i] = mark
	}
	return mark, marks
}

func (c *responseHistoryCache) shareInput(scope string, items []json.RawMessage, marks []uint64) (*responseHistoryEntry, int) {
	if len(items) == 0 {
		return nil, 0
	}
	near := make([]*responseHistoryEntry, 0, 5)
	c.mu.Lock()
	now := c.now()
	for i := len(marks) - 1; i >= 0 && len(c.prefixes) > 0; i-- {
		// Avoid holding the shared lock across very long unmatched histories.
		if (len(marks)-i)%512 == 0 {
			c.mu.Unlock()
			c.mu.Lock()
			now = c.now()
		}
		if prior := c.prefixes[marks[i]]; prior != nil && prior.key.scope == scope && now.Sub(prior.created) < c.ttl {
			near = append(near, prior)
			break
		}
	}
	// Also try recent turns for branches that diverge before the input boundary.
	for e, seen, recent := c.order.Front(), 0, 0; e != nil && recent < 4 && seen < 64; e, seen = e.Next(), seen+1 {
		prior := e.Value.(*responseHistoryEntry)
		if prior.key.scope != scope || now.Sub(prior.created) >= c.ttl {
			continue
		}
		recent++
		if len(near) == 0 || near[0] != prior {
			near = append(near, prior)
		}
	}
	for _, prior := range near {
		prior.refs++
	}
	c.mu.Unlock()
	if len(near) == 0 {
		return nil, 0
	}
	var best []*responseHistorySegment
	bestCount := 0
	for _, prior := range near {
		if prior.itemCount <= bestCount {
			continue
		}
		count, segments := 0, 0
		for _, segment := range prior.segments {
			if count+len(segment.items) > len(items) {
				break
			}
			equal := true
			for i, raw := range segment.items {
				if !bytes.Equal(raw, items[count+i]) {
					equal = false
					break
				}
			}
			if !equal {
				break
			}
			count += len(segment.items)
			segments++
		}
		if count > bestCount {
			best, bestCount = prior.segments[:segments], count
		}
		if bestCount == len(items) {
			break
		}
	}
	var lease *responseHistoryEntry
	if bestCount > 0 {
		lease = &responseHistoryEntry{refs: 1, itemCount: bestCount, mark: marks[bestCount-1], segments: append([]*responseHistorySegment(nil), best...)}
	}
	c.mu.Lock()
	for _, segment := range best {
		segment.refs++
	}
	for _, prior := range near {
		c.releaseLocked(prior)
	}
	c.mu.Unlock()
	return lease, bestCount
}

func (c *responseHistoryCache) putTurn(key responseHistoryKey, parent *responseHistoryEntry, asked uint64, inputs, outputs []json.RawMessage, origin responseHistoryOrigin) bool {
	if len(key.id) == 0 || len(key.id) > 512 {
		return false
	}
	mark := asked
	for _, raw := range outputs {
		mark = c.nextMark(mark, raw)
	}
	// Keep input and output independently shareable without changing either JSON encoding.
	var segments []*responseHistorySegment
	itemsCount := len(inputs) + len(outputs)
	if parent != nil {
		segments = parent.segments
		itemsCount += parent.itemCount
	}
	added := make([]*responseHistorySegment, 0, 2)
	var size int64
	for _, items := range [][]json.RawMessage{inputs, outputs} {
		if len(items) == 0 {
			continue
		}
		segment := &responseHistorySegment{origin: origin, items: items, bytes: 176 + int64(cap(items))*24 + int64(len(origin.Provider)+len(origin.Account)+len(origin.Model))}
		for _, raw := range items {
			segment.bytes += int64(cap(raw))
		}
		added = append(added, segment)
		size += segment.bytes
	}
	count := len(segments) + len(added)
	meta := int64(576 + len(key.scope) + len(key.id) + count*8)
	if size+meta > c.limit {
		// An oversized continuation must not leave an older entry under the
		// same response ID. A later request may reuse that ID, and serving the
		// stale entry would restore unrelated history.
		c.mu.Lock()
		if existing := c.items[key]; existing != nil {
			c.drop(existing)
		}
		c.mu.Unlock()
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.items[key]; existing != nil {
		if c.now().Sub(existing.Value.(*responseHistoryEntry).created) >= c.ttl {
			c.drop(existing)
		} else {
			return false
		}
	}
	for c.used+size+meta > c.limit && c.order.Len() > 0 {
		c.drop(c.order.Back())
	}
	if c.used+size+meta > c.limit {
		return false
	}
	e := &responseHistoryEntry{key: key, asked: asked, mark: mark, itemCount: itemsCount, created: c.now(), bytes: meta, refs: 1, segments: make([]*responseHistorySegment, count)}
	copy(e.segments, segments)
	copy(e.segments[len(segments):], added)
	for _, s := range e.segments {
		if s.refs == 0 {
			c.used += s.bytes
		}
		s.refs++
	}
	c.used += meta
	c.items[key] = c.order.PushFront(e)
	c.prefixes[asked] = e
	e.expiry = c.expirations.PushBack(e)
	if c.timer == nil {
		c.timer = time.AfterFunc(c.ttl, c.expire)
	}
	return true
}

func (c *responseHistoryCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = nil
	for c.expirations.Len() > 0 {
		entry := c.expirations.Front().Value.(*responseHistoryEntry)
		remaining := c.ttl - c.now().Sub(entry.created)
		if remaining > 0 {
			c.timer = time.AfterFunc(remaining, c.expire)
			break
		}
		c.drop(c.items[entry.key])
	}
}

func responseHistoryInput(value any) ([]any, bool) {
	switch input := value.(type) {
	case nil:
		return nil, true
	case string:
		return []any{map[string]any{"type": "message", "role": "user", "content": input}}, true
	case []any:
		for _, item := range input {
			if _, ok := item.(map[string]any); !ok {
				return nil, false
			}
		}
		return input, true
	default:
		return nil, false
	}
}

// A JSON byte needs at most six bytes when escaped. For histories well
// within the cache budget this avoids scanning all text before json.Marshal.
// Near the limit retain the original per-string estimate.
func historyStringUpperBound(s string) int64 { return 2 + 6*int64(len(s)) }

func responseHistoryFits(value any, limit int64) bool {
	remaining := limit
	if historyFitsEstimate(value, &remaining, 0, historyStringUpperBound) {
		return true
	}
	return remaining < 0 && historyFitsEstimate(value, &limit, 0, responseHistoryStringSize)
}

func historyFitsEstimate(value any, remaining *int64, depth int, stringSize func(string) int64) bool {
	if depth > 64 || *remaining < 0 {
		return false
	}
	*remaining -= 32
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			*remaining -= stringSize(key) + 8
			if !historyFitsEstimate(child, remaining, depth+1, stringSize) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !historyFitsEstimate(child, remaining, depth+1, stringSize) {
				return false
			}
		}
	case string:
		*remaining -= stringSize(v)
	case nil, bool, float64, int, int64, json.Number:
	default:
		return false
	}
	return *remaining >= 0
}

func responseHistoryStringSize(s string) int64 {
	n := int64(len(s) + 2)
	for _, b := range []byte(s) {
		switch {
		case b < 32 || b == '<' || b == '>' || b == '&':
			n += 5
		case b == '\\' || b == '"':
			n++
		}
	}
	return n + int64(strings.Count(s, "\u2028")+strings.Count(s, "\u2029"))*3
}

type responseHistoryLimitError struct{}

func (responseHistoryLimitError) Error() string {
	return "续接后的完整请求超过现有字节或 JSON 结构保护，请缩短历史或调整现有配置"
}

func responseHistoryWithinLimits(value any, maxBytes int64, maxItems, maxDepth int) bool {
	limit := maxBytes
	stringSize := historyStringUpperBound
	var items int
	var walk func(any, int) bool
	walk = func(value any, depth int) bool {
		if maxBytes < 0 || (maxItems > 0 && items > maxItems) {
			return false
		}
		switch v := value.(type) {
		case map[string]any:
			if maxDepth > 0 && depth > maxDepth {
				return false
			}
			items += 1 + len(v)*2
			maxBytes -= 2
			for k, child := range v {
				maxBytes -= stringSize(k) + 2
				if !walk(child, depth+1) {
					return false
				}
			}
		case []any:
			if maxDepth > 0 && depth > maxDepth {
				return false
			}
			items += len(v)
			maxBytes -= 2 + int64(len(v))
			for _, child := range v {
				if !walk(child, depth+1) {
					return false
				}
			}
		case string:
			maxBytes -= stringSize(v)
		case float64:
			maxBytes -= int64(len(strconv.FormatFloat(v, 'g', -1, 64)))
		case json.Number:
			maxBytes -= int64(len(v))
		default:
			maxBytes -= 5
		}
		return maxBytes >= 0 && (maxItems <= 0 || items <= maxItems)
	}
	if walk(value, 1) {
		return true
	}
	if maxBytes >= 0 {
		return false
	}
	// Only a byte-budget failure could be due to the conservative estimate.
	maxBytes, items, stringSize = limit, 0, responseHistoryStringSize
	return walk(value, 1)
}

func responseHistoryRawAllowed(raw []byte, remaining *int, bounded bool, maxDepth int) bool {
	depth := 2
	inString, escaped := false, false
	for _, ch := range raw {
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
			*remaining -= 1
		case '}', ']':
			depth--
		case ',', ':':
			*remaining -= 1
		}
		if (bounded && *remaining < 0) || (maxDepth > 0 && depth > maxDepth) {
			return false
		}
	}
	*remaining -= 1
	return !bounded || *remaining >= 0
}

func (s *Server) prepareResponseHistory(w http.ResponseWriter, r *http.Request, payload map[string]any, principal *Principal) (http.ResponseWriter, func(), error) {
	c := s.responseHistory
	noop := func() {}
	if !c.enabled() {
		return w, noop, nil
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/", principal.AppID, principal.UserID) + r.Header.Get("Authorization") + "\x00" + r.Header.Get("X-Api-Key")))
	scope := hex.EncodeToString(sum[:])
	history, _ := r.Context().Value(responseHistoryContextKey{}).(*responseHistoryReplay)
	if history == nil {
		history = &responseHistoryReplay{}
	}
	fresh, valid := responseHistoryInput(payload["input"])
	var parent *responseHistoryEntry
	if previous := payload["previous_response_id"]; previous != nil && previous != "" {
		id, ok := previous.(string)
		if !ok || !valid || len(id) > 512 {
			return w, noop, errors.New("previous_response_id 或 input 无效，请发送完整对话历史")
		}
		parent = c.acquire(responseHistoryKey{scope, id})
		if parent == nil {
			return w, noop, errors.New("找不到 previous_response_id：缓存可能已过期、被淘汰或服务已重启，请发送完整对话历史")
		}
		limit := s.o.cfg.MaxRequestBytes
		if limit <= 0 {
			limit = config.DefaultMaxRequestBytes
		}
		remainingBytes, remainingItems := limit, s.o.cfg.MaxJSONItems
		for _, segment := range parent.segments {
			for _, raw := range segment.items {
				remainingBytes -= int64(len(raw))
				if remainingBytes < 0 || !responseHistoryRawAllowed(raw, &remainingItems, s.o.cfg.MaxJSONItems > 0, s.o.cfg.MaxJSONDepth) {
					c.release(parent)
					return w, noop, responseHistoryLimitError{}
				}
			}
		}
		history.restored = make([]responseHistoryOrigin, 0, parent.itemCount)
		for _, segment := range parent.segments {
			for range segment.items {
				history.restored = append(history.restored, segment.origin)
			}
		}
		history.total = len(history.restored) + len(fresh)
		restoredItems := make([]any, 0, history.total)
		for _, segment := range parent.segments {
			for _, raw := range segment.items {
				v, err := decodeResponseItem(raw)
				item, ok := v.(map[string]any)
				if err != nil || !ok {
					c.release(parent)
					return w, noop, errors.New("续接历史不可用，请发送完整对话历史")
				}
				restoredItems = append(restoredItems, item)
			}
		}
		payload["input"] = append(restoredItems, fresh...)
		delete(payload, "previous_response_id")
		if !responseHistoryWithinLimits(payload, limit, s.o.cfg.MaxJSONItems, s.o.cfg.MaxJSONDepth) {
			c.release(parent)
			return w, noop, responseHistoryLimitError{}
		}
	}
	release := func() { c.release(parent) }
	store := payload["store"] != false
	if !store || !valid || !responseHistoryFits(fresh, c.limit) {
		return w, release, nil
	}
	inputs := make([]json.RawMessage, len(fresh))
	for i, item := range fresh {
		raw, err := json.Marshal(item)
		if err != nil {
			return w, release, nil
		}
		inputs[i] = raw
	}
	asked, marks := c.inputMarks(scope, parent, inputs)
	if parent == nil {
		shared, count := c.shareInput(scope, inputs, marks)
		if shared != nil {
			parent = shared
			inputs = append([]json.RawMessage(nil), inputs[count:]...)
		}
	}
	capture := &responseHistoryWriter{ResponseWriter: w, limit: responseHistoryCaptureLimit}
	var output http.ResponseWriter = capture
	if _, ok := w.(http.Flusher); ok {
		output = &responseHistoryFlushWriter{capture}
	}

	capture.publish = func() bool {
		if r.Context().Err() != nil || capture.failed || capture.status != http.StatusOK || capture.spool == nil {
			return false
		}
		id, result, ok := readResponseHistoryResult(capture.reader(), capture.Header().Get("Content-Type"))
		if !ok {
			return false
		}
		capture.saved = c.putTurn(responseHistoryKey{scope, id}, parent, asked, inputs, result, history.origin())
		capture.savedID = id
		return true
	}
	return output, func() {
		defer release()
		defer capture.close()
		if capture.failed {
			if capture.saved {
				c.mu.Lock()
				if e := c.items[responseHistoryKey{scope, capture.savedID}]; e != nil {
					c.drop(e)
				}
				c.mu.Unlock()
			}
			return
		}
		if !capture.published && r.Context().Err() == nil {
			capture.publish()
		}
	}, nil
}

type responseHistoryWriter struct {
	http.ResponseWriter
	file          *os.File
	spool         *historySpool
	stored        int64
	limit         int64
	kept          int64
	status        int
	failed        bool
	publish       func() bool
	published     bool
	saved         bool
	savedID       string
	events        responseHistoryEvents
	bodyMeta      responseHistoryJSON
	completeTried bool
}

func (w *responseHistoryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *responseHistoryWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *responseHistoryWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status == http.StatusOK && !w.failed && !w.published {
		if int64(len(p)) > w.limit-w.kept {
			w.failed = true
			w.close()
		} else {
			w.kept += int64(len(p))
			if w.spool == nil {
				w.spool = historySpools.Get().(*historySpool)
			}
			ready := false
			if strings.Contains(w.Header().Get("Content-Type"), "event-stream") {
				ready = w.captureEvents(p)
			} else {
				w.keep(p)
				if !w.completeTried {
					for _, ch := range p {
						w.bodyMeta.add(ch)
					}
					ready = w.bodyMeta.done
					w.completeTried = ready
				}
			}
			if w.failed {
				w.close()
			} else if ready && w.publish != nil {
				w.published = w.publish()
			}
		}
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil || n != len(p) {
		w.failed = true
	}
	return n, err
}

type historySpool struct {
	buf     [16 << 10]byte
	event   [4 << 10]byte
	n, held int
	large   bool
	line    bool
}

var historySpools = sync.Pool{New: func() any { return new(historySpool) }}

func (w *responseHistoryWriter) reader() io.Reader {
	tail := bytes.NewReader(w.spool.buf[:w.spool.n])
	if w.file == nil {
		return tail
	}
	return io.MultiReader(io.NewSectionReader(w.file, 0, w.stored), tail)
}

func (w *responseHistoryWriter) keep(p []byte) {
	s := w.spool
	for len(p) > 0 && !w.failed {
		part := p
		if s.n != 0 || len(p) < len(s.buf) {
			n := copy(s.buf[s.n:], p)
			s.n += n
			p = p[n:]
			if s.n < len(s.buf) {
				return
			}
			part = s.buf[:]
			s.n = 0
		} else {
			p = nil
		}
		if w.file == nil {
			f, err := os.CreateTemp("", "work2api-prevresp-*")
			if err != nil {
				w.failed = true
				return
			}
			w.file = f
			_ = os.Remove(f.Name())
		}
		n, err := w.file.Write(part)
		if err != nil || n != len(part) {
			w.failed = true
			return
		}
		w.stored += int64(n)
	}
}

// Keep ambiguous and large frames intact. Dropped deltas still count against the wire limit.
func (w *responseHistoryWriter) captureEvents(p []byte) bool {
	s := w.spool
	ready := false
	for len(p) > 0 && !w.failed {
		i := bytes.IndexByte(p, '\n')
		end := len(p)
		if i >= 0 {
			end = i + 1
		}
		line := p[:end]
		p = p[end:]
		if !s.large && s.held+end > len(s.event) {
			w.keep(s.event[:s.held])
			w.events.observe(s.event[:s.held])
			s.large = true
		}
		if s.large {
			w.keep(line)
			if w.events.observe(line) {
				ready = true
			}
		} else {
			s.held += copy(s.event[s.held:], line)
		}
		if i < 0 {
			if len(line) > 1 || line[0] != '\r' {
				s.line = true
			}
			break
		}
		blank := !s.line && (i == 0 || i == 1 && line[0] == '\r')
		s.line = false
		if !blank {
			continue
		}
		if !s.large {
			frame := s.event[:s.held]
			if keepHistoryFrame(frame) {
				w.keep(frame)
				if w.events.observe(frame) {
					ready = true
				}
			}
		}
		s.large = false
		s.held = 0
	}
	return ready
}

func keepHistoryFrame(frame []byte) bool {
	// Match only the compact, single-data-line form also skipped by the final decoder.
	data := frame
	if bytes.HasPrefix(data, []byte("event:")) {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	if payload, ok := bytes.CutPrefix(data, []byte("data:")); ok {
		line, rest, _ := bytes.Cut(payload, []byte{'\n'})
		if (bytes.Equal(rest, []byte("\n")) || bytes.Equal(rest, []byte("\r\n"))) && responseHistoryIgnorableEvent(bytes.TrimSpace(line)) {
			return false
		}
	}
	for _, kind := range [...]string{"response.output_item.done", "response.completed", "response.incomplete", "response.failed", "error"} {
		if bytes.Contains(frame, []byte(kind)) {
			return true
		}
	}
	// Escaped event names need decoding, but escaped HTML in ordinary deltas does not.
	for {
		i := bytes.Index(frame, []byte("\\u00"))
		if i < 0 {
			return false
		}
		frame = frame[i+4:]
		if len(frame) < 2 {
			return true
		}
		code, err := strconv.ParseUint(string(frame[:2]), 16, 8)
		if err != nil || code == '.' || code == '_' || code >= 'a' && code <= 'z' {
			return true
		}
	}
}

func (w *responseHistoryWriter) close() {
	if w.spool != nil {
		*w.spool = historySpool{}
		historySpools.Put(w.spool)
		w.spool = nil
	}
	if w.file != nil {
		name := w.file.Name()
		_ = w.file.Close()
		_ = os.Remove(name)
		w.file = nil
	}
}

type responseHistoryFlushWriter struct{ *responseHistoryWriter }

func (w *responseHistoryFlushWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil {
		w.failed = true
	}
	return err
}
func (w *responseHistoryFlushWriter) Flush() { _ = w.FlushError() }

func readResponseHistoryResult(reader io.Reader, contentType string) (string, []json.RawMessage, bool) {
	type response struct {
		ID     string            `json:"id"`
		Object string            `json:"object"`
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
	}

	valid := func(r response) bool {
		if r.ID == "" || len(r.ID) > 512 || (r.Object != "" && r.Object != "response") || (r.Status != "completed" && r.Status != "incomplete") || r.Output == nil {
			return false
		}
		for _, raw := range r.Output {
			if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
				return false
			}
		}
		return true
	}
	if !strings.Contains(contentType, "event-stream") {
		var result response
		dec := json.NewDecoder(reader)
		if dec.Decode(&result) != nil || !valid(result) {
			return "", nil, false
		}
		var extra any
		if dec.Decode(&extra) != io.EOF {
			return "", nil, false
		}
		return result.ID, result.Output, true
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), responseHistoryCaptureLimit)
	var final response
	var data []byte
	var eventName []byte
	done := map[int]json.RawMessage{}
	consume := func() bool {
		if len(data) == 0 || responseHistoryIgnorableEvent(data) {
			return true
		}
		var event struct {
			Type     string          `json:"type"`
			Response response        `json:"response"`
			Index    int             `json:"output_index"`
			Item     json.RawMessage `json:"item"`
		}
		if json.Unmarshal(data, &event) != nil {
			return true
		}
		if event.Type == "" {
			event.Type = string(eventName)
		}
		switch event.Type {
		case "response.failed", "error":
			return false
		case "response.output_item.done":
			if event.Index >= 0 && len(event.Item) > 0 {
				done[event.Index] = event.Item
			}
		case "response.completed", "response.incomplete":
			final = event.Response
			if final.Status == "" {
				final.Status = strings.TrimPrefix(event.Type, "response.")
			}
			if final.Output == nil && len(done) > 0 {
				indices := make([]int, 0, len(done))
				for index := range done {
					indices = append(indices, index)
				}
				sort.Ints(indices)
				for i, index := range indices {
					if i != index {
						return false
					}
					final.Output = append(final.Output, done[index])
				}
			}
		}
		return true
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if !consume() {
				return "", nil, false
			}
			if cap(data) > 64<<10 {
				data = nil
			} else {
				data = data[:0]
			}
			eventName = eventName[:0]
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			eventName = eventName[:0]
			if name := bytes.TrimSpace(line[6:]); len(name) <= 128 {
				eventName = append(eventName, name...)
			}
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			field := line[5:]
			if len(field) > 0 && field[0] == ' ' {
				field = field[1:]
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			if len(data)+len(field) > responseHistoryCaptureLimit {
				return "", nil, false
			}
			data = append(data, field...)
		}
	}
	// An unterminated SSE frame is not an acknowledged terminal response.
	return final.ID, final.Output, scanner.Err() == nil && valid(final)
}

// The JSON type takes precedence over the SSE name. Only fast-path the
// compact first/last field forms emitted by upstream and by our bridge.
func responseHistoryIgnorableEvent(data []byte) bool {
	var name []byte
	if rest, ok := bytes.CutPrefix(data, []byte(`{"type":"`)); ok {
		name, _, _ = bytes.Cut(rest, []byte(`"`))
	} else if rest, ok := bytes.CutSuffix(data, []byte(`"}`)); ok {
		last := rest[max(0, len(rest)-64):]
		if i := bytes.LastIndex(last, []byte(`,"type":"`)); i >= 0 {
			name = last[i+len(`,"type":"`):]
		}
	}
	switch string(name) {
	case "response.created", "response.in_progress", "response.queued", "response.output_item.added",
		"response.content_part.added", "response.output_text.delta", "response.output_text.done",
		"response.refusal.delta", "response.refusal.done", "response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.reasoning_text.delta",
		"response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.content_part.done":
		return true
	default:
		return false
	}
}

// Only top-level JSON type and SSE framing are retained; response bodies stay on disk.
type responseHistoryJSON struct {
	depth                                                int
	inString, escaped, capture, keyString, wantKey, done bool
	key, kind                                            string
	token                                                []byte
}

func (j *responseHistoryJSON) add(ch byte) {
	if j.inString {
		if j.capture {
			if len(j.token) < 128 {
				j.token = append(j.token, ch)
			} else {
				j.capture = false
			}
		}
		if j.escaped {
			j.escaped = false
			return
		}
		if ch == '\\' {
			j.escaped = true
			return
		}
		if ch != '"' {
			return
		}
		j.inString = false
		if j.capture {
			value := ""
			if bytes.IndexByte(j.token, '\\') >= 0 {
				_ = json.Unmarshal(j.token, &value)
			} else {
				switch string(j.token) {
				case `"type"`:
					value = "type"
				case `"response.completed"`:
					value = "response.completed"
				case `"response.incomplete"`:
					value = "response.incomplete"
				case `""`:
				default:
					value = "other"
				}
			}
			if j.keyString {
				j.key = ""
				if value == "type" {
					j.key = "type"
				}
				j.wantKey = false
			} else {
				j.kind = value
			}
		} else if j.keyString {
			j.key = ""
			j.wantKey = false
		}
		return
	}
	switch ch {
	case '"':
		j.inString = true
		j.keyString = j.depth == 1 && j.wantKey
		j.capture = j.keyString || j.depth == 1 && j.key == "type"
		if j.depth == 1 && !j.wantKey && j.key == "type" {
			j.kind = ""
		}
		j.token = j.token[:0]
		if j.capture {
			j.token = append(j.token, ch)
		}
	case '{', '[':
		if j.depth == 1 && j.key == "type" {
			j.kind = ""
		}
		j.depth++
		if j.depth == 1 {
			j.wantKey = ch == '{'
		}
	case '}', ']':
		j.depth--
		if j.depth == 0 {
			j.done = true
		}
	case ',':
		if j.depth == 1 {
			j.wantKey = true
			j.key = ""
		}
	case ':', ' ', '\t', '\r', '\n':
	default:
		if j.depth == 1 && j.key == "type" {
			j.kind = ""
		}
	}
}

type responseHistoryEvents struct {
	header, name          []byte
	field                 byte
	line, data, skipSpace bool
	json                  responseHistoryJSON
}

func (e *responseHistoryEvents) observe(p []byte) bool {
	ready := false
	for _, ch := range p {
		if ch == '\r' {
			continue
		}
		if ch == '\n' {
			if !e.line {
				kind := e.json.kind
				if kind == "" {
					kind = strings.TrimSpace(string(e.name))
				}
				ready = ready || e.data && (kind == "response.completed" || kind == "response.incomplete")
				e.name = e.name[:0]
				e.data = false
				token := e.json.token[:0]
				e.json = responseHistoryJSON{token: token}
			} else if e.field == 2 {
				e.json.add('\n')
			}
			e.header = e.header[:0]
			e.field = 0
			e.line = false
			e.skipSpace = false
			continue
		}
		e.line = true
		if e.field == 0 {
			if ch == ':' {
				switch string(e.header) {
				case "event":
					e.field = 1
					e.name = e.name[:0]
				case "data":
					e.field = 2
					e.data = true
				default:
					e.field = 3
				}
				e.skipSpace = true
			} else if len(e.header) < 6 {
				e.header = append(e.header, ch)
			} else {
				e.field = 3
			}
			continue
		}
		if e.skipSpace {
			e.skipSpace = false
			if ch == ' ' {
				continue
			}
		}
		switch e.field {
		case 1:
			if len(e.name) < 128 {
				e.name = append(e.name, ch)
			}
		case 2:
			e.json.add(ch)
		}
	}
	return ready
}
