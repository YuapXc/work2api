package protocol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

var errStreamUpstreamFailure = errors.New("upstream stream failure delivered")

var errStreamNormalTermination = errors.New("upstream stream terminated normally")

var errSSEUnexpectedEOF = errors.New("unexpected end of SSE stream")

var ErrToolArgumentsLoop = errors.New("上游工具参数连续空白过长，已结束本次回复，请检查后重新发起请求")

// Older calls normally finish before a new batch of parallel tools starts.
const maxGuardCalls = 64

type ToolArgumentGuard struct {
	calls map[string]*argumentBlankRun
}
type argumentBlankRun struct {
	id             string
	n, digits, hex int
	escaped        bool
	recent         string
	repeatedBytes  int
	repeatedCycles int
}

func guardToken(s string) string {
	if len(s) <= 256 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "\xff" + string(sum[:])
}

func (g *ToolArgumentGuard) Add(key, text string, jsonText bool) bool {
	return g.add(key, "", text, jsonText)
}

func (g *ToolArgumentGuard) add(key, id, text string, jsonText bool) bool {
	if text == "" && id == "" {
		return false
	}
	key, id = guardToken(key), guardToken(id)
	if g.calls == nil {
		g.calls = map[string]*argumentBlankRun{}
	}
	r := g.calls[key]
	if r == nil {
		if len(g.calls) >= maxGuardCalls {
			clear(g.calls)
		}
		r = &argumentBlankRun{}
		g.calls[key] = r
	}
	if id != "" {
		if r.id != "" && r.id != id {
			*r = argumentBlankRun{}
		}
		r.id = id
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case r.digits > 0:
			v := -1
			switch {
			case c >= '0' && c <= '9':
				v = int(c - '0')
			case c >= 'a' && c <= 'f':
				v = int(c-'a') + 10
			case c >= 'A' && c <= 'F':
				v = int(c-'A') + 10
			}
			if v < 0 {
				r.digits, r.n = 0, 0
				continue
			}
			r.hex = r.hex<<4 | v
			r.digits++
			if r.digits <= 4 {
				continue
			}
			r.digits = 0
			if r.hex == ' ' || r.hex == '\t' || r.hex == '\n' || r.hex == '\r' {
				r.n++
			} else {
				r.n = 0
			}
		case r.escaped:
			r.escaped = false
			switch c {
			case 'n', 't', 'r':
				r.n++
			case 'u':
				r.digits, r.hex = 1, 0
				continue
			default:
				r.n = 0
			}
		case jsonText && c == '\\':
			r.escaped = true
			continue
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			r.n++
		default:
			r.n = 0
		}
		if r.n >= 32768 {
			return true
		}
	}
	if hasWordBearingText(text) {
		token := guardToken(text)
		if token == r.recent {
			r.repeatedBytes += len(text)
			r.repeatedCycles++
		} else {
			r.recent = token
			r.repeatedBytes = len(text)
			r.repeatedCycles = 1
		}
		if r.repeatedBytes >= 16<<10 && r.repeatedCycles >= 4 {
			return true
		}
	}
	return false
}

func (g *ToolArgumentGuard) Reset(key string) {
	if g == nil || g.calls == nil {
		return
	}
	delete(g.calls, guardToken(key))
}

func hasWordBearingText(text string) bool {
	letters := 0
	for _, r := range text {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' {
			letters++
			if letters >= 2 {
				return true
			}
		}
		if r >= 0x80 && utf8.ValidRune(r) {
			return true
		}
	}
	return false
}

