package streamwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

type responseLimitKey struct{}
type bufferedResponseLimitKey struct{}

const DefaultMaxLineBytes = 40 << 20
const DefaultMaxEventBytes = DefaultMaxLineBytes
const DefaultResponseBytes = 128 << 20

const (
	MaxReplyText        = 64 << 20
	MaxReplyItems       = 1 << 16
	MaxReplyBytes       = 256 << 20
	MaxTranslatedStream = 1 << 30
)

var ErrResponseTooLarge = errors.New("upstream response exceeds configured byte limit")
var ErrSSEEventTooLarge = errors.New("upstream SSE event exceeds byte limit")
var ErrReplyLimit = fmt.Errorf("上游回复超过网关可保留的内容或项目上限: %w", ErrResponseTooLarge)

// ReplyBudget counts data retained for closing events, not ordinary SSE
// framing or already delivered Chat text.
type ReplyBudget struct {
	text, total, items int
}

func (b *ReplyBudget) Keep(text, extra, items int) error {
	if text > MaxReplyText-b.text || items > MaxReplyItems-b.items || text+extra+items*256 > MaxReplyBytes-b.total {
		return ErrReplyLimit
	}
	b.text += text
	b.items += items
	b.total += text + extra + items*256
	return nil
}

// SSEEventBudget bounds one event, not an entire response. Counting all lines
// also covers comments and repeated/unknown fields. ScanLines strips CRLF, so
// reserve two delimiter bytes per line conservatively.
type SSEEventBudget struct{ bytes int }

func (b *SSEEventBudget) AddLine(line string) error {
	if line == "" {
		b.bytes = 0
		return nil
	}
	if len(line)+2 > DefaultMaxEventBytes-b.bytes {
		return ErrSSEEventTooLarge
	}
	b.bytes += len(line) + 2
	return nil
}

func WithResponseLimit(ctx context.Context, limit int64) context.Context {
	if limit == 0 {
		buffered := ResponseLimit(ctx)
		if buffered == 0 {
			buffered, _ = ctx.Value(bufferedResponseLimitKey{}).(int64)
		}
		if buffered <= 0 {
			buffered = DefaultResponseBytes
		}
		ctx = context.WithValue(ctx, bufferedResponseLimitKey{}, buffered)
	}
	return context.WithValue(ctx, responseLimitKey{}, limit)
}

func ResponseLimit(ctx context.Context) int64 {
	if n, ok := ctx.Value(responseLimitKey{}).(int64); ok && n >= 0 {
		return n
	}
	return DefaultResponseBytes
}

func LimitReader(ctx context.Context, r io.Reader) io.Reader {
	limit := ResponseLimit(ctx)
	if limit == 0 {
		return r
	}
	return &responseReader{r: r, left: limit}
}

// ReadAndCloseErrorBody limits diagnostic reads separately from long-lived generation streams.
func ReadAndCloseErrorBody(ctx context.Context, body io.ReadCloser) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = body.Close() })
	defer func() {
		if stop() {
			_ = body.Close()
		}
	}()
	data, err := io.ReadAll(LimitReader(bufferedContext(ctx, 1<<20), body))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

func bufferedContext(ctx context.Context, limit int64) context.Context {
	current := ResponseLimit(ctx)
	if current == 0 {
		current, _ = ctx.Value(bufferedResponseLimitKey{}).(int64)
		if current <= 0 {
			current = DefaultResponseBytes
		}
	}
	if limit > 0 && limit < current {
		current = limit
	}
	return WithResponseLimit(ctx, current)
}

// BufferedReader restores the whole-response limit for callers aggregating a stream.
func BufferedReader(ctx context.Context, r io.Reader, limit int64) io.Reader {
	if ResponseLimit(ctx) == 0 || limit > 0 {
		ctx = bufferedContext(ctx, limit)
	}
	return LimitReader(ctx, r)
}

// ReadBody bounds buffered responses even in an unbounded SSE context.
func ReadBody(ctx context.Context, body io.ReadCloser, limit int64) ([]byte, error) {
	ctx = bufferedContext(ctx, limit)
	watch := NewWatch(body, ctx, 0, 0)
	defer watch.Close()
	data, err := io.ReadAll(watch.Reader(body))
	if breach := watch.Err(); breach != nil {
		return nil, breach
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

type responseReader struct {
	r    io.Reader
	left int64
}

func (r *responseReader) Read(p []byte) (int, error) {
	if int64(len(p)) > r.left+1 {
		p = p[:r.left+1]
	}
	n, err := r.r.Read(p)
	if int64(n) > r.left {
		return 0, ErrResponseTooLarge
	}
	r.left -= int64(n)
	return n, err
}