func (g *ToolArgumentGuard) frame(from Protocol, name string, value map[string]any) bool {
	switch from {
	case Chat:
		return g.Chat(value)
	case Anthropic:
		if name == "content_block_start" || name == "content_block_stop" {
			if index := jsonutil.IntAt(value, "index"); index >= 0 {
				g.Reset(fmt.Sprint(index))
			}
		}
		delta := jsonutil.MapAt(value, "delta")
		if jsonutil.StringAt(delta, "type") == "input_json_delta" {
			return g.Add(fmt.Sprint(value["index"]), jsonutil.StringAt(delta, "partial_json"), true)
		}
	case Responses:
		typ := jsonutil.FirstString(jsonutil.StringAt(value, "type"), name)
		if typ == "response.output_item.added" || typ == "response.output_item.done" {
			g.Reset(responseToolKey(value, jsonutil.MapAt(value, "item")))
		}
		if typ == "response.custom_tool_call_input.delta" || typ == "response.function_call_arguments.delta" {
			return g.Add(responseToolKey(value, nil), jsonutil.StringAt(value, "delta"), typ == "response.function_call_arguments.delta")
		}
	}
	return false
}

func (g *ToolArgumentGuard) Chat(chunk map[string]any) bool {
	choices, _ := chunk["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		calls, _ := delta["tool_calls"].([]any)
		if g.Calls(choice["index"], calls) {
			return true
		}
		fn, _ := delta["function_call"].(map[string]any)
		args, _ := fn["arguments"].(string)
		if args != "" && g.Add(fmt.Sprint(choice["index"], "/legacy"), args, true) {
			return true
		}
	}
	return false
}

func (g *ToolArgumentGuard) Calls(choice any, calls []any) bool {
	if choice == nil {
		choice = 0
	}
	for _, raw := range calls {
		call, _ := raw.(map[string]any)
		fn, _ := call["function"].(map[string]any)
		args, _ := fn["arguments"].(string)
		key := fmt.Sprint(choice, "/", call["index"])
		id, _ := call["id"].(string)
		if g.add(key, id, args, true) {
			return true
		}
	}
	return false
}

type downstreamStreamError struct{ error }

func (e downstreamStreamError) Unwrap() error { return e.error }

type streamTermination uint8

const (
	streamOpen streamTermination = iota
	streamNormalTermination
	streamErrorTermination
)

type bridgeStreamEvent struct {
	ReasoningContext string
	NativeThinking   map[string]any
	SealSource       Protocol
	Kind             string
	ResponseID       string
	Model            string
	Text             string
	Signature        string
	ToolKey          string
	ToolID           string
	ToolName         string
	Stop             string
	Error            string
	ErrorType        string
	ErrorCode        any
	ErrorStatus      int
	Encrypted        string
	Usage            *Usage
}

func transcodeStream(w http.ResponseWriter, reader io.Reader, from, to Protocol, model string) error {
	_, _, err := transcodeStreamWithUsage(w, reader, from, to, model)
	return err
}

func transcodeStreamWithUsage(w http.ResponseWriter, reader io.Reader, from, to Protocol, model string) (Usage, bool, error) {
	return TranscodeStream(context.Background(), w, reader, from, to, model)
}

// TranscodeStream is the request-aware form used by the
// gateway. A cancelled client must not receive a synthetic upstream error
// after its connection has gone away.
func TranscodeStream(ctx context.Context, w http.ResponseWriter, reader io.Reader, from, to Protocol, model string) (Usage, bool, error) {
	return TranscodeStreamWithRewrite(ctx, w, reader, from, to, model, nil)
}

// TranscodeStreamWithRewrite normalizes decoded upstream events before conversion.
// The rewrite receives nil at a Chat terminal marker.
func TranscodeStreamWithRewrite(ctx context.Context, w http.ResponseWriter, reader io.Reader, from, to Protocol, model string, rewrite func(map[string]any) error) (Usage, bool, error) {
	if _, ok := w.(http.Flusher); !ok {
		return Usage{}, false, fmt.Errorf("response writer does not support streaming")
	}
	parser := &bridgeStreamParser{
		generationCtx:          ctx,
		rewrite:                rewrite,
		protocol:               from,
		translateResponseCalls: from == Responses && to != Responses,
		tools:                  map[string]bool{},
		toolIDs:                map[string]string{},
		toolNames:              map[string]string{},
		responseArgs:           map[string]bool{},
		responseReasoning:      map[string]bool{},
	}
	emitter := newBridgeStreamEmitter(w, w, to, model)
	var translatedBytes int64
	termination := streamOpen
	batch := &sseBatch{src: streamwatch.SSEReader(reader), flush: emitter.flush}
	emitter.flush = batch.mark
	readErr := readSSEWithHeartbeat(batch, func() error {
		if !emitter.started || emitter.done {
			return nil
		}
		if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
			return downstreamStreamError{err}
		}
		batch.pending = true
		return batch.settle()
	}, func(eventName, data string) error {
		translatedBytes += int64(len(data))
		if translatedBytes > streamwatch.MaxTranslatedStream {
			return streamwatch.ErrReplyLimit
		}
		events, err := parser.Parse(eventName, data)
		if err != nil {
			if errors.Is(err, streamwatch.ErrReplyLimit) {
				for _, event := range events {
					if event.Usage != nil {
						_ = emitter.Emit(event)
					}
				}
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			termination = streamErrorTermination
			if emitErr := emitter.Emit(bridgeStreamEvent{Kind: "error", Error: err.Error(), ErrorType: "upstream_error"}); emitErr != nil {
				return emitErr
			}
			return errStreamUpstreamFailure
		}
		for i, event := range events {
			switch event.Kind {
			case "done":
				termination = streamNormalTermination
			case "error":
				termination = streamErrorTermination
				if ctx.Err() != nil {
					return ctx.Err()
				}
				streamwatch.StreamError(ctx, event.ErrorStatus)
			}
			if err := emitter.Emit(event); err != nil {
				// The whole frame was parsed even if delivering its delta failed.
				for _, remaining := range events[i+1:] {
					if remaining.Kind == "usage" {
						_ = emitter.Emit(remaining)
					}
				}
				return err
			}
			if event.Kind == "done" {
				return errStreamNormalTermination
			}
		}
		return nil
	})
	emitter.flush = batch.flush
	if err := batch.settle(); err != nil {
		return emitter.usage, emitter.usageReported, err
	}
	if readErr != nil {
		if errors.Is(readErr, errStreamNormalTermination) {
			return emitter.usage, emitter.usageReported, nil
		}
		var delivery downstreamStreamError
		if ClientCanceled(ctx, readErr) || errors.As(readErr, &delivery) {
			return emitter.usage, emitter.usageReported, readErr
		}
		if termination == streamOpen {
			if emitErr := emitUnexpectedStreamError(emitter, readErr); emitErr != nil {
				return emitter.usage, emitter.usageReported, emitErr
			}
		}
		return emitter.usage, emitter.usageReported, readErr
	}
	if termination == streamOpen && parser.confirmedChatFinish(emitter.usage.FinishReason) {
		if parser.rewrite != nil {
			if err := parser.rewrite(nil); err != nil {
				termination = streamErrorTermination
				if emitErr := emitter.Emit(bridgeStreamEvent{Kind: "error", Error: err.Error(), ErrorType: "upstream_error"}); emitErr != nil {
					return emitter.usage, emitter.usageReported, emitErr
				}
				return emitter.usage, emitter.usageReported, errStreamUpstreamFailure
			}
		}
		if err := emitter.Emit(bridgeStreamEvent{Kind: "done"}); err != nil {
			return emitter.usage, emitter.usageReported, err
		}
		return emitter.usage, emitter.usageReported, nil
	}
	if termination == streamNormalTermination {
		return emitter.usage, emitter.usageReported, nil
	}
	if termination == streamErrorTermination {
		return emitter.usage, emitter.usageReported, errStreamUpstreamFailure
	}
	if ClientCanceled(ctx, nil) {
		return emitter.usage, emitter.usageReported, ctx.Err()
	}
	if err := emitUnexpectedStreamError(emitter, errSSEUnexpectedEOF); err != nil {
		return emitter.usage, emitter.usageReported, err
	}
	return emitter.usage, emitter.usageReported, errSSEUnexpectedEOF
}

func emitUnexpectedStreamError(emitter *bridgeStreamEmitter, cause error) error {
	if errors.Is(cause, streamwatch.ErrReplyLimit) {
		return emitter.emitError(bridgeStreamEvent{Kind: "error", Error: "上游回复超过网关可保留的内容或项目上限", ErrorType: "response_too_large", ErrorCode: "response_too_large", ErrorStatus: 502})
	}
	message := "upstream SSE stream ended before a terminal event"
	if cause != nil && !errors.Is(cause, errSSEUnexpectedEOF) {
		message = fmt.Sprintf("upstream SSE stream failed: %v", cause)
	}
	err := emitter.Emit(bridgeStreamEvent{Kind: "error", Error: message, ErrorType: "upstream_error"})
	if errors.Is(err, errStreamUpstreamFailure) {
		return nil
	}
	return err
}

func StreamFailureDelivered(err error) bool { return errors.Is(err, errStreamUpstreamFailure) }

func ClientCanceled(ctx context.Context, streamErr error) bool {
	if StreamFailureDelivered(streamErr) {
		return false
	}
	if errors.Is(streamErr, context.Canceled) {
		return true
	}
	return ctx != nil && ctx.Err() != nil
}

// Flush completed events before waiting for more bytes, without a timer.
type sseBatch struct {
	src     io.Reader
	flush   func() error
	pending bool
}

func (b *sseBatch) mark() error {
	b.pending = true
	return nil
}

func (b *sseBatch) settle() error {
	if !b.pending {
		return nil
	}
	b.pending = false
	if err := b.flush(); err != nil {
		return downstreamStreamError{err}
	}
	return nil
}

func (b *sseBatch) Read(p []byte) (int, error) {
	if err := b.settle(); err != nil {
		return 0, err
	}
	return b.src.Read(p)
}

func forwardSSEWithUsage(w http.ResponseWriter, reader io.Reader, protocol Protocol, model string) (Usage, bool, error) {
	return ForwardStream(context.Background(), w, reader, protocol, model)
}

func ForwardStream(ctx context.Context, w http.ResponseWriter, reader io.Reader, protocol Protocol, model string) (Usage, bool, error) {
	return forwardStream(ctx, w, reader, protocol, model, nil, false)
}

func ForwardStreamWithSafeErrors(ctx context.Context, w http.ResponseWriter, reader io.Reader, protocol Protocol, model string) (Usage, bool, error) {
	return forwardStream(ctx, w, reader, protocol, model, nil, true)
}

func ForwardChatStreamWithRewrite(ctx context.Context, w http.ResponseWriter, reader io.Reader, model string, rewrite func(map[string]any) (bool, error)) (Usage, bool, error) {
	return forwardStream(ctx, w, reader, Chat, model, rewrite, false)
}

func forwardStream(ctx context.Context, w http.ResponseWriter, reader io.Reader, protocol Protocol, model string, rewrite func(map[string]any) (bool, error), safeErrors bool) (Usage, bool, error) {
	if _, ok := w.(http.Flusher); !ok {
		return Usage{}, false, fmt.Errorf("response writer does not support streaming")
	}
	observer := newStreamUsageObserver(protocol)
	observer.parser.generationCtx = ctx
	buffer, release := streamwatch.BorrowLineBuffer()
	defer release()
	batch := &sseBatch{src: streamwatch.SSEReader(reader), flush: http.NewResponseController(w).Flush}
	var copyErr error
	var encoded []byte
	var rewriteErr error
	if protocol == Responses {
		var completed completedItems
		observer.parser.captureResponsesEvent = func(kind string, event map[string]any) {
			encoded = completed.fill(kind, event, observer.frameBytes)
		}
	}
	if protocol == Chat && rewrite != nil {
		observer.parser.rewrite = func(value map[string]any) error {
			var changed bool
			changed, rewriteErr = rewrite(value)
			if changed && rewriteErr == nil {
				encoded, rewriteErr = json.Marshal(value)
			}
			return nil
		}
	}
	observer.onFrame = func(frame []byte) error {
		if protocol == Chat && observer.parseErr != nil {
			return observer.parseErr
		}
		if rewriteErr != nil {
			return downstreamStreamError{rewriteErr}
		}
		if observer.empty && protocol == Chat {
			batch.pending = false
			emitter := newBridgeStreamEmitter(w, w, protocol, model)
			return emitter.Emit(bridgeStreamEvent{Kind: "error", Error: "upstream returned an empty Chat stream without finish_reason", ErrorType: "empty_response"})
		}
		if encoded != nil {
			frame = ReplaceSSEData(frame, encoded)
			encoded = nil
		}
		if observer.loop {
			return nil
		}
		n, err := w.Write(frame)
		if err == nil && n != len(frame) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return downstreamStreamError{err}
		}
		return batch.mark()
	}
	if safeErrors {
		forward := observer.onFrame
		observer.onFrame = func(frame []byte) error {
			if observer.parseErr != nil {
				return observer.parseErr
			}
			if observer.error || bytes.HasPrefix(bytes.TrimSpace(frame), []byte("{")) {
				batch.pending = false
				emitter := newBridgeStreamEmitter(w, w, protocol, model)
				return emitter.Emit(bridgeStreamEvent{Kind: "error", Error: "upstream stream failed", ErrorType: "upstream_error"})
			}
			return forward(frame)
		}
	}
	for {
		n, readErr := batch.Read(buffer)
		if n > 0 {
			if ctx.Err() != nil {
				copyErr = ctx.Err()
				break
			}
			_, observeErr := observer.Write(buffer[:n])
			if observeErr != nil {
				copyErr = observeErr
				break
			}
			if observer.NormalTermination() || observer.ErrorTermination() {
				break
			}
		}
		if readErr != nil {
			if readErr == io.EOF && protocol == Chat && !ClientCanceled(ctx, nil) && observer.ParseError() == nil {
				copyErr = observer.finishChatRelay()
			} else if !errors.Is(readErr, io.EOF) {
				copyErr = readErr
			}
			break
		}
		if ctx.Err() != nil {
			copyErr = ctx.Err()
			break
		}
	}
	if err := batch.settle(); err != nil {
		return observer.Finish(), observer.Reported(), err
	}
	usage := observer.Finish()
	if observer.loop && copyErr == nil {
		err := newBridgeStreamEmitter(w, w, protocol, model).emitError(toolLoopEvent())
		if err != nil {
			return usage, observer.Reported(), err
		}
		return usage, observer.Reported(), ErrToolArgumentsLoop
	}
	if observer.ErrorTermination() {
		if copyErr != nil {
			return usage, observer.Reported(), copyErr
		}
		return usage, observer.Reported(), errStreamUpstreamFailure
	}
	if observer.NormalTermination() && observer.ParseError() == nil {
		return usage, observer.Reported(), copyErr
	}
	var delivery downstreamStreamError
	if ClientCanceled(ctx, copyErr) || errors.As(copyErr, &delivery) {
		if copyErr == nil {
			copyErr = ctx.Err()
		}
		return usage, observer.Reported(), copyErr
	}
	cause := observer.ParseError()
	if copyErr != nil {
		cause = copyErr
	}
	if cause == nil {
		cause = errSSEUnexpectedEOF
	}
	emitter := newBridgeStreamEmitter(w, w, protocol, model)
	if safeErrors {
		return usage, observer.Reported(), emitter.Emit(bridgeStreamEvent{Kind: "error", Error: "upstream stream interrupted", ErrorType: "upstream_error"})
	}
	if err := emitUnexpectedStreamError(emitter, cause); err != nil {
		return usage, observer.Reported(), err
	}
	return usage, observer.Reported(), cause
}

func (observer *streamUsageObserver) finishChatRelay() error {
	tail := bytes.TrimSpace(observer.buffer)
	if !bytes.Equal(tail, []byte("data: [DONE]")) {
		if len(tail) != 0 || !observer.parser.confirmedChatFinish(observer.usage.FinishReason) {
			return errSSEUnexpectedEOF
		}
	}
	observer.buffer, observer.scan = nil, 0
	_, err := observer.Write([]byte("data: [DONE]\n\n"))
	return err
}

// SSEData borrows a single data field and joins only multiline payloads.
func SSEData(frame []byte) []byte {
	var first, joined []byte
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		part := bytes.TrimSpace(line[5:])
		if first == nil {
			first = part
			continue
		}
		if joined == nil {
			joined = make([]byte, 0, len(frame))
			joined = append(joined, first...)
		}
		joined = append(joined, '\n')
		joined = append(joined, part...)
	}
	if joined != nil {
		return bytes.TrimSpace(joined)
	}
	return first
}

func ReplaceSSEData(frame, payload []byte) []byte {
	out := make([]byte, 0, len(payload)+len("data: \n\n"))
	for len(frame) > 0 {
		line, rest, _ := bytes.Cut(frame, []byte("\n"))
		frame = rest
		if !bytes.HasPrefix(line, []byte("data:")) && len(bytes.TrimSpace(line)) > 0 {
			out = append(out, line...)
			out = append(out, '\n')
		}
	}
	out = append(out, "data: "...)
	out = append(out, payload...)
	return append(out, '\n', '\n')
}

type streamUsageObserver struct {
	frameBytes int
	onFrame    func([]byte) error
	empty      bool
	loop       bool
	parser     *bridgeStreamParser
	SSEBuffer
	usage    Usage
	reported bool
	normal   bool
	error    bool
	parseErr error
}

func newStreamUsageObserver(protocol Protocol) *streamUsageObserver {
	return &streamUsageObserver{parser: &bridgeStreamParser{
		protocol: protocol, tools: map[string]bool{}, toolIDs: map[string]string{}, toolNames: map[string]string{},
		responseArgs: map[string]bool{}, responseReasoning: map[string]bool{},
	}}
}

func (observer *streamUsageObserver) Write(data []byte) (int, error) {
	n, err := observer.Feed(data, func(frame []byte) error {
		observer.consume(frame)
		if errors.Is(observer.parseErr, streamwatch.ErrReplyLimit) {
			return observer.parseErr
		}
		if observer.onFrame != nil {
			if err := observer.onFrame(frame); err != nil {
				return err
			}
		}
		if observer.normal || observer.error {
			return errStreamNormalTermination
		}
		return nil
	})
	if err == errStreamNormalTermination {
		return n, nil
	}
	if err == streamwatch.ErrSSEEventTooLarge {
		observer.parseErr = err
	}
	return n, err
}

// SSEBuffer passes complete frames synchronously and owns only the unfinished tail.
type SSEBuffer struct {
	buffer []byte
	scan   SSEScan
}

func (b *SSEBuffer) Pending() []byte { return b.buffer }

func (b *SSEBuffer) Feed(data []byte, emit func([]byte) error) (int, error) {
	// Bound append overshoot even when a caller supplies a large single write.
	const fragment = 64 << 10
	accepted := 0
	for len(data) > 0 {
		n := min(len(data), fragment)
		written, err := b.writeFragment(data[:n], emit)
		accepted += written
		if err != nil || written < n {
			return accepted, err
		}
		data = data[n:]
	}
	return accepted, nil
}

func (b *SSEBuffer) writeFragment(data []byte, emit func([]byte) error) (int, error) {
	previous := len(b.buffer)
	buf := data
	if previous > 0 {
		buf = append(b.buffer, data...)
	}
	consumed := 0
	for {
		index, width := b.scan.Next(buf[consumed:])
		if index < 0 {
			if len(buf)-consumed > streamwatch.DefaultMaxEventBytes {
				b.buffer = nil
				return max(0, consumed-previous), streamwatch.ErrSSEEventTooLarge
			}
			break
		}
		end := consumed + index + width
		if end-consumed > streamwatch.DefaultMaxEventBytes {
			b.buffer = nil
			return max(0, consumed-previous), streamwatch.ErrSSEEventTooLarge
		}
		if err := emit(buf[consumed:end]); err != nil {
			b.buffer = nil
			return max(0, end-previous), err
		}
		consumed = end
	}
	if previous == 0 {
		b.buffer = append(b.buffer[:0], buf[consumed:]...)
	} else {
		if consumed > 0 {
			buf = buf[:copy(buf, buf[consumed:])]
		}
		b.buffer = buf
	}
	// Retain normal-size working storage, but release a completed oversized
	// frame without changing how much data the protocol can receive.
	if cap(b.buffer) > 128<<10 && len(b.buffer) <= 64<<10 {
		if len(b.buffer) == 0 {
			b.buffer = nil
		} else {
			buffer := make([]byte, len(b.buffer), 64<<10)
			copy(buffer, b.buffer)
			b.buffer = buffer
		}
	}
	return len(data), nil
}

func (observer *streamUsageObserver) Finish() Usage {
	// An unterminated final line is not an SSE frame. In particular, do not
	// count a usage object from a response that was cut off at EOF.
	observer.buffer = nil
	observer.scan = 0
	return observer.usage
}

func (observer *streamUsageObserver) Reported() bool { return observer.reported }

func (observer *streamUsageObserver) NormalTermination() bool { return observer.normal }

func (observer *streamUsageObserver) ErrorTermination() bool { return observer.error }

func (observer *streamUsageObserver) ParseError() error { return observer.parseErr }

func (observer *streamUsageObserver) consume(frame []byte) {
	observer.frameBytes = len(frame)
	handle := func(eventName, data string) error {
		events, err := observer.parser.Parse(eventName, data)
		if err != nil {
			if observer.parseErr == nil || errors.Is(err, streamwatch.ErrReplyLimit) {
				observer.parseErr = err
			}
			if !errors.Is(err, streamwatch.ErrReplyLimit) {
				return nil
			}
		}
		for _, event := range events {
			switch event.Kind {
			case "done":
				observer.normal = true
			case "finish":
				observer.usage.FinishReason = event.Stop
				observer.usage.ReasoningContext = event.ReasoningContext
			case "error":
				observer.error = true
				observer.loop = event.ErrorType == "reply_loop"
				observer.empty = event.ErrorType == "empty_response"
				if observer.parser.generationCtx != nil && observer.parser.generationCtx.Err() == nil {
					streamwatch.StreamError(observer.parser.generationCtx, event.ErrorStatus)
				}
			}
			if event.Usage != nil {
				observer.reported = true
				mergeBridgeUsage(&observer.usage, *event.Usage)
			}
		}
		return nil
	}
	var err error
	if len(frame) < streamwatch.DefaultMaxLineBytes && bytes.HasPrefix(frame, []byte("data:")) && bytes.HasSuffix(frame, []byte("\n\n")) && !bytes.ContainsAny(frame[:len(frame)-2], "\r\n") {
		err = handle("", strings.TrimSpace(string(frame[5:len(frame)-2])))
	} else {
		err = readSSE(bytes.NewReader(frame), handle)
	}
	if err != nil && observer.parseErr == nil {
		observer.parseErr = err
	}
}

// SSEScan tracks the unfinished frame. Consume through each returned delimiter.
type SSEScan int

func (scan *SSEScan) Next(data []byte) (int, int) {
	for pos := int(*scan); pos < len(data); {
		i := bytes.IndexByte(data[pos:], '\n')
		if i < 0 {
			break
		}
		i += pos
		end := i + 1
		if end < len(data) && data[end] == '\r' {
			end++
		}
		if end < len(data) && data[end] == '\n' {
			*scan = 0
			if i > 0 && data[i-1] == '\r' {
				i--
			}
			return i, end + 1 - i
		}
		pos = i + 1
	}
	*scan = SSEScan(max(0, len(data)-3))
	return -1, 0
}

func readSSE(reader io.Reader, handler func(eventName, data string) error) error {
	return readSSEWithHeartbeat(reader, nil, handler)
}
func readSSEWithHeartbeat(reader io.Reader, beat func() error, handler func(eventName, data string) error) error {
	scanner := bufio.NewScanner(reader)
	buffer, release := streamwatch.BorrowLineBuffer()
	defer release()
	scanner.Buffer(buffer, streamwatch.DefaultMaxLineBytes)
	var eventName string
	var dataLines []string
	var budget streamwatch.SSEEventBudget
	flush := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		err := handler(eventName, strings.Join(dataLines, "\n"))
		eventName = ""
		dataLines = dataLines[:0]
		return err
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if err := budget.AddLine(line); err != nil {
			return err
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			if beat != nil && line == ": keepalive" && len(dataLines) == 0 {
				if err := beat(); err != nil {
					return err
				}
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(dataLines) > 0 {
		// A blank line is the SSE record delimiter. Do not parse a final
		// unterminated record as a complete frame; an EOF without a terminal
		// event is handled by the caller as a truncated stream.
		return errSSEUnexpectedEOF
	}
	return nil
}

// ToolCallIndexes separates calls whose upstream index is reused. An absent ID
// continues the open call; repeated IDs retain their original output index.
type ToolCallIndexes struct {
	open map[[2]int]toolIndexSlot
	ids  map[toolIndexID]toolIndexSlot
	next map[int]int
	kept streamwatch.ReplyBudget
	err  error
}

func (t *ToolCallIndexes) Err() error { return t.err }

type toolIndexSlot struct {
	index int
	id    string
}
type toolIndexID struct {
	choice int
	id     string
}

func (t *ToolCallIndexes) Resolve(choice, index int, id string) int {
	if t.err != nil {
		return index
	}
	if t.open == nil {
		t.open = map[[2]int]toolIndexSlot{}
		t.ids = map[toolIndexID]toolIndexSlot{}
		t.next = map[int]int{}
	}
	key := [2]int{choice, index}
	slot, ok := t.open[key]
	if !ok && len(t.open) >= streamwatch.MaxReplyItems {
		t.err = streamwatch.ErrReplyLimit
		return index
	}
	if id != "" {
		if known, exists := t.ids[toolIndexID{choice, id}]; exists {
			slot, ok = known, true
		} else if t.err = t.kept.Keep(0, len(id), 0); t.err != nil {
			return index
		}
	}
	if !ok || id != "" && slot.id != "" && slot.id != id {
		if t.err = t.kept.Keep(0, 0, 1); t.err != nil {
			return index
		}
		slot = toolIndexSlot{index: t.next[choice]}
		t.next[choice]++
	}
	if id != "" {
		slot.id = id
		t.ids[toolIndexID{choice, id}] = slot
	}
	t.open[key] = slot
	return slot.index
}
func (t *ToolCallIndexes) NormalizeTools(choice int, calls []any) bool {
	if len(calls) > streamwatch.MaxReplyItems {
		t.err = streamwatch.ErrReplyLimit
		return false
	}
	changed := false
	for _, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		index := 0
		switch n := call["index"].(type) {
		case nil:
		case int:
			index = n
		case float64:
			if n != float64(int(n)) {
				continue
			}
			index = int(n)
		default:
			continue
		}
		if index < 0 {
			continue
		}
		id, _ := call["id"].(string)
		output := t.Resolve(choice, index, id)
		if t.err != nil {
			return changed
		}
		if output != index || call["index"] == nil {
			call["index"] = output
			changed = true
		}
	}
	return changed
}
func (t *ToolCallIndexes) NormalizeChunk(chunk map[string]any) bool {
	changed := false
	choices, _ := chunk["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		index := 0
		switch n := choice["index"].(type) {
		case int:
			index = n
		case float64:
			index = int(n)
		}
		delta, _ := choice["delta"].(map[string]any)
		calls, _ := delta["tool_calls"].([]any)
		if t.NormalizeTools(index, calls) {
			changed = true
		}
	}
	return changed
}
